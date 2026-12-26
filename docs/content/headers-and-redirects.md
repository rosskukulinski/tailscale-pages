---
title: Headers and redirects
weight: 40
---

# Headers and redirects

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
