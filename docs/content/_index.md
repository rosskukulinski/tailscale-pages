---
title: tspages
---

# tspages

GitHub Pages for your tailnet. Push a directory of static files and get a
private HTTPS site at `https://<site>.<tailnet>.ts.net`. Only devices on your
tailnet can reach it, unless you [make it public](funnel.md).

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
  ([viewer access](setup.md#restricting-who-can-view-a-site)).
- **Pages semantics.** `/foo/` serves `foo/index.html`, `/foo` serves `foo.html`,
  `404.html` is the custom not-found page, and `http://` redirects to `https://`.
  `_headers` and `_redirects` files set headers and redirects
  ([Headers and redirects](headers-and-redirects.md)).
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
