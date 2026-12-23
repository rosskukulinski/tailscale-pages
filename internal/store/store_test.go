package store

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rosskukulinski/tspages/internal/archive"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func pack(t *testing.T, dir string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	if err := archive.Write(&buf, dir); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestDeployRoundTripAndPrune(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 2}
	src := writeTree(t, map[string]string{"index.html": "hi", "a/b.css": "x", ".git/HEAD": "nope"})

	var ids []string
	for range 3 {
		id, err := st.Deploy("docs", pack(t, src), nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}

	cur, err := st.Current("docs")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(cur) != ids[2] {
		t.Fatalf("current = %s, want %s", filepath.Base(cur), ids[2])
	}
	if b, _ := os.ReadFile(filepath.Join(cur, "a/b.css")); string(b) != "x" {
		t.Fatalf("a/b.css = %q", b)
	}
	if _, err := os.Stat(filepath.Join(cur, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git was uploaded")
	}
	deps, _ := os.ReadDir(filepath.Join(st.Root, "sites/docs/deployments"))
	if len(deps) != 2 {
		t.Fatalf("kept %d deployments, want 2", len(deps))
	}
	assets, _ := os.ReadDir(filepath.Join(st.Root, "sites/docs/assets"))
	if len(assets) != 2 || assets[1].Name() != ids[2] {
		t.Fatalf("kept assets %v, want those of the 2 kept deployments", assets)
	}

	sites, err := st.Sites()
	if err != nil || len(sites) != 1 || sites[0].Name != "docs" {
		t.Fatalf("Sites() = %v, %v", sites, err)
	}
}

func TestDeployMeta(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 1}
	src := writeTree(t, map[string]string{"index.html": "hi"})
	meta := &Meta{SourceURL: "https://github.com/o/r", Commit: "0123456789abcdef", Ref: "main"}
	first, err := st.Deploy("docs", pack(t, src), meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Deploy("docs", pack(t, src), meta); err != nil {
		t.Fatal(err)
	}
	sites, _ := st.Sites()
	if got := sites[0].Meta.CommitURL(); got != "https://github.com/o/r/commit/0123456789abcdef" {
		t.Fatalf("CommitURL = %q", got)
	}
	if got := sites[0].Meta.ShortCommit(); got != "0123456" {
		t.Fatalf("ShortCommit = %q", got)
	}
	if _, err := os.Stat(filepath.Join(st.Root, "sites/docs/deployments", first+".json")); !os.IsNotExist(err) {
		t.Fatal("pruned deployment's metadata was not removed")
	}
}

func TestDeployRequiresIndex(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	if _, err := st.Deploy("docs", pack(t, writeTree(t, map[string]string{"dist/index.html": "hi"})), nil); err == nil {
		t.Fatal("expected error for missing root index.html")
	}
}

func TestExtractConfinesPaths(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range []*tar.Header{
		{Name: "../../escape.html", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg},
		{Name: "evil", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink},
		{Name: "index.html", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			tw.Write([]byte("x"))
		}
	}
	tw.Close()
	gz.Close()

	root := t.TempDir()
	st := &Store{Root: filepath.Join(root, "store")}
	if _, err := st.Deploy("docs", &buf, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape.html")); !os.IsNotExist(err) {
		t.Fatal("path traversal escaped the deployment dir")
	}
	cur, _ := st.Current("docs")
	if _, err := os.Lstat(filepath.Join(cur, "evil")); !os.IsNotExist(err) {
		t.Fatal("symlink was extracted")
	}
}

func TestExtractRejectsBackslashPaths(t *testing.T) {
	for _, name := range []string{`..\..\escape.html`, `a\b.html`} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			for _, h := range []*tar.Header{
				{Name: "index.html", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg},
				{Name: name, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg},
			} {
				if err := tw.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
				tw.Write([]byte("x"))
			}
			tw.Close()
			gz.Close()

			root := t.TempDir()
			st := &Store{Root: filepath.Join(root, "store")}
			_, err := st.Deploy("docs", &buf, nil)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", name)) {
				t.Fatalf("Deploy error = %v, want rejection naming %q", err, name)
			}
			if _, err := st.Current("docs"); err == nil {
				t.Fatal("a rejected deploy went live")
			}
			entries, _ := os.ReadDir(root)
			if len(entries) != 1 || entries[0].Name() != "store" {
				t.Fatalf("files created outside the store root: %v", entries)
			}
		})
	}
}

func TestExtractSizeLimit(t *testing.T) {
	st := &Store{Root: t.TempDir(), MaxBytes: 10}
	src := writeTree(t, map[string]string{"index.html": "this is more than ten bytes"})
	if _, err := st.Deploy("docs", pack(t, src), nil); err == nil {
		t.Fatal("expected size limit error")
	}
}

// tarEntry is one entry for rawTarGz. body, if set, is written as the
// entry's content; size overrides len(body) with that many zero bytes.
type tarEntry struct {
	name     string
	typeflag byte
	body     string
	size     int64
}

func rawTarGz(t *testing.T, entries []tarEntry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		size := int64(len(e.body))
		if e.size > 0 {
			size = e.size
		}
		if e.typeflag == tar.TypeDir {
			size = 0
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o644, Size: size}); err != nil {
			t.Fatal(err)
		}
		if e.size > 0 {
			if _, err := io.CopyN(tw, zeros{}, size); err != nil {
				t.Fatal(err)
			}
		} else if _, err := io.WriteString(tw, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// assertNothingDeployed checks a rejected deploy left no live site and no
// .incoming-* directory behind.
func assertNothingDeployed(t *testing.T, st *Store) {
	t.Helper()
	if _, err := st.Current("docs"); err != ErrNotFound {
		t.Fatalf("Current = %v, want ErrNotFound", err)
	}
	for _, sub := range []string{"deployments", "assets"} {
		entries, err := os.ReadDir(filepath.Join(st.Root, "sites/docs", sub))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s holds %v after a rejected deploy", sub, entries)
		}
	}
}

func TestExtractFileCountLimit(t *testing.T) {
	const maxFiles = 50
	for _, tc := range []struct {
		name     string
		typeflag byte
	}{{"files", tar.TypeReg}, {"dirs", tar.TypeDir}} {
		t.Run(tc.name, func(t *testing.T) {
			entries := []tarEntry{{name: "index.html", typeflag: tar.TypeReg, body: "hi"}}
			for i := range maxFiles {
				entries = append(entries, tarEntry{name: fmt.Sprintf("e%d", i), typeflag: tc.typeflag})
			}
			st := &Store{Root: t.TempDir(), MaxBytes: 1 << 20, MaxFiles: maxFiles}
			_, err := st.Deploy("docs", rawTarGz(t, entries), nil)
			if err == nil || !strings.Contains(err.Error(), "exceeds 50 files") {
				t.Fatalf("Deploy = %v, want file count error", err)
			}
			assertNothingDeployed(t, st)

			// Exactly MaxFiles entries is fine.
			if _, err := st.Deploy("docs", rawTarGz(t, entries[:maxFiles]), nil); err != nil {
				t.Fatalf("Deploy of %d entries: %v", maxFiles, err)
			}
		})
	}
}

// An entry that extract skips (unknown typeflag) is still inflated by the
// tar reader, so the stream itself must be bounded.
func TestExtractBoundsSkippedEntries(t *testing.T) {
	st := &Store{Root: t.TempDir(), MaxBytes: 1 << 20, MaxFiles: 10}
	bomb := rawTarGz(t, []tarEntry{
		{name: "index.html", typeflag: tar.TypeReg, body: "hi"},
		{name: "bomb", typeflag: 'Z', size: 64 << 20},
	})
	if bomb.Len() > 1<<20 {
		t.Fatalf("bomb is %d bytes compressed; want a small upload", bomb.Len())
	}
	_, err := st.Deploy("docs", bomb, nil)
	if err == nil || err.Error() != fmt.Sprintf("deployment exceeds %d bytes", 1<<20) {
		t.Fatalf("Deploy = %v, want byte limit error", err)
	}
	assertNothingDeployed(t, st)
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"docs": true, "my-site": true, "a1": true,
		"": false, "-x": false, "x-": false, "UPPER": false, "a.b": false, "../x": false,
	} {
		if got := ValidName(name); got != want {
			t.Errorf("ValidName(%q) = %v, want %v", name, got, want)
		}
	}
}

// deployN deploys n versions of site docs, returning their IDs oldest first.
func deployN(t *testing.T, st *Store, n int) []string {
	t.Helper()
	var ids []string
	for i := range n {
		// IDs have millisecond resolution; keep them in deploy order.
		time.Sleep(2 * time.Millisecond)
		src := writeTree(t, map[string]string{"index.html": fmt.Sprintf("v%d", i+1)})
		id, err := st.Deploy("docs", pack(t, src), &Meta{Ref: fmt.Sprintf("v%d", i+1)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func currentID(t *testing.T, st *Store) string {
	t.Helper()
	cur, err := st.Current("docs")
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Base(cur)
}

func TestDeployments(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 3}
	if _, err := st.Deployments("docs"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Deployments of missing site: err = %v, want ErrNotFound", err)
	}
	ids := deployN(t, st, 4)
	deps, err := st.Deployments("docs")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{ids[3], ids[2], ids[1]} // newest first, oldest pruned
	if len(deps) != len(want) {
		t.Fatalf("got %d deployments, want %d", len(deps), len(want))
	}
	for i, d := range deps {
		if d.ID != want[i] {
			t.Errorf("deps[%d].ID = %s, want %s", i, d.ID, want[i])
		}
		if d.Current != (i == 0) {
			t.Errorf("deps[%d].Current = %v", i, d.Current)
		}
		if d.CreatedAt.IsZero() || time.Since(d.CreatedAt) > time.Minute {
			t.Errorf("deps[%d].CreatedAt = %v", i, d.CreatedAt)
		}
		if d.Meta == nil || d.Meta.Ref == "" {
			t.Errorf("deps[%d].Meta = %+v", i, d.Meta)
		}
	}
}

func TestRollbackExplicitID(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 3}
	ids := deployN(t, st, 3)
	got, err := st.Rollback("docs", ids[0])
	if err != nil || got != ids[0] {
		t.Fatalf("Rollback = %q, %v; want %q", got, err, ids[0])
	}
	if cur := currentID(t, st); cur != ids[0] {
		t.Fatalf("current = %s, want %s", cur, ids[0])
	}
	if deps, _ := st.Deployments("docs"); len(deps) != 3 {
		t.Fatalf("rollback changed the number of deployments to %d", len(deps))
	}
	// Forward again to the newest.
	if _, err := st.Rollback("docs", ids[2]); err != nil {
		t.Fatal(err)
	}
	if cur := currentID(t, st); cur != ids[2] {
		t.Fatalf("current = %s, want %s", cur, ids[2])
	}
}

func TestRollbackDefaultPrevious(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 3}
	ids := deployN(t, st, 3)
	for _, want := range []string{ids[1], ids[0]} {
		got, err := st.Rollback("docs", "")
		if err != nil || got != want {
			t.Fatalf("Rollback = %q, %v; want %q", got, err, want)
		}
		if cur := currentID(t, st); cur != want {
			t.Fatalf("current = %s, want %s", cur, want)
		}
	}
	if _, err := st.Rollback("docs", ""); !errors.Is(err, ErrNoPrevious) {
		t.Fatalf("Rollback past oldest: err = %v, want ErrNoPrevious", err)
	}
}

func TestRollbackUnknownID(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 3}
	ids := deployN(t, st, 2)
	for _, id := range []string{"20000101-000000.000-abcdef", "../../etc", ".incoming-x"} {
		if _, err := st.Rollback("docs", id); !errors.Is(err, ErrDeploymentNotFound) {
			t.Errorf("Rollback(%q): err = %v, want ErrDeploymentNotFound", id, err)
		}
	}
	if cur := currentID(t, st); cur != ids[1] {
		t.Fatalf("current changed to %s", cur)
	}
	if _, err := st.Rollback("nosuch", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Rollback of missing site: err = %v, want ErrNotFound", err)
	}
}

func TestRollbackSingleDeployment(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	ids := deployN(t, st, 1)
	if _, err := st.Rollback("docs", ""); !errors.Is(err, ErrNoPrevious) {
		t.Fatalf("err = %v, want ErrNoPrevious", err)
	}
	if cur := currentID(t, st); cur != ids[0] {
		t.Fatalf("current changed to %s", cur)
	}
}

func TestDeployManifestAndGzip(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	big := strings.Repeat("body { color: red; }\n", 100) // compressible, > 1 KiB
	random := make([]byte, 4096)                         // incompressible
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	src := writeTree(t, map[string]string{
		"index.html":    "hi",
		"css/site.css":  big,
		"data.json":     string(random),
		"photo.png":     big, // not a text type
		"gzip/site.css": "an uploaded file named like an internal one",
	})
	id, err := st.Deploy("docs", pack(t, src), nil)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := st.Current("docs")
	m := st.Manifest(cur)
	if m == nil {
		t.Fatal("no manifest")
	}
	if len(m.Files) != 5 {
		t.Fatalf("manifest has %d files, want 5: %v", len(m.Files), m.Files)
	}
	sum := sha256.Sum256([]byte(big))
	e, ok := m.File("css/site.css")
	if !ok || e.SHA256 != hex.EncodeToString(sum[:]) || e.Size != int64(len(big)) || !e.Gzip {
		t.Fatalf("css/site.css entry = %+v, %v", e, ok)
	}
	for _, name := range []string{"index.html", "data.json", "photo.png", "gzip/site.css"} {
		if e, _ := m.File(name); e.Gzip || e.SHA256 == "" {
			t.Errorf("%s entry = %+v, want hash and no gzip", name, e)
		}
	}

	f, err := m.OpenGzip("css/site.css")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != big {
		t.Fatal("gzip copy doesn't decompress to the original")
	}
	if _, err := m.OpenGzip("data.json"); err == nil {
		t.Fatal("kept a gzip copy that is larger than the original")
	}
	// The site tree holds only uploaded files.
	if b, _ := os.ReadFile(filepath.Join(cur, "gzip/site.css")); !strings.HasPrefix(string(b), "an uploaded") {
		t.Fatalf("uploaded gzip/site.css = %q", b)
	}
	if _, err := os.Stat(filepath.Join(st.Root, "sites/docs/assets", id, "manifest.json")); err != nil {
		t.Fatal(err)
	}
}

func TestManifestMissingForOldDeployments(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	id, err := st.Deploy("docs", pack(t, writeTree(t, map[string]string{"index.html": "hi"})), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(st.Root, "sites/docs/assets", id)); err != nil {
		t.Fatal(err)
	}
	cur, _ := st.Current("docs")
	m := st.Manifest(cur)
	if m != nil {
		t.Fatalf("manifest = %+v, want nil", m)
	}
	if _, ok := m.File("index.html"); ok {
		t.Fatal("nil manifest has entries")
	}
}

func TestDeployRejectsInvalidRules(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	good, err := st.Deploy("docs", pack(t, writeTree(t, map[string]string{"index.html": "v1"})), nil)
	if err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{
		"_redirects": "/a /b 301\n/c /d 404\n",
		"_headers":   "/*\n  X-A b\n",
	} {
		_, err := st.Deploy("docs", pack(t, writeTree(t, map[string]string{"index.html": "v2", file: body})), nil)
		if err == nil || !strings.Contains(err.Error(), "deployment rejected: "+file+" line 2: ") {
			t.Fatalf("%s: err = %v, want it rejected naming the file and line", file, err)
		}
		if id := currentID(t, st); id != good {
			t.Fatalf("%s: current = %s, want %s still live", file, id, good)
		}
	}
	deps, err := st.Deployments("docs")
	if err != nil || len(deps) != 1 {
		t.Fatalf("deployments = %v, %v; rejected deploys left behind", deps, err)
	}
	for _, dir := range []string{"deployments", "assets"} {
		entries, _ := os.ReadDir(filepath.Join(st.Root, "sites/docs", dir))
		if len(entries) != 1 {
			t.Errorf("%s has %d entries, want 1", dir, len(entries))
		}
	}
}

func TestDeployStoresRules(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	deploy := func(files map[string]string) string {
		t.Helper()
		time.Sleep(2 * time.Millisecond) // IDs have millisecond resolution
		id, err := st.Deploy("docs", pack(t, writeTree(t, files)), nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	withRules := deploy(map[string]string{"index.html": "a", "_redirects": "/old /new 301\n", "_headers": "/*\n  X-A: b\n"})
	without := deploy(map[string]string{"index.html": "b"})

	dir := func(id string) string { return filepath.Join(st.Root, "sites/docs/deployments", id) }
	if rs := st.Manifest(dir(without)).SiteRules(); rs != nil {
		t.Errorf("deployment without rules files has rules %+v", rs)
	}
	// A fresh store reads the rules back from the manifest, compiled.
	rs := (&Store{Root: st.Root}).Manifest(dir(withRules)).SiteRules()
	if got, ok := rs.Redirect("/old", ""); !ok || got.Location != "/new" || got.Status != 301 {
		t.Errorf("redirect = %+v, %v", got, ok)
	}
	if len(rs.Headers) != 1 || rs.Headers[0].Ops[0].Name != "X-A" {
		t.Errorf("headers = %+v", rs.Headers)
	}
}

func TestPublicSurvivesDeploys(t *testing.T) {
	root := t.TempDir()
	st := &Store{Root: root, Keep: 1}
	src := writeTree(t, map[string]string{"index.html": "hi"})

	if err := st.SetPublic("docs", true); err != ErrNotFound {
		t.Fatalf("SetPublic on missing site = %v, want ErrNotFound", err)
	}
	if _, err := st.Deploy("docs", pack(t, src), nil); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := st.Settings("docs"); cfg.Public {
		t.Fatal("new site is public")
	}
	if err := st.SetPublic("docs", true); err != nil {
		t.Fatal(err)
	}
	// Two more deploys prune the first deployment; the setting stays.
	for range 2 {
		if _, err := st.Deploy("docs", pack(t, src), nil); err != nil {
			t.Fatal(err)
		}
	}
	// A fresh Store over the same root (a restart) still sees it.
	st = &Store{Root: root}
	if cfg, err := st.Settings("docs"); err != nil || !cfg.Public {
		t.Fatalf("Settings after deploys = %+v, %v", cfg, err)
	}
	if sites, _ := st.Sites(); len(sites) != 1 || !sites[0].Public {
		t.Fatalf("Sites = %+v", sites)
	}

	if err := st.SetPublic("docs", false); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := st.Settings("docs"); cfg.Public {
		t.Fatal("still public after SetPublic(false)")
	}

	// Deleting a site drops its settings: a redeploy starts private.
	_ = st.SetPublic("docs", true)
	if err := st.Delete("docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Deploy("docs", pack(t, src), nil); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := st.Settings("docs"); cfg.Public {
		t.Fatal("redeployed site inherited public from a deleted one")
	}
}

// Concurrent deploys of one site must not prune each other before they go
// live (#46). afterExtract holds every deploy until all have extracted, so
// they all contend for the rename, swap and prune at once.
func TestConcurrentDeploysKeepCurrent(t *testing.T) {
	for _, tc := range []struct{ keep, workers int }{{1, 2}, {1, 4}, {3, 4}, {3, 6}} {
		t.Run(fmt.Sprintf("keep%d-workers%d", tc.keep, tc.workers), func(t *testing.T) {
			src := writeTree(t, map[string]string{"index.html": "hi"})
			for round := range 25 {
				st := &Store{Root: t.TempDir(), Keep: tc.keep}
				var extracted sync.WaitGroup
				extracted.Add(tc.workers)
				st.afterExtract = func() { extracted.Done(); extracted.Wait() }

				bodies := make([]*bytes.Buffer, tc.workers)
				for i := range bodies {
					bodies[i] = pack(t, src)
				}
				errs := make(chan error, tc.workers)
				for i := range tc.workers {
					go func() {
						_, err := st.Deploy("docs", bodies[i], nil)
						errs <- err
					}()
				}
				for range tc.workers {
					if err := <-errs; err != nil {
						t.Fatal(err)
					}
				}

				cur, err := st.Current("docs")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(cur, "index.html")); err != nil {
					t.Fatalf("round %d: current %s has no index.html: %v", round, filepath.Base(cur), err)
				}
				for _, sub := range []string{"deployments", "assets"} {
					if n := countDirs(t, filepath.Join(st.Root, "sites/docs", sub)); n != tc.keep {
						t.Fatalf("round %d: %d directories under %s, want %d", round, n, sub, tc.keep)
					}
				}
			}
		})
	}
}

// countDirs counts the directories in dir, skipping .incoming-* ones.
func countDirs(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			n++
		}
	}
	return n
}
