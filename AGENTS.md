# Working on tspages

Notes for agents (and people) changing this repo. The README and `docs/` cover what the
project is and how it's used. The release and CI automation is borrowed from
[tailworks](https://github.com/rosskukulinski/tailworks), trimmed to fit one
Go binary.

## Build and test

1. `make lint test` before you push. CI (`.github/workflows/ci.yml`) runs
   exactly these two, plus a two-platform `docker build`; `ci-ok` is the one
   check that gates a merge.
   - `make lint`: gofmt, go vet, staticcheck, govulncheck, shellcheck
     (skipped locally if not installed; required in CI), check-secrets.
   - `make test`: `go test -race -count=1 ./...`.
2. `internal/server/action_test.go` drives `scripts/action.sh` (the GitHub
   Action) against a stand-in control plane, and `scripts/scripts_test.go`
   drives `scripts/install.sh` against a stand-in releases page and checks
   `scripts/brew-formula.sh`. Change their behaviour in the tests too, not
   only in the scripts.
3. Nothing in CI starts a real tsnet node. If you change node startup,
   shutdown, certs or `WhoIs` auth, or bump `tailscale.com`, say in the PR
   how you checked it on a real tailnet (`make run`, deploy a site).
4. `make hooks` once per clone installs a pre-commit hook that refuses
   staged credentials. Put your own tailnet name and private hostnames, one
   regex per line, in `.git/info/private-patterns`; `make lint` fails if a
   tracked file matches one. Docs use `tailnet-name.ts.net`.
5. Label the PR for the release notes (below).

Lint tools are pinned in `tools/go.mod`, a separate module, so they never
change what tspages builds against.

## Layout

- `internal/store`: on-disk deployments. Site trees are immutable once
  written; going live is only the `current` symlink swap.
- `internal/server`: tsnet nodes, the control API, auth and static serving.
- `internal/tsapi`: the Tailscale API call that deletes a removed site's
  device, made by the server (optional OAuth client) or by `tspages
  prune-devices` (the admin's own credential). Devices the server couldn't
  remove are listed in `left-behind-devices.json` (`internal/server/leftbehind.go`).
- `internal/audit`: `<data>/audit.jsonl`, one line per successful deploy,
  rollback or delete. Append-only, never pruned.
- `cmd/tspages`: the CLI. `action.yml` + `scripts/action.sh`: the Action.
- `docs/content`: the user documentation, one markdown file per topic. The
  README is a pitch plus an index of these pages. When you change behaviour,
  update the page that documents it in the same PR. Link between pages with
  relative `.md` links (they work on GitHub and on the site); `make docs`
  fails on a link to a missing page. tspages serves its own docs: `make
  docs-deploy` publishes them.
- `scripts/install.sh` (the `curl | sh` installer, attached to each
  release) and `scripts/brew-formula.sh` (the Homebrew formula,
  pushed to `rosskukulinski/homebrew-tap` on publish).

## Labels

### Release notes

Release notes are generated from merged PRs, grouped by label
(`.github/release.yml`):

| Label | Section |
|---|---|
| `breaking` | Breaking changes |
| `security` | Security |
| `enhancement` | Features |
| `bug` | Fixes |
| `documentation` | Documentation |
| `dependencies` | Dependencies (Dependabot adds it) |
| `skip-changelog` | left out |

Issue forms label new issues `bug` or `enhancement`. Scheduled checks
file their own (`scripts/tracking-issue.sh`): `security` for a govulncheck
finding, `flaky-test` for a failing scheduled test run. Each keeps one open
issue, comments on it while the problem lasts, and closes it once clean.

`make labels` creates or updates the non-default labels (`scripts/labels.sh`).

### Who acts next

Two labels say whether an issue is waiting on the maintainer or ready for an
agent. An open issue has at most one of them.

- **`needs-decision`**: blocked on the maintainer, for a design choice, a
  product call, or an answer to a question. Agents don't start work on these
  issues.
  - Add it when you file an issue that you can't resolve without such a
    choice. Say so in the issue body: list the options with their
    trade-offs, give your recommendation, and say what happens meanwhile.
  - Also add it to an existing issue when your work stops on such a
    question. Put the question in a comment.
- **`agent-ready`**: scoped and decided, so any agent can pick it up without
  asking anything. The body says what to change and how to know it's done.
  - The maintainer adds it, usually when replacing `needs-decision` with the
    answer.
  - An agent may file an issue with it directly when nothing is left to
    decide: a confirmed bug with a clear fix, or a flaky test.
  - When you start on one, comment with your branch name, so two agents
    don't take the same issue.

When you pick up an `agent-ready` issue and find a decision that isn't in it,
stop. Swap the label for `needs-decision` and comment with the question.

## Releasing

1. On an up-to-date `main`: `make release-check TAG=vX.Y.Z` (semver, newer
   than every tag, on `origin/main`, clean tree, no `replace` in go.mod).
2. Optional, when `release.yml`, `scripts/dist.sh` or the Dockerfile
   changed: `gh workflow run release.yml -f rehearsal=true` builds
   everything and publishes nothing.
3. `git tag -a vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`. `release.yml`
   reruns the check and CI's gates, builds the tarballs (`scripts/dist.sh`,
   which smoke-tests the linux/amd64 binary) and the image, attests both,
   pushes `ghcr.io/rosskukulinski/tspages:X.Y.Z` (only that tag),
   and attaches the tarballs and `install.sh` to a **draft** release.
4. Review the draft (notes, assets) and publish it. Publishing
   (`release-published.yml`) moves the action's major tag (`v0`) and the
   image's `:X.Y` and `:latest` to the release, using the digest already
   pushed, and writes the new formula to `rosskukulinski/homebrew-tap`.
   `brew install` and `install.sh` (which follows `releases/latest`) both
   pick it up then. Pre-releases (`vX.Y.Z-rc.1`) change none of them.

Anyone can verify an artifact:
`gh attestation verify tspages_X.Y.Z_linux_amd64.tar.gz -R rosskukulinski/tspages`
(or `oci://ghcr.io/rosskukulinski/tspages:X.Y.Z`).
