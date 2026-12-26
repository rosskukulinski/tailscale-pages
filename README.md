# tspages

GitHub Pages for your tailnet. Push a directory of static files and get a
private HTTPS site at `https://<site>.<tailnet>.ts.net`. Only devices on your
tailnet can reach it, unless you [make it public](#public-sites-funnel).

tspages is a community project. It is not affiliated with or endorsed by
Tailscale Inc. Tailscale is a trademark of Tailscale Inc.

```console
$ tspages deploy ./dist --site docs
deployed docs (20261125-192201-a1b2c3)
https://docs.tailnet-name.ts.net
```

## How it works

```
                    tailnet
┌──────────┐  POST /api/sites/docs/deploy   ┌─────────────── tspages serve ───────────────┐
│ laptop / │ ─────────────────────────────▶ │ pages   (control plane, tsnet node)         │
│   CI     │   (.tar.gz, auth = WhoIs)      │ docs    (tsnet node) ─┐                     │
└──────────┘                                │ blog    (tsnet node) ─┼─▶ data/sites/<name>/ │
┌──────────┐  https://docs.<tailnet>.ts.net │ ...                   │     current ->      │
│ browser  │ ─────────────────────────────▶ │                       │     deployments/<id>│
└──────────┘                                └─────────────────────────────────────────────┘
```

- **One binary, one process.** `tspages serve` embeds Tailscale via
  [`tsnet`](https://tailscale.com/kb/1244/tsnet). It runs one control-plane node
  (`pages`) and one tailnet node per site, so each site gets its own MagicDNS
  name and Let's Encrypt cert. It uses userspace networking, so it needs no
  `NET_ADMIN` or TUN device.
- **Atomic deploys.** Each upload is extracted into an immutable
  `deployments/<id>/` dir, then a `current` symlink is swapped. The last
  3 deployments are kept by default, for future rollbacks.
- **Identity-based auth.** There are no tokens. The control plane calls
  `WhoIs` on every request and checks for a grant capability (or a bootstrap
  allowlist). With `-require-view-grant`, site nodes do the same for viewers
  ([below](#restricting-who-can-view-a-site)).
- **Pages semantics.** `/foo/` serves `foo/index.html`, `/foo` serves `foo.html`,
  `404.html` is the custom not-found page, and `http://` redirects to `https://`.
  `_headers` and `_redirects` files set headers and redirects
  ([below](#headers-and-redirects)).
- **Compression and caching.** At deploy time, text files (`.html`, `.css`,
  `.js`, `.json`, `.svg`, `.xml`, `.txt`, `.wasm`) over 1 KiB get a gzip copy,
  served with `Content-Encoding: gzip` when the browser accepts it (Range
  requests always get the uncompressed file). Each file's sha256 is its
  strong `ETag` (the gzip copy's ETag ends in `-gzip`), so revalidation
  returns `304 Not Modified`. HTML and other files get `Cache-Control:
  no-cache` (always revalidate). Files with a content hash in their name get
  `Cache-Control: public, max-age=31536000, immutable`: the name must end in
  `-` plus 8 or more of `[A-Za-z0-9_-]` including at least one digit, then a
  single extension, as Vite (`index-B1x_3kL9.js`) and webpack
  (`main-3f2a1b4c.js`) emit. Don't give a file a name like that unless its
  content never changes under it. A `_headers` file overrides these defaults. The gzip copies and the manifest of hashes
  are kept beside the deployment (`assets/<id>/`), never in the served tree.

## Tailnet setup

1. Enable **MagicDNS** and **HTTPS certificates** (admin console → DNS).
2. Add a tag and grants to the tailnet policy file:

   ```jsonc
   "tagOwners": {
     "tag:pages": ["autogroup:admin"],
     "tag:ci":    ["autogroup:admin"],
   },
   "grants": [
     // Who can view sites
     {"src": ["autogroup:member"], "dst": ["tag:pages"], "ip": ["tcp:80", "tcp:443"]},
     // Who can deploy: site names or globs ("*", "docs-pr-*")
     {
       "src": ["autogroup:admin"],
       "dst": ["tag:pages"],
       "app": {"github.com/rosskukulinski/tspages": [{"deploy": ["*"]}]},
     },
     // GitHub Actions runners (see "GitHub" below)
     {"src": ["tag:ci"], "dst": ["tag:pages"], "ip": ["tcp:443"]},
     {
       "src": ["tag:ci"],
       "dst": ["tag:pages"],
       "app": {"github.com/rosskukulinski/tspages": [{"deploy": ["docs", "docs-pr-*"]}]},
     },
   ],
   ```

   Upgrading from v0.1.0: the capability was
   `github.com/rosskukulinski/tspages`. Rename it in your grants, or
   start the server with `--capability github.com/rosskukulinski/tspages`
   (or `TSPAGES_CAPABILITY`) to keep the old one.

3. Create an auth key that is **tagged `tag:pages`, reusable, pre-approved,
   and not ephemeral**. Each new site registers a new node with it.

4. Create an **OAuth client** (admin console → Settings → Trust credentials)
   with the **`devices:core` write scope**, and pick `tag:pages` when it asks
   for tags. `tspages serve` uses it to remove a site's device from the
   tailnet when the site is deleted, and won't start without it
   ([why, and what it can do](#deleted-sites-and-their-devices)).

Before the grant exists, you can bootstrap with
`TSPAGES_ALLOW_USERS=you@example.com`. Use `curl https://pages.<tailnet>.ts.net/api/whoami`
to see what the server thinks you are.

### Restricting who can view a site

By default, anyone the policy lets reach `tag:pages` on 443 can read every
site. There are two ways to narrow that, and they combine.

**View grants (`-require-view-grant`).** Start the server with
`-require-view-grant` (or `TSPAGES_REQUIRE_VIEW_GRANT=true`). Each site
node then calls `WhoIs` on the caller and serves the site only if a grant
of the tspages capability lists the site under `view`, with the same names
and globs as `deploy`. Everyone else gets a bare `403` with none of the
site's content or headers.

```jsonc
"grants": [
  // Network access is still needed to reach the sites at all.
  {"src": ["autogroup:member"], "dst": ["tag:pages"], "ip": ["tcp:80", "tcp:443"]},
  // Everyone can view the docs; only the platform group sees internal-*.
  {
    "src": ["autogroup:member"],
    "dst": ["tag:pages"],
    "app": {"github.com/rosskukulinski/tspages": [{"view": ["docs"]}]},
  },
  {
    "src": ["group:platform"],
    "dst": ["tag:pages"],
    "app": {"github.com/rosskukulinski/tspages": [{"view": ["internal-*"]}]},
  },
],
```

- `deploy` does not imply `view`. Grant both to people who need both.
- It needs nothing per site: one tag, and new sites (PR previews too) are
  covered by globs as soon as they're deployed. A site no grant matches is
  closed to everyone.
- Callers without a grant can still reach the node and see that it exists;
  they just get a 403.
- A [public site](#public-sites-funnel) is the exception: Funnel requests
  have no tailnet identity and skip the check. Tailnet requests to it are
  still checked.
- Each site node caches a caller's result for 30 seconds (5 for a denial),
  so a policy change takes up to that long to apply to someone who just
  loaded the site.
- The control plane (`https://pages...`) is filtered the same way. Its
  index, `/api/sites`, `/sites/{name}`, `/api/sites/{name}/deployments`
  and `/api/audit` show a caller only the sites a grant lists under `view`
  or `deploy` (and everything to `-allow-users`). A site the caller can't
  see answers `404`, as if it didn't exist, and `/api/audit` drops its
  entries, deleted sites' entries included. `/api/whoami` stays open, so a
  refused caller can see what the server thinks they are. The control
  plane checks the caller with its own `WhoIs`, so the grants must reach
  it as well: with the single `tag:pages` above, they do.

Without `-require-view-grant`, which is the default, any device that can
reach the control node on port 443 can read all of it: every site's name,
the deployers' login names (usually email addresses), the names of source
repositories and branches (private ones included), and the change history,
also for deleted sites. The viewer grant above (`autogroup:member` to
`tag:pages` on 80 and 443) reaches the control node too, because it
registers with the same auth key and tag as the sites. Turn the flag on to
restrict it.

**Per-site tags (network level, stronger).** Tailscale itself can keep
traffic from reaching a site: give the site's node its own tag and grant
network access per tag. Callers without the grant can't connect to the
node or see it in their device list, and nothing reaches tspages at all.
tspages registers every node with its auth key's tag (`tag:pages`), so you
retag a site's device yourself after its first deploy (admin console →
Machines → the site → Edit ACL tags, or the `POST /api/v2/device/{id}/tags`
API):

```jsonc
"tagOwners": {
  "tag:pages":          ["autogroup:admin"],
  "tag:pages-internal": ["autogroup:admin"],
},
"grants": [
  // Sites still tagged tag:pages, and the control plane: everyone.
  {"src": ["autogroup:member"], "dst": ["tag:pages"], "ip": ["tcp:80", "tcp:443"]},
  // Sites retagged tag:pages-internal: the platform group only.
  {"src": ["group:platform"], "dst": ["tag:pages-internal"], "ip": ["tcp:80", "tcp:443"]},
],
```

The cost is operational: every restricted site needs a policy tag and a
manual retag, and a site starts out as `tag:pages`, open to everyone,
until you retag it. That includes each new PR preview and a site that is
deleted and deployed again (it registers as a new device). A site that
loses its node state in the data directory comes back as a new device too.
For sites that appear automatically, prefer view grants, or use both: view
grants for every site, plus a separate tag for the few that must be
invisible at the network level.

## Install

```sh
# macOS or Linux, with Homebrew
brew install rosskukulinski/tap/tspages

# or any Linux or macOS machine (amd64, arm64): checks the download against
# the release's checksums.txt, installs to /usr/local/bin or ~/.local/bin
curl -fsSL https://github.com/rosskukulinski/tspages/releases/latest/download/install.sh | sh

# or from source, with Go
go install github.com/rosskukulinski/tspages/cmd/tspages@latest
```

The same `tspages` binary runs the server and deploys to it. CI doesn't
need it: the [GitHub Action](#github) talks to the API directly. The
server also comes as a container image (see [Run it](#run-it)).

`TSPAGES_VERSION=v0.1.0` pins the install script to a release, and
`TSPAGES_INSTALL_DIR` picks where it goes. Tarballs for every platform are on
[Releases](https://github.com/rosskukulinski/tspages/releases), with build
provenance you can check:
`gh attestation verify tspages_<version>_linux_amd64.tar.gz -R rosskukulinski/tspages`.

## Run it

```sh
export TS_AUTHKEY=tskey-auth-...
export TSPAGES_OAUTH_CLIENT_ID=... TSPAGES_OAUTH_CLIENT_SECRET=tskey-client-...
tspages serve -data ./data
```

From a checkout, `make run` does the same with those variables set. Settings
come from flags or the environment; `.env.example` lists the common ones. The
credentials are read from the environment only, so they don't show up in `ps`.

Keep the data directory. It holds the sites and each node's tailnet state,
and if you lose it every site re-registers as a new node. A new site
node starts with a copy of the control node's Let's Encrypt account key
(`certs/acme-account.key.pem` in its node state), so it doesn't register its own
account and run into Let's Encrypt's limit of 10 registrations per IP every
3 hours.

### Or in a container

```sh
cp .env.example .env    # fill in TS_AUTHKEY and TSPAGES_OAUTH_CLIENT_*
docker run -d --name tspages --restart unless-stopped \
  --env-file .env -v "$PWD/data:/data" \
  ghcr.io/rosskukulinski/tspages:0.1
```

No ports to publish: every node listens on the tailnet, not on the host.
`:0.1` follows 0.1.x patch releases. Pin `:0.1.0` to stay on one release.

### Deleted sites and their devices

Logging a node out of the tailnet only expires its key: the device stays in
the admin console, and may keep its name. So when a site is deleted (by
`tspages delete`, or by the Action when a PR closes), the server logs its node
out and then deletes the device through the Tailscale API, as the OAuth client
in `TSPAGES_OAUTH_CLIENT_ID` and `TSPAGES_OAUTH_CLIENT_SECRET`.

- **It's required.** `tspages serve` exits if either variable is missing or
  the API rejects the client. If the API can't be reached at startup, the
  server logs that and starts anyway. **Upgrading from a version without
  this:** create the client ([Tailnet setup](#tailnet-setup), step 4) and set
  both variables first, or the server won't come back up.
- **Guard the secret.** Tailscale describes `devices:core` as able to
  "authorize or remove machines", and doesn't say that the client's tags limit
  which ones. Assume that whoever has the secret can remove any device on the
  tailnet. tspages itself only deletes the device ID its own node reported,
  and never looks devices up by name.
- **If the API call fails**, the site is still deleted, and the server's log
  names the device left behind. Remove it by hand: admin console → Machines →
  the device → Remove.
- **Devices that expired earlier aren't cleaned up.** Sites deleted before
  you upgraded have left theirs behind. Look for expired `tag:pages` machines
  that no longer match a site in `tspages list`, and remove them the same way.

## Deploy

```sh
export TSPAGES_SERVER=https://pages.<tailnet>.ts.net

tspages deploy ./examples/hello              # site name defaults to dir name
tspages deploy -site docs ./dist
tspages list
tspages delete docs                          # also removes the docs node from the tailnet
tspages deployments docs                     # retained deployments, newest first; * marks the live one
tspages rollback docs                        # make the deployment before the live one live again
tspages rollback docs 20250102-150405.000-abc123   # or a specific retained deployment
tspages publish docs                         # serve docs on the public internet too (Funnel)
tspages unpublish docs                       # back to tailnet-only
```

The server keeps the last `-keep` deployments of each site (default 3).
Rollback only moves the live pointer: it neither prunes nor creates a
deployment, and the next deploy prunes by age as usual.

An upload is at most `-max-upload-mb` MiB compressed (default 512). Once
extracted, one deployment may hold at most `-max-files` entries, files plus
directories (default 100,000), and 1 GiB of file contents. A deploy past
either limit is rejected and nothing goes live.

Two limits protect the whole server, whoever deploys (branch sync included):

- **`-max-sites`** (default 100, `0` for no limit) caps how many sites exist.
  Every site is a tailnet device and a Tailscale client in the server's
  memory, so a glob grant could otherwise use up both. A deploy that would
  create one more site is refused with `409 Conflict`. Existing sites can
  always be deployed, even when there are already more than the limit. Delete
  sites you no longer need, such as previews whose cleanup job never ran, or
  raise the limit.
- **At most 4 deploys run at once.** Further ones wait for their turn before
  the server reads the upload (or, for branch sync, downloads it). The CLI
  gives up after 10 minutes, waiting included. The GitHub Action has no
  limit of its own: it waits until the step's or job's `timeout-minutes`.

When run inside GitHub Actions, the CLI automatically records the commit,
ref and run URL with the deployment.

## Headers and redirects

Put a `_headers` or `_redirects` file at the root of the deployed directory,
as on Cloudflare Pages and Netlify. Both are checked at deploy time: a
syntax error rejects the deploy (`400`, naming the file and line), so a bad
file never goes live. The files themselves are never served (they 404), and
only the root ones count. Rules belong to their deployment, so a rollback
brings back that deployment's rules. Deployments made before this feature
have no rules.

`_redirects` has one rule per line, `from to [status]` (302 when the status
is left out). Lines starting with `#` are comments.

```
/old                /new
/blog/:year/:slug   /posts/:year/:slug   301
/docs/*             /v2/:splat           308
/chat/*             https://example.com/:splat  301
/app/*              /app/index.html      200
```

- `:name` matches one path segment (no `/`); a single `*` matches the rest
  of the path, including nothing. Use them in the destination as `:name`
  and `:splat`. Patterns match the whole path, and a trailing slash
  counts: `/a` doesn't match `/a/`.
- Statuses: 301, 302, 307 and 308 redirect, to a path on the site or an
  `http(s)://` URL. 200 serves the destination path from this site instead
  (a rewrite; the destination can't be another origin).
- The first matching rule in the file wins, and rules apply even where a
  file exists. A rewrite isn't matched against the rules again.
- The request's query string is passed on, unless the destination has one.
- Not supported: matching on query strings, hosts, countries or cookies,
  proxying, `!` (force), and statuses other than those above.
- Placeholder values are percent-encoded when substituted, so they can't
  add a query string or fragment, and can't make a path destination
  protocol-relative (`//host`). Placeholders can't appear in a URL's host.
- Limits: 2,100 rules, 1,000 bytes per line, 1 MiB per file. Requests whose
  path is longer than 4,096 bytes (after decoding) get `414 URI Too Long`
  before any rule runs.

`_headers` has a path pattern on its own line, followed by indented header
lines:

```
/*
  X-Frame-Options: DENY
  Content-Security-Policy: default-src 'self'
/assets/*
  Cache-Control: public, max-age=3600
  ! X-Robots-Tag
```

- Patterns work as in `_redirects`, and values can use `:name` and
  `:splat`.
- Every matching rule applies, in file order. `Name: value` replaces the
  server's default (such as `Cache-Control`); if an earlier
  rule already set the header, the value is appended, comma-separated.
  `! Name` removes the header, whether a default or set by an earlier rule.
- Headers are matched on the request path (not a rewrite's destination) and
  apply to every response except redirects, including 404s.
- Headers that frame the body or the connection (`Content-Length`,
  `Content-Encoding`, `Transfer-Encoding`, `Connection`, ...) can't be set.
  `Content-Length`, `Accept-Ranges` and `Last-Modified` are set while
  serving and can't be removed.
- Limits: 100 rules, 2,000 bytes per line, 1 MiB per file.

## Public sites (Funnel)

Sites are tailnet-only by default. `tspages publish <site>` also serves a site
on the public internet through [Tailscale Funnel](https://tailscale.com/kb/1223/funnel),
at the same `https://<site>.<tailnet>.ts.net` URL. `tspages unpublish <site>`
takes it back to tailnet-only. Both take effect immediately, without restarting
anything.

- **Public is a site setting, not a deployment setting.** It is stored in
  `data/sites/<site>/site.json`, stays on across deploys and restarts, and is
  cleared only by `unpublish` or by deleting the site.
- **Only site nodes go on Funnel.** The control plane (`pages`) is never
  exposed, so deploying, publishing and the site index stay tailnet-only.
- `tspages list`, `/api/sites` (`public`, `public_live`), the index page and
  the site's `/sites/<name>` page show
  which sites are public. "public (Funnel down)" means the site is marked
  public but Funnel failed to start for it after a restart; the server log
  says why.

Publishing needs two things in the tailnet policy:

```jsonc
// 1. Let the tspages nodes use Funnel.
"nodeAttrs": [
  {"target": ["tag:pages"], "attr": ["funnel"]},
],
"grants": [
  // 2. Let someone publish: site names or globs, as for "deploy".
  {
    "src": ["autogroup:admin"],
    "dst": ["tag:pages"],
    "app": {"github.com/rosskukulinski/tspages": [{"deploy": ["*"], "public": ["docs"]}]},
  },
],
```

Without the `funnel` node attribute, `publish` fails with an error saying so,
and the site stays tailnet-only. A `deploy` grant does not allow publishing,
and neither does `-allow-users`: making a site public always takes a
`"public"` grant.

**Before you publish, know that:**

- A public site is fully public. Funnel requests carry no tailnet identity, so
  [view grants](#restricting-who-can-view-a-site) can't apply to them: with
  `-require-view-grant`, Funnel visitors to a public site skip the view check.
  Tailnet visitors are still checked, so someone on the tailnet without a
  `view` grant gets 403 on the tailnet but can still read the site from off
  the tailnet through Funnel. Publishing a site in effect grants view to
  everyone.
- Publishing takes something built to be tailnet-only and puts it on the
  internet. Anyone who can deploy to a public site can put content in front of
  the whole internet, so give `deploy` grants on public sites as carefully as
  `public` grants.
- Funnel serves only on port 443 here. The `http://` redirect stays
  tailnet-only.

## GitHub

The repo doubles as a GitHub Action, the tspages counterpart of
`actions/deploy-pages`. The runner joins your tailnet as an ephemeral `tag:ci`
node and pushes the built site. Nothing on the tailnet has to be exposed to
GitHub, and no webhooks or Funnel are involved.

```yaml
jobs:
  deploy:
    runs-on: ubuntu-latest
    environment:
      name: tspages
      url: ${{ steps.pages.outputs.page_url }}   # "View deployment" button in GitHub
    steps:
      - uses: actions/checkout@v4
      - run: npm ci && npm run build
      - id: pages
        uses: rosskukulinski/tspages@v0
        with:
          server: https://pages.<tailnet>.ts.net
          path: dist
          oauth-client-id: ${{ secrets.TS_OAUTH_CLIENT_ID }}
          oauth-secret: ${{ secrets.TS_OAUTH_SECRET }}
```

| Input             | Default         | |
|-------------------|-----------------|---|
| `server`          | (required)      | control plane URL |
| `path`            | `dist`          | built site root (must contain `index.html`) |
| `site`            | repo name       | lowercased; `_` and `.` become `-` |
| `preview`         | `auto`          | on `pull_request` events, deploy to `<site>-pr-<n>` |
| `command`         | `deploy`        | `deploy` or `delete` |
| `oauth-client-id`, `oauth-secret` | empty | join the tailnet via `tailscale/github-action`; omit if you connect yourself |
| `tags`            | `tag:ci`        | tags for the ephemeral runner node |
| `github-token`    | `github.token`  | on `delete`, marks the PR's GitHub deployments inactive |
| `environment`     | `preview`       | environment whose deployments `delete` marks inactive |

Outputs: `page_url`, `site`, `deployment`. Each run also writes a job summary.

**PR previews.** [`examples/workflows/tspages.yml`](examples/workflows/tspages.yml)
is a complete workflow: pushes to `main` deploy the site, every PR gets
`https://<repo>-pr-<n>.<tailnet>.ts.net` with a "View deployment" link on the
PR, and the preview is deleted when the PR closes. Use a glob grant
(`"<repo>-pr-*"`) so CI can manage only its own previews.

When it deletes a preview, the action also marks the PR's deployments in the
`environment` input's environment (default `preview`) inactive, so the "View
deployment" link stops pointing at a removed hostname. The job running
`command: delete` needs `permissions: { deployments: write }`, as
`cleanup-preview` in the example has. Without it the site is still deleted and
the action logs a warning.

**Setup:** create a Tailscale OAuth client (scope: `auth_keys`, tag `tag:ci`),
store it as `TS_OAUTH_CLIENT_ID` / `TS_OAUTH_SECRET` secrets, and add the
`tag:ci` grants above. Fork PRs don't receive secrets, so they get no preview.

### Securing CI deploys

The setup above uses one OAuth client and one tag (`tag:ci`) for both
production and previews. That's simple, but it has three consequences:

- **A PR can deploy to production.** A `pull_request` run for a branch in
  the same repository gets the repository's secrets and runs the workflow
  file from the PR. Anyone who can push a branch can edit the workflow in
  their PR (`preview: false`, or a `curl` to the API) and replace the
  production site, with no review and no merge. Branch protection on `main`
  doesn't stop this.
- **Every repository holding the client can deploy every site `tag:ci` is
  granted.** The client mints `tag:ci` auth keys, and the grant is on the
  tag, not on the repository.
- **The runner stays on the tailnet.** After the action's "Connect to
  tailnet" step, the rest of the job, including tests and scripts from the
  PR, can reach whatever `tag:ci` can.

To close these gaps, split production from previews:

1. **Two tags and two OAuth clients** (scope `auth_keys`): `tag:ci-preview`
   can deploy only `<repo>-pr-*`, and `tag:ci` can deploy only `<repo>`:

   ```jsonc
   "tagOwners": {
     "tag:ci":         ["autogroup:admin"],
     "tag:ci-preview": ["autogroup:admin"],
   },
   "grants": [
     {"src": ["tag:ci", "tag:ci-preview"], "dst": ["tag:pages"], "ip": ["tcp:443"]},
     {
       "src": ["tag:ci"],
       "dst": ["tag:pages"],
       "app": {"github.com/rosskukulinski/tspages": [{"deploy": ["docs"]}]},
     },
     {
       "src": ["tag:ci-preview"],
       "dst": ["tag:pages"],
       "app": {"github.com/rosskukulinski/tspages": [{"deploy": ["docs-pr-*"]}]},
     },
   ],
   ```

2. **Production credentials only on the default branch.** Store the
   production client's ID and secret as *environment* secrets on the
   `tspages` environment. Then restrict that environment to the default
   branch (Settings → Environments → Deployment branches and tags). Store
   the preview client's credentials as *repository* secrets.

   A job gets an environment's secrets only if it names the environment and
   passes the environment's branch rule. Environment secrets also take
   precedence over repository secrets of the same name. So the workflow
   keeps using `secrets.TS_OAUTH_CLIENT_ID` and `secrets.TS_OAUTH_SECRET`,
   and a PR run only ever sees the preview client.

3. **Pass the matching tag.** In the deploy job, set
   `tags: ${{ github.event_name == 'pull_request' && 'tag:ci-preview' || 'tag:ci' }}`.
   In `cleanup-preview`, set `tags: tag:ci-preview`.

Also:

- **One pair of tags per repository** (`tag:ci-docs`, `tag:ci-docs-preview`,
  and so on) when repositories shouldn't be able to deploy each other's
  sites.
- **Keep the action as the last step of its job**, or give it a job of its
  own, so nothing from the PR runs on the tailnet after it connects.
- **Pin the action to a commit SHA.** `@v0` moves with every release.
  Pinning makes updates explicit, and Dependabot can still bump the pin.

The action talks to the API with `tar`, `curl` and `jq`, so it needs no Go
toolchain or binary download. It runs on Linux and macOS runners.

## Deploy from a branch

The counterpart of GitHub Pages' "deploy from a branch" mode: the server
publishes whatever is committed to a branch of built files (e.g. `gh-pages`).
It needs no Actions, no runner on the tailnet and no webhooks; the server only
makes outbound requests to the GitHub API.

List the sites in a YAML file and pass it to `serve`:

```yaml
# sites.yaml
sites:
  - site: docs              # site name, as for `tspages deploy`
    repo: octo-org/docs     # owner/name on GitHub
    branch: gh-pages
  - site: handbook
    repo: octo-org/handbook
    branch: main
    path: public            # optional: serve this subdirectory (default: repo root)
```

```sh
tspages serve -sites-config sites.yaml     # or TSPAGES_SITES_CONFIG=sites.yaml
```

| Flag / env                                   | Default                  | |
|----------------------------------------------|--------------------------|---|
| `-sites-config` / `TSPAGES_SITES_CONFIG`     | empty (feature off)      | path to `sites.yaml` |
| `-poll-interval`                             | `60s`                    | how often each branch is checked |
| `-github-api` / `TSPAGES_GITHUB_API`         | `https://api.github.com` | REST API base, e.g. `https://ghe.example.com/api/v3` |
| `TSPAGES_GITHUB_TOKEN`                       | empty                    | token for private repos |

The file is read once at startup and validated: a bad site name, repo,
branch or path, a duplicate site, or an unknown key stops the server. Edit it
and restart to change the mappings.

Each poll is a conditional request for the branch (`If-None-Match` with the
last ETag), so an unchanged branch costs a `304`; with a token, GitHub
doesn't count those against the rate limit. When the head moves, the server downloads that
commit's tarball (bounded by `-max-upload-mb`), keeps only `path` if set,
and deploys it like an API deploy: `index.html` must be at the root, the
commit, branch and repo link are recorded, the deployer shows as
`branch-sync`, and the site's node comes up. A head that is already live (per
the stored deployment metadata) is not redeployed, including after a
restart. The configured `path` is recorded too, so changing only `path` in
`sites.yaml` redeploys the current head on the next restart. Errors are
logged and retried on the next poll; one failing site doesn't affect the
others.

**The branch is the source of truth.** For a site listed in `sites.yaml`,
API deploys and deletes (`tspages deploy`, `tspages delete` and the GitHub
Action) are refused with `409 Conflict` and a message naming the repo and branch, e.g.
`site docs is managed by sites.yaml (repo octo-org/docs, branch gh-pages)`.
Push to the branch instead, or remove the site from `sites.yaml` and
restart to manage it by hand. `tspages rollback` still works, for
emergencies: the rolled-back deployment stays live, across restarts, until
the branch's head next moves, when the new head is deployed. The server
doesn't redeploy a head it has already deployed.

**Private repos:** create a fine-grained personal access token with
read-only **Contents** access to the repos and set `TSPAGES_GITHUB_TOKEN` in
the server's environment. Public repos work without it, but unauthenticated
requests share GitHub's limit of 60 an hour per IP, which one site at the
default interval already uses up. Set a token (any read-only one will do for
public repos) or raise `-poll-interval`.

**Limitations:**
- GitHub (and GitHub Enterprise Server) only; no generic git hosts.
- Polling, not webhooks: a push goes live within one interval.
- Git LFS files and submodules are not included in GitHub's tarballs;
  symlinks are skipped.

## API

| Method | Path                         | Auth   | Body / result            |
|--------|------------------------------|--------|--------------------------|
| GET    | `/`                          | tailnet| HTML site index          |
| GET    | `/sites/{name}`              | tailnet| HTML page: retained deployments (live one marked) and the site's audit history |
| GET    | `/api/sites`                 | tailnet| JSON list                |
| GET    | `/api/whoami`                | tailnet| caller identity + grants: `login`, `node`, `tagged`, `tags` (a tagged node's ACL tags), `rules` |
| POST   | `/api/sites/{name}/deploy`   | deploy | `application/gzip` tarball; `index.html` required at root. 409 if it would exceed `-max-sites` or the site is managed by `sites.yaml`. Optional headers `X-Tspages-Source-Url`, `-Commit`, `-Ref`, `-Run-Url` |
| GET    | `/api/sites/{name}/deployments` | tailnet | JSON list of retained deployments, newest first (`id`, `created_at`, `current`, `meta`) |
| POST   | `/api/sites/{name}/rollback` | deploy | optional JSON `{"deployment": "<id>"}`; default is the deployment before the current one. 404 for an unknown ID, 409 if there is no older deployment |
| DELETE | `/api/sites/{name}`          | deploy | 204                      |
| GET    | `/api/audit?site=&limit=`    | tailnet| JSON audit entries, newest first; `site` filters, `limit` defaults to 100 (at most 1000). `X-Tspages-Truncated: true` means older entries may exist beyond the part of the log that is searched |
| POST   | `/api/sites/{name}/publish`  | public | serve the site on Funnel too; `{"site","public":true,"url"}`. 409 if Funnel can't be enabled (for example, no `funnel` node attribute) |
| POST   | `/api/sites/{name}/unpublish`| public | back to tailnet-only; `{"site","public":false,"url"}` |

State-changing requests (anything but `GET`, `HEAD` or `OPTIONS`) made by a
web page on another origin, including another site on the tailnet, get 403;
the CLI, the Action and `curl` send no `Origin` or `Sec-Fetch-Site` header
and aren't affected.

### Audit log

Every successful deploy (through the API or branch sync), rollback,
delete, publish and unpublish appends one JSON line to `<data>/audit.jsonl`:
`time`, `action` (`deploy`, `rollback`, `delete`, `publish`, `unpublish`),
`site`, `deployment` (the one deployed, rolled back to, or live when the site
was deleted, published or unpublished), `by` (login name; for a tagged
node its tags, then the node name it chose, as `tag:ci (github-runner-1234)`;
or `branch-sync`) and that deployment's `meta`. The file is
append-only and **never pruned**, so it outlives pruned deployments and
deleted sites. It grows by a few hundred bytes per action; rotate or
truncate it yourself (while `tspages serve` is stopped) if that ever
matters.

`/api/audit` and the site pages search only the last 4 MiB of the file (roughly
10,000 entries), newest first, so a request costs the same however long
the log gets. When that leaves out entries that might have matched, the API
sets `X-Tspages-Truncated: true` and the site page says so. A deleted site's
page answers `404` once its entries are further back than that. The file
itself still has everything.

Refused deploys, rollbacks, deletes, publishes and unpublishes are not in
the audit log; they go to the server's log as
`denied action=deploy site=docs by=<identity>: <reason>`.

## Layout

```
cmd/tspages/        CLI: serve, deploy, list, delete, deployments, rollback, publish, unpublish
internal/server/    tsnet nodes, control API, auth, static file serving
internal/store/     on-disk deployments, safe tar extraction, atomic swap, pruning
internal/audit/     append-only audit log (audit.jsonl)
internal/rules/     _headers and _redirects: parsing, matching
internal/archive/   directory → .tar.gz (client side)
internal/client/    control-plane HTTP client
internal/tsapi/     Tailscale API client: deletes a removed site's device
internal/branchsync/ deploy from a GitHub branch: sites.yaml, polling, tarball rewrite
action.yml          GitHub Action (composite) → scripts/action.sh
scripts/            install.sh, Homebrew formula, release and CI helpers
examples/           sample site + workflow
```

## Roadmap

Tracked as [issues](https://github.com/rosskukulinski/tspages/issues).
`agent-ready` issues are scoped and decided; `needs-decision` issues are
waiting on a design call (see [AGENTS.md](AGENTS.md)).

- [x] GitHub Action with PR previews
- [x] `tspages rollback` ([#1](https://github.com/rosskukulinski/tspages/issues/1))
- [x] Per-site viewer access control ([#2](https://github.com/rosskukulinski/tspages/issues/2))
- [ ] Mark GitHub deployments inactive when a preview is deleted ([#3](https://github.com/rosskukulinski/tspages/issues/3))
- [x] Deploy straight from a branch, no Actions needed ([#4](https://github.com/rosskukulinski/tspages/issues/4))
- [x] Optional Funnel per site for public sharing ([#5](https://github.com/rosskukulinski/tspages/issues/5))
- [x] Custom headers and redirects: `_headers`, `_redirects` ([#6](https://github.com/rosskukulinski/tspages/issues/6))
- [x] Compression and cache headers ([#7](https://github.com/rosskukulinski/tspages/issues/7))
- [ ] Deploy history and audit log in the index UI ([#8](https://github.com/rosskukulinski/tspages/issues/8))
- [ ] Concurrent node startup ([#9](https://github.com/rosskukulinski/tspages/issues/9))

## License

BSD 3-Clause. See [LICENSE](LICENSE).
