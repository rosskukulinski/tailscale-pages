// Command tspages hosts static sites on your tailnet, GitHub Pages style.
//
//	tspages serve  [flags]                 run the daemon
//	tspages deploy [flags] <dir>           publish a directory as a site
//	tspages list   [flags]                 list sites
//	tspages delete [flags] <site>          remove a site
//	tspages deployments [flags] <site>     list a site's retained deployments
//	tspages rollback [flags] <site> [id]   make a retained deployment live
//	tspages publish [flags] <site>         make a site public on Funnel
//	tspages unpublish [flags] <site>       make a site tailnet-only again
//	tspages prune-devices [flags]          remove deleted sites' devices
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/rosskukulinski/tspages/internal/branchsync"
	"github.com/rosskukulinski/tspages/internal/client"
	"github.com/rosskukulinski/tspages/internal/server"
	"github.com/rosskukulinski/tspages/internal/store"
	"github.com/rosskukulinski/tspages/internal/tsapi"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const defaultCapability = "github.com/rosskukulinski/tspages"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "serve":
		err = serveCmd(ctx, args)
	case "deploy":
		err = deployCmd(ctx, args)
	case "list", "ls":
		err = listCmd(ctx, args)
	case "delete", "rm":
		err = deleteCmd(ctx, args)
	case "deployments":
		err = deploymentsCmd(ctx, args)
	case "rollback":
		err = rollbackCmd(ctx, args)
	case "publish":
		err = publishCmd(ctx, "publish", args)
	case "unpublish":
		err = publishCmd(ctx, "unpublish", args)
	case "prune-devices":
		err = pruneDevicesCmd(ctx, args, tsapi.DefaultBaseURL)
	case "version", "-v", "--version":
		fmt.Println("tspages", version)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "tspages:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `tspages: static site hosting on your tailnet.

Usage:
  tspages serve  [flags]          run the daemon
  tspages deploy [flags] <dir>    publish <dir> as a site
  tspages list   [flags]          list sites
  tspages delete [flags] <site>   remove a site
  tspages deployments [flags] <site>
                                  list a site's retained deployments
  tspages rollback [flags] <site> [id]
                                  make a retained deployment live again
                                  (default: the one before the current)
  tspages publish <site>          make <site> public on the internet (Funnel)
  tspages unpublish <site>        make <site> tailnet-only again
  tspages prune-devices [-yes]    remove deleted sites' devices from the
                                  tailnet, with your own Tailscale credential
  tspages version                 print the version

Run "tspages <command> -h" for flags.
`)
	os.Exit(2)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envBool parses env var key as a bool (1, t, true, 0, f, false, ...).
// Unset is false; any other value is an error, so a typo can't silently
// turn a security setting off.
func envBool(key string) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: invalid boolean %q", key, v)
	}
	return b, nil
}

func serveCmd(ctx context.Context, args []string) error {
	requireViewDefault, err := envBool("TSPAGES_REQUIRE_VIEW_GRANT")
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dataDir := fs.String("data", env("TSPAGES_DATA", "./data"), "data directory (sites + tsnet state)")
	controlHost := fs.String("hostname", env("TSPAGES_HOSTNAME", "pages"), "tailnet hostname of the control plane")
	prefix := fs.String("site-prefix", env("TSPAGES_SITE_PREFIX", ""), "prefix for site hostnames (e.g. \"pages-\")")
	capability := fs.String("capability", env("TSPAGES_CAPABILITY", defaultCapability), "grant capability that authorizes deploys")
	allowUsers := fs.String("allow-users", env("TSPAGES_ALLOW_USERS", ""), "comma-separated login names always allowed to deploy")
	requireView := fs.Bool("require-view-grant", requireViewDefault, "serve a site only to callers with a matching \"view\" grant of -capability; others get 403")
	keep := fs.Int("keep", 3, "deployments to retain per site")
	maxUpload := fs.Int64("max-upload-mb", 512, "max compressed upload size in MiB")
	maxFiles := fs.Int("max-files", 100_000, "max files plus directories in one deployment")
	verbose := fs.Bool("verbose", false, "log tsnet internals")
	sitesConfig := fs.String("sites-config", env("TSPAGES_SITES_CONFIG", ""), "sites.yaml mapping sites to GitHub branches to deploy from (optional)")
	pollInterval := fs.Duration("poll-interval", 60*time.Second, "how often to check branches in -sites-config")
	githubAPI := fs.String("github-api", env("TSPAGES_GITHUB_API", branchsync.DefaultAPI), "GitHub REST API base URL (for GitHub Enterprise Server)")
	_ = fs.Parse(args)

	var users []string
	for _, u := range strings.Split(*allowUsers, ",") {
		if u = strings.TrimSpace(u); u != "" {
			users = append(users, u)
		}
	}

	st := &store.Store{Root: *dataDir, Keep: *keep, MaxFiles: *maxFiles}
	var branchSync func(context.Context, func(string, string, *store.Meta))
	managed := map[string]string{} // site -> where sites.yaml deploys it from
	if *sitesConfig != "" {
		sites, err := branchsync.LoadConfig(*sitesConfig)
		if err != nil {
			return err
		}
		for _, s := range sites {
			if *prefix+s.Site == *controlHost {
				return fmt.Errorf("%s: site %q would use the control plane's hostname", *sitesConfig, s.Site)
			}
			managed[s.Site] = s.Source()
		}
		if u, err := url.Parse(*githubAPI); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("-github-api: invalid URL %q", *githubAPI)
		}
		if *pollInterval < time.Second {
			return fmt.Errorf("-poll-interval must be at least 1s")
		}
		log.Printf("branch-sync: %d site(s) from %s, every %s", len(sites), *sitesConfig, *pollInterval)
		branchSync = func(ctx context.Context, deployed func(string, string, *store.Meta)) {
			(&branchsync.Syncer{
				Store:    st,
				Sites:    sites,
				API:      *githubAPI,
				Token:    os.Getenv("TSPAGES_GITHUB_TOKEN"),
				Interval: *pollInterval,
				MaxBytes: *maxUpload << 20,
				Deployed: deployed,
			}).Run(ctx)
		}
	}
	if *requireView {
		log.Printf("sites require a view grant of %s", *capability)
	}
	api, err := deviceAPI(ctx, tsapi.DefaultBaseURL)
	if err != nil {
		return err
	}
	var deleteDevice func(context.Context, string) error
	if api != nil {
		deleteDevice = api.DeleteDevice
	}
	srv := server.New(server.Config{
		Store:            st,
		StateDir:         filepath.Join(*dataDir, "tsnet"),
		ControlHost:      *controlHost,
		SitePrefix:       *prefix,
		AuthKey:          os.Getenv("TS_AUTHKEY"),
		Capability:       *capability,
		AllowUsers:       users,
		MaxUpload:        *maxUpload << 20,
		Verbose:          *verbose,
		RequireViewGrant: *requireView,
		BranchSync:       branchSync,
		ManagedBy:        func(site string) string { return managed[site] },
		DeleteDevice:     deleteDevice,
	})
	return srv.Run(ctx)
}

// deviceAPI returns the API client that removes deleted sites' devices from
// the tailnet, from the OAuth client in the environment, or nil if none is
// set: the server then records those devices for `tspages prune-devices`.
// Setting only half of the client, or one the API rejects, is an error. If
// the API can't be asked right now, deviceAPI only logs that, so an outage
// there doesn't keep the sites down.
func deviceAPI(ctx context.Context, baseURL string) (*tsapi.Client, error) {
	const idVar, secretVar = "TSPAGES_OAUTH_CLIENT_ID", "TSPAGES_OAUTH_CLIENT_SECRET"
	const help = "set both to a Tailscale OAuth client with the devices:core write scope, or neither"
	id, secret := os.Getenv(idVar), os.Getenv(secretVar)
	switch {
	case id == "" && secret == "":
		log.Printf("no OAuth client (%s): a deleted site's device stays on the tailnet until you run `tspages prune-devices`", idVar)
		return nil, nil
	case id == "":
		return nil, fmt.Errorf("%s is set but %s is not: %s", secretVar, idVar, help)
	case secret == "":
		return nil, fmt.Errorf("%s is set but %s is not: %s", idVar, secretVar, help)
	}
	api := tsapi.New(baseURL, id, secret)
	if err := api.Check(ctx); tsapi.Rejected(err) {
		return nil, fmt.Errorf("the Tailscale API rejected the OAuth client: %w: %s", err, help)
	} else if err != nil {
		log.Printf("couldn't check the Tailscale OAuth client, starting anyway: %v", err)
	}
	return api, nil
}

// pruneAPI returns an API client for the person running prune-devices,
// from the variables the Tailscale Terraform provider also reads.
func pruneAPI(baseURL string) (*tsapi.Client, error) {
	key := os.Getenv("TAILSCALE_API_KEY")
	id, secret := os.Getenv("TAILSCALE_OAUTH_CLIENT_ID"), os.Getenv("TAILSCALE_OAUTH_CLIENT_SECRET")
	switch {
	case key != "":
		return tsapi.NewWithAPIKey(baseURL, key), nil
	case id != "" && secret != "":
		return tsapi.New(baseURL, id, secret), nil
	}
	return nil, errors.New("set TAILSCALE_API_KEY (an API access token, tskey-api-...) or TAILSCALE_OAUTH_CLIENT_ID and TAILSCALE_OAUTH_CLIENT_SECRET (scope devices:core) to remove devices")
}

// pruneDevicesCmd removes the devices the server recorded as left behind
// by deleted sites, and nothing else: it never looks devices up by name or
// tag. Without -yes it only lists them.
func pruneDevicesCmd(ctx context.Context, args []string, apiBase string) error {
	fs, srv := clientFlags("prune-devices")
	yes := fs.Bool("yes", false, "remove the devices; without it, only list them")
	forgetMissing := fs.Bool("forget-missing", false, "with -yes, also forget devices the API doesn't know (removed by hand); check your credential is for this tailnet first")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: tspages prune-devices [-yes]")
	}
	devs, err := client.LeftBehind(ctx, *srv)
	if err != nil {
		return err
	}
	if len(devs) == 0 {
		fmt.Println("no devices left behind by deleted sites")
		return nil
	}
	var api *tsapi.Client
	if *yes {
		if api, err = pruneAPI(apiBase); err != nil {
			return err
		}
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SITE\tDEVICE\tHOSTNAME\tDELETED\tRESULT")
	failed := 0
	for _, d := range devs {
		result := "left behind: " + d.Reason
		if api != nil {
			err := api.DeleteDevice(ctx, d.ID)
			switch {
			case err == nil || errors.Is(err, tsapi.ErrNotFound) && *forgetMissing:
				result = "removed"
				if err != nil {
					result = "not found, forgotten"
				}
				if err := client.ForgetLeftBehind(ctx, *srv, d.ID); err != nil {
					result += "; the server didn't forget it: " + err.Error()
					failed++
				}
			case errors.Is(err, tsapi.ErrNotFound):
				// Also what another tailnet's credential gets, so keep it.
				result = "not found: already removed, or your credential is for another tailnet (-forget-missing drops it)"
				failed++
			default:
				result = "failed: " + err.Error()
				failed++
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.Site, d.ID, d.Hostname, d.DeletedAt, result)
	}
	tw.Flush()
	switch {
	case api == nil:
		fmt.Printf("\n%d device(s). Run with -yes to remove them.\n", len(devs))
	case failed > 0:
		return fmt.Errorf("%d of %d device(s) not pruned", failed, len(devs))
	}
	return nil
}

func clientFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	srv := fs.String("server", env("TSPAGES_SERVER", "https://pages"), "control plane URL (env TSPAGES_SERVER)")
	return fs, srv
}

func deployCmd(ctx context.Context, args []string) error {
	fs, srv := clientFlags("deploy")
	site := fs.String("site", "", "site name (default: directory name)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: tspages deploy [-site name] <dir>")
	}
	dir := fs.Arg(0)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if *site == "" {
		abs, _ := filepath.Abs(dir)
		*site = strings.ToLower(filepath.Base(abs))
	}
	if !store.ValidName(*site) {
		return fmt.Errorf("invalid site name %q (lowercase letters, digits and hyphens)", *site)
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	log.SetFlags(0)
	res, err := client.Deploy(ctx, *srv, *site, dir, client.SourceFromEnv())
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Printf("deployed %s (%s)\n", res.Site, res.Deployment)
	if res.URL != "" {
		fmt.Println(res.URL)
	}
	if res.Warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", res.Warning)
	}
	return nil
}

func listCmd(ctx context.Context, args []string) error {
	fs, srv := clientFlags("list")
	_ = fs.Parse(args)
	sites, err := client.List(ctx, *srv)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SITE\tDEPLOYMENT\tACCESS\tURL")
	for _, s := range sites {
		access := "tailnet"
		switch {
		case s.PublicLive:
			access = "public"
		case s.Public:
			access = "public (funnel down)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, s.Deployment, access, s.URL)
	}
	return tw.Flush()
}

func deleteCmd(ctx context.Context, args []string) error {
	fs, srv := clientFlags("delete")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: tspages delete <site>")
	}
	if err := client.Delete(ctx, *srv, fs.Arg(0)); err != nil {
		return err
	}
	fmt.Println("deleted", fs.Arg(0))
	return nil
}

func deploymentsCmd(ctx context.Context, args []string) error {
	fs, srv := clientFlags("deployments")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: tspages deployments <site>")
	}
	deps, err := client.Deployments(ctx, *srv, fs.Arg(0))
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "\tDEPLOYMENT\tCREATED\tCOMMIT\tREF\tBY")
	for _, d := range deps {
		mark := ""
		if d.Current {
			mark = "*"
		}
		var commit, ref, by string
		if m := d.Meta; m != nil {
			commit, ref, by = m.ShortCommit(), m.Ref, m.DeployedBy
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", mark, d.ID,
			d.CreatedAt.Local().Format("2006-01-02 15:04:05 MST"), commit, ref, by)
	}
	return tw.Flush()
}

func rollbackCmd(ctx context.Context, args []string) error {
	fs, srv := clientFlags("rollback")
	_ = fs.Parse(args)
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fmt.Errorf("usage: tspages rollback <site> [deployment]")
	}
	res, err := client.Rollback(ctx, *srv, fs.Arg(0), fs.Arg(1))
	if err != nil {
		return err
	}
	fmt.Printf("rolled back %s to %s\n", res.Site, res.Deployment)
	if res.URL != "" {
		fmt.Println(res.URL)
	}
	if res.Warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", res.Warning)
	}
	return nil
}

func publishCmd(ctx context.Context, name string, args []string) error {
	fs, srv := clientFlags(name)
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: tspages %s <site>", name)
	}
	res, err := client.SetPublic(ctx, *srv, fs.Arg(0), name == "publish")
	if err != nil {
		return err
	}
	if res.Public {
		fmt.Printf("%s is public: anyone on the internet can open %s\n", res.Site, res.URL)
	} else {
		fmt.Printf("%s is tailnet-only\n", res.Site)
	}
	return nil
}
