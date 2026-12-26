---
title: API
weight: 80
---

# API

| Method | Path                         | Auth   | Body / result            |
|--------|------------------------------|--------|--------------------------|
| GET    | `/`                          | tailnet| HTML site index          |
| GET    | `/sites/{name}`              | tailnet| HTML page: retained deployments (live one marked) and the site's audit history |
| GET    | `/api/sites`                 | tailnet| JSON list                |
| GET    | `/api/whoami`                | tailnet| caller identity + grants: `login`, `node`, `tagged`, `tags` (a tagged node's ACL tags), `rules` |
| POST   | `/api/sites/{name}/deploy`   | deploy | `application/gzip` tarball; `index.html` required at root. Optional headers `X-Tspages-Source-Url`, `-Commit`, `-Ref`, `-Run-Url` |
| GET    | `/api/sites/{name}/deployments` | tailnet | JSON list of retained deployments, newest first (`id`, `created_at`, `current`, `meta`) |
| POST   | `/api/sites/{name}/rollback` | deploy | optional JSON `{"deployment": "<id>"}`; default is the deployment before the current one. 404 for an unknown ID, 409 if there is no older deployment |
| DELETE | `/api/sites/{name}`          | deploy | 204                      |
| GET    | `/api/audit?site=&limit=`    | tailnet| JSON audit entries, newest first; `site` filters, `limit` defaults to 100 (at most 1000) |
| POST   | `/api/sites/{name}/publish`  | public | serve the site on Funnel too; `{"site","public":true,"url"}`. 409 if Funnel can't be enabled (for example, no `funnel` node attribute) |
| POST   | `/api/sites/{name}/unpublish`| public | back to tailnet-only; `{"site","public":false,"url"}` |
| GET    | `/api/left-behind-devices`   | deploy | JSON list of deleted sites' devices the server didn't remove (`id`, `site`, `hostname`, `deleted_at`, `reason`), for the sites the caller may deploy |
| DELETE | `/api/left-behind-devices/{id}` | deploy | forget a device once it's removed from the tailnet (the server doesn't touch the tailnet); 204, 404 if not listed |

State-changing requests (anything but `GET`, `HEAD` or `OPTIONS`) made by a
web page on another origin, including another site on the tailnet, get 403;
the CLI, the Action and `curl` send no `Origin` or `Sec-Fetch-Site` header
and aren't affected.

## Audit log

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

Refused deploys, rollbacks, deletes, publishes and unpublishes are not in
the audit log; they go to the server's log as
`denied action=deploy site=docs by=<identity>: <reason>`.
