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
tspages serve -data ./data
```

From a checkout, `make run` does the same with `TS_AUTHKEY` set. To have
the server remove a deleted site's device itself, also set the optional
OAuth client ([Deleted sites and their devices](#deleted-sites-and-their-devices)). Settings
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
cp .env.example .env    # fill in TS_AUTHKEY
docker run -d --name tspages --restart unless-stopped \
  --env-file .env -v "$PWD/data:/data" \
  ghcr.io/rosskukulinski/tspages:0.1
```

No ports to publish: every node listens on the tailnet, not on the host.
`:0.1` follows 0.1.x patch releases. Pin `:0.1.0` to stay on one release.

### Deleted sites and their devices

Logging a node out of the tailnet only expires its key: the device stays in
the admin console and keeps its name, so a site deployed again under that
name would come up as `<name>-1`. tspages removes a deleted site's device
(after `tspages delete`, or the Action's preview cleanup) in one of two ways.

**From the server, with an OAuth client (optional).** Set
`TSPAGES_OAUTH_CLIENT_ID` and `TSPAGES_OAUTH_CLIENT_SECRET` to a client with
the `devices:core` write scope ([Tailnet setup](setup.md), step 4), and the
server deletes the device through the Tailscale API as part of the delete.

- **Weigh the secret.** `devices:core` can "read the list of all devices in
  the tailnet, authorize or remove machines, and manipulate tags on devices".
  The client's tags don't narrow that: they only limit the tags of the auth
  keys it creates. A `tag:pages` client can remove any machine on the
  tailnet, so the server then holds a credential for the whole tailnet.
  tspages itself only deletes the device ID its own node reported, and never
  looks devices up by name or tag.
- Setting only one of the two variables, or a client the API rejects, stops
  the server. If the API can't be reached at startup, the server logs that
  and starts anyway.

**From your machine, with `tspages prune-devices`.** Without an OAuth client
(or when the API call fails) the server keeps a list of the devices it left
behind, in `left-behind-devices.json` in its node state, and logs each one.
An admin removes them later with their own credential, so nothing on the
server can remove machines:

```sh
tspages prune-devices                  # list them
export TAILSCALE_API_KEY=tskey-api-... # or TAILSCALE_OAUTH_CLIENT_ID and _SECRET (devices:core)
tspages prune-devices -yes             # remove them from the tailnet
```

- It removes only the devices on the server's list, and only those of
  sites you may deploy. It then tells the server to forget each one.
- A device the API doesn't know stays on the list: it was removed by hand,
  or your credential is for another tailnet. Once you've checked, add
  `-forget-missing` to drop those.
- The variables are the ones the Tailscale Terraform provider reads. An API
  access token acts as you; create one in the admin console under
  Settings → Keys.

**Devices that expired before you upgraded** aren't on the list. Look for
expired `tag:pages` machines that no longer match a site in `tspages list`,
and remove them in the admin console: Machines → the device → Remove.
