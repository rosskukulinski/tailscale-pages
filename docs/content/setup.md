---
title: Tailnet setup
weight: 20
---

# Tailnet setup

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
     // GitHub Actions runners (see the GitHub Action page)
     {"src": ["tag:ci"], "dst": ["tag:pages"], "ip": ["tcp:443"]},
     {
       "src": ["tag:ci"],
       "dst": ["tag:pages"],
       "app": {"github.com/rosskukulinski/tspages": [{"deploy": ["docs", "docs-pr-*"]}]},
     },
   ],
   ```

   Upgrading from v0.1.0: the capability was
   `github.com/rosskukulinski/tailscale-pages`. Rename it in your grants, or
   start the server with `--capability github.com/rosskukulinski/tailscale-pages`
   (or `TSPAGES_CAPABILITY`) to keep the old one.

3. Create an auth key that is **tagged `tag:pages`, reusable, pre-approved,
   and not ephemeral**. Each new site registers a new node with it.

4. Optional: an **OAuth client** (admin console → Settings → Trust
   credentials) with the **`devices:core` write scope**, which asks for a tag
   (pick `tag:pages`). With it, `tspages serve` removes a deleted site's
   device from the tailnet itself. That scope can remove *any* machine on the
   tailnet, whatever the tag, so you may prefer to leave it out and run
   `tspages prune-devices` with your own credential instead
   ([Deleted sites and their devices](install.md#deleted-sites-and-their-devices)).

Before the grant exists, you can bootstrap with
`TSPAGES_ALLOW_USERS=you@example.com`. Use `curl https://pages.<tailnet>.ts.net/api/whoami`
to see what the server thinks you are.

## Restricting who can view a site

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
- A [public site](funnel.md) is the exception: Funnel requests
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
