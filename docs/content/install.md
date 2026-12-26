---
title: Install and run
weight: 10
---

# Install and run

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
need it: the [GitHub Action](github-action.md) talks to the API directly. The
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
  this:** create the client ([Tailnet setup](setup.md), step 4) and set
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
