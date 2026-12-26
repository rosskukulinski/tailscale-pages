# tspages

GitHub Pages for your tailnet. Push a directory of static files and get a
private HTTPS site at `https://<site>.<tailnet>.ts.net`. Only devices on your
tailnet can reach it, unless you [make it public](docs/content/funnel.md).

tspages is a community project. It is not affiliated with or endorsed by
Tailscale Inc. Tailscale is a trademark of Tailscale Inc.

```console
$ tspages deploy ./dist --site docs
deployed docs (20261125-192201-a1b2c3)
https://docs.tailnet-name.ts.net
```

One binary embeds Tailscale via [`tsnet`](https://tailscale.com/kb/1244/tsnet)
and runs one tailnet node per site, so each site gets its own MagicDNS name
and certificate. Deploys are atomic and can be rolled back, auth is your
tailnet identity (no tokens), and a GitHub Action gives every PR a preview.

## Quick start

1. Enable MagicDNS and HTTPS certificates, add `tag:pages` and a deploy grant
   to your tailnet policy, and create a `tag:pages` auth key and an OAuth
   client with the `devices:core` write scope
   ([Tailnet setup](docs/content/setup.md)).
2. Install and start the server
   ([Install and run](docs/content/install.md)):

   ```sh
   brew install rosskukulinski/tap/tspages
   export TS_AUTHKEY=tskey-auth-...
   export TSPAGES_OAUTH_CLIENT_ID=... TSPAGES_OAUTH_CLIENT_SECRET=tskey-client-...
   tspages serve -data ./data
   ```
3. Deploy from any device on the tailnet:

   ```sh
   export TSPAGES_SERVER=https://pages.<tailnet>.ts.net
   tspages deploy ./dist --site docs
   ```

## Documentation

The docs live in [`docs/content/`](docs/content/) and read fine on GitHub.
`make docs` builds them into a site with Hugo, and tspages serves its own
docs: `make docs-deploy` publishes them to a tspages server.

| Page | |
|---|---|
| [How it works](docs/content/_index.md#how-it-works) | nodes, atomic deploys, auth, Pages semantics, caching |
| [Install and run](docs/content/install.md) | binaries, container, the data directory, deleted sites' devices |
| [Tailnet setup](docs/content/setup.md) | tags, grants, auth key, per-site viewer access |
| [Deploy](docs/content/deploy.md) | the CLI: deploy, list, delete, rollback |
| [Headers and redirects](docs/content/headers-and-redirects.md) | `_headers` and `_redirects` |
| [Public sites (Funnel)](docs/content/funnel.md) | sharing a site outside the tailnet |
| [GitHub Action](docs/content/github-action.md) | CI deploys, PR previews, securing them |
| [Deploy from a branch](docs/content/branch-deploys.md) | publish a `gh-pages`-style branch, no Actions |
| [API](docs/content/api.md) | the control-plane HTTP API and audit log |

## Layout

```
docs/               Hugo site: content/ is the documentation, layouts/ the theme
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
