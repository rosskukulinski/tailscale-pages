# Tailscale Pages

GitHub Pages for your tailnet. Push a directory of static files and get a
private HTTPS site at `https://<site>.<tailnet>.ts.net`. Only devices on your
tailnet can reach it.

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
  allowlist).
- **Pages semantics.** `/foo/` serves `foo/index.html`, `/foo` serves `foo.html`,
  `404.html` is the custom not-found page, and `http://` redirects to `https://`.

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
       "app": {"github.com/rosskukulinski/tailscale-pages": [{"deploy": ["*"]}]},
     },
     // GitHub Actions runners (see "GitHub" below)
     {"src": ["tag:ci"], "dst": ["tag:pages"], "ip": ["tcp:443"]},
     {
       "src": ["tag:ci"],
       "dst": ["tag:pages"],
       "app": {"github.com/rosskukulinski/tailscale-pages": [{"deploy": ["docs", "docs-pr-*"]}]},
     },
   ],
   ```

3. Create an auth key that is **tagged `tag:pages`, reusable, pre-approved,
   and not ephemeral**. Each new site registers a new node with it.

Before the grant exists, you can bootstrap with
`TSPAGES_ALLOW_USERS=you@example.com`. Use `curl https://pages.<tailnet>.ts.net/api/whoami`
to see what the server thinks you are.

## Install

- **Binaries:** download `tspages_<version>_<os>_<arch>.tar.gz` from
  [Releases](https://github.com/rosskukulinski/tailscale-pages/releases)
  (`gh release download -R rosskukulinski/tailscale-pages -p '*darwin_arm64*'`).
- **Container:** `ghcr.io/rosskukulinski/tailscale-pages:<version>` (linux/amd64, linux/arm64).
- **Source:** `go install github.com/rosskukulinski/tailscale-pages/cmd/tspages@latest`.

## Run it

```sh
cp .env.example .env    # fill in TS_AUTHKEY
docker compose up -d --build
```

Or run it locally: `TS_AUTHKEY=... make run`.

## Deploy

```sh
go install github.com/rosskukulinski/tailscale-pages/cmd/tspages@latest
export TSPAGES_SERVER=https://pages.<tailnet>.ts.net

tspages deploy ./examples/hello              # site name defaults to dir name
tspages deploy -site docs ./dist
tspages list
tspages delete docs                          # also removes the docs node from the tailnet
tspages deployments docs                     # retained deployments, newest first; * marks the live one
tspages rollback docs                        # make the deployment before the live one live again
tspages rollback docs 20250102-150405.000-abc123   # or a specific retained deployment
```

The server keeps the last `-keep` deployments of each site (default 3).
Rollback only moves the live pointer: it neither prunes nor creates a
deployment, and the next deploy prunes by age as usual.

When run inside GitHub Actions, the CLI automatically records the commit,
ref and run URL with the deployment.

## GitHub

The repo doubles as a GitHub Action, the Tailscale Pages counterpart of
`actions/deploy-pages`. The runner joins your tailnet as an ephemeral `tag:ci`
node and pushes the built site. Nothing on the tailnet has to be exposed to
GitHub, and no webhooks or Funnel are involved.

```yaml
jobs:
  deploy:
    runs-on: ubuntu-latest
    environment:
      name: tailscale-pages
      url: ${{ steps.pages.outputs.page_url }}   # "View deployment" button in GitHub
    steps:
      - uses: actions/checkout@v4
      - run: npm ci && npm run build
      - id: pages
        uses: rosskukulinski/tailscale-pages@v0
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

**PR previews.** [`examples/workflows/tailscale-pages.yml`](examples/workflows/tailscale-pages.yml)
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

The action talks to the API with `tar`, `curl` and `jq`, so it needs no Go
toolchain or binary download. It runs on Linux and macOS runners.

## API

| Method | Path                         | Auth   | Body / result            |
|--------|------------------------------|--------|--------------------------|
| GET    | `/`                          | tailnet| HTML site index          |
| GET    | `/api/sites`                 | tailnet| JSON list                |
| GET    | `/api/whoami`                | tailnet| caller identity + grants |
| POST   | `/api/sites/{name}/deploy`   | deploy | `application/gzip` tarball; `index.html` required at root. Optional headers `X-Tspages-Source-Url`, `-Commit`, `-Ref`, `-Run-Url` |
| GET    | `/api/sites/{name}/deployments` | tailnet | JSON list of retained deployments, newest first (`id`, `created_at`, `current`, `meta`) |
| POST   | `/api/sites/{name}/rollback` | deploy | optional JSON `{"deployment": "<id>"}`; default is the deployment before the current one. 404 for an unknown ID, 409 if there is no older deployment |
| DELETE | `/api/sites/{name}`          | deploy | 204                      |

## Layout

```
cmd/tspages/        CLI: serve, deploy, list, delete, deployments, rollback
internal/server/    tsnet nodes, control API, auth, static file serving
internal/store/     on-disk deployments, safe tar extraction, atomic swap, pruning
internal/archive/   directory → .tar.gz (client side)
internal/client/    control-plane HTTP client
action.yml          GitHub Action (composite) → scripts/action.sh
examples/           sample site + workflow
```

## Roadmap

Tracked as [issues](https://github.com/rosskukulinski/tailscale-pages/issues).
`agent-ready` issues are scoped and decided; `needs-decision` issues are
waiting on a design call (see [AGENTS.md](AGENTS.md)).

- [x] GitHub Action with PR previews
- [ ] `tspages rollback` ([#1](https://github.com/rosskukulinski/tailscale-pages/issues/1))
- [ ] Per-site viewer access control ([#2](https://github.com/rosskukulinski/tailscale-pages/issues/2))
- [ ] Mark GitHub deployments inactive when a preview is deleted ([#3](https://github.com/rosskukulinski/tailscale-pages/issues/3))
- [ ] Deploy straight from a branch, no Actions needed ([#4](https://github.com/rosskukulinski/tailscale-pages/issues/4))
- [ ] Optional Funnel per site for public sharing ([#5](https://github.com/rosskukulinski/tailscale-pages/issues/5))
- [ ] Custom headers and redirects: `_headers`, `_redirects` ([#6](https://github.com/rosskukulinski/tailscale-pages/issues/6))
- [ ] Compression and cache headers ([#7](https://github.com/rosskukulinski/tailscale-pages/issues/7))
- [ ] Deploy history and audit log in the index UI ([#8](https://github.com/rosskukulinski/tailscale-pages/issues/8))
- [ ] Concurrent node startup ([#9](https://github.com/rosskukulinski/tailscale-pages/issues/9))

## License

BSD 3-Clause. See [LICENSE](LICENSE).
