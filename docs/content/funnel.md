---
title: Public sites (Funnel)
weight: 50
---

# Public sites (Funnel)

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
  [view grants](setup.md#restricting-who-can-view-a-site) can't apply to them: with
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
