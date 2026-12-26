---
title: Deploy from a branch
weight: 70
---

# Deploy from a branch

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
