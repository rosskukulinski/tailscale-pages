---
title: GitHub Action
weight: 60
---

# GitHub Action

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

**PR previews.** [`examples/workflows/tspages.yml`](https://github.com/rosskukulinski/tspages/blob/main/examples/workflows/tspages.yml)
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
`tag:ci` grants from [Tailnet setup](setup.md). Fork PRs don't receive secrets, so they get no preview.

## Securing CI deploys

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
