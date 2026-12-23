# Security policy

## Reporting a vulnerability

Please report security problems privately, through GitHub's
[private vulnerability reporting](https://github.com/rosskukulinski/tailscale-pages/security/advisories/new).
Don't open a public issue, pull request or discussion for them.

Include what you found, how to reproduce it, and which version or commit
you tested.

## Supported versions

Fixes go into the latest release. The GitHub Action follows the `v0` tag,
which moves to each published release.

## Scope

tspages serves sites and its control API only on your tailnet. It relies
on Tailscale for identity (`WhoIs`) and on the tailnet policy for who may
deploy. Problems in Tailscale itself belong with
[Tailscale](https://tailscale.com/security).
