# Working on tailscale-pages

For people and coding agents alike. The release and CI automation here is
borrowed from [tailworks](https://github.com/rosskukulinski/tailworks),
trimmed to fit one Go binary.

## Before you open a PR

1. `make lint test`. CI (`.github/workflows/ci.yml`) runs exactly these
   two, plus a two-platform `docker build`; `ci-ok` is the one check that
   gates a merge.
   - `make lint`: gofmt, go vet, staticcheck, govulncheck, shellcheck
     (skipped locally if not installed; required in CI), check-secrets.
   - `make test`: `go test -race -count=1 ./...`. That includes
     `TestActionScript`, which runs `scripts/action.sh` against a stand-in
     control plane: change the action, keep that test passing.
2. Touched tsnet, auth (`WhoIs`, grants) or bumped `tailscale.com`? CI has
   no tailnet. Run it against a real one (`make run`, deploy a site) and
   say so in the PR's Tests section.
3. `make hooks` once per clone installs a pre-commit hook that refuses
   staged credentials. Put your own tailnet name and private hostnames, one
   regex per line, in `.git/info/private-patterns`; `make lint` fails if a
   tracked file matches one. Docs use `tailnet-name.ts.net`.
4. Label the PR for the release notes (below).

Lint tools are pinned in `tools/go.mod`, a separate module, so they never
change what tspages builds against.

## Labels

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

Two labels say who moves next. An open issue has at most one:

- **`needs-decision`**: blocked on the maintainer, for a design choice, a
  product call, or an answer. Agents don't start these. When you file one,
  list the options with their trade-offs and your recommendation. Add it to
  an existing issue when your work stops on such a question, and put the
  question in a comment.
- **`agent-ready`**: scoped and decided. The body says what to change and
  how to know it's done. The maintainer adds it, usually in place of
  `needs-decision`. An agent may file one directly for a confirmed bug with
  a clear fix. When you start one, comment with your branch name. If you
  find an undecided question in it, stop, and swap it for `needs-decision`.

`make labels` creates or updates the non-default labels (`scripts/labels.sh`).

## Releasing

1. On an up-to-date `main`: `make release-check TAG=vX.Y.Z` (semver, newer
   than every tag, on `origin/main`, clean tree, no `replace` in go.mod).
2. Optional, when `release.yml`, `scripts/dist.sh` or the Dockerfile
   changed: `gh workflow run release.yml -f rehearsal=true` builds
   everything and publishes nothing.
3. `git tag -a vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`. `release.yml`
   reruns the check and CI's gates, builds the tarballs (`scripts/dist.sh`,
   which smoke-tests the linux/amd64 binary) and the image, attests both,
   pushes `ghcr.io/rosskukulinski/tailscale-pages:X.Y.Z` and `:X.Y`, and
   attaches the tarballs to a **draft** release.
4. Review the draft (notes, assets) and publish it. Publishing moves the
   action's major tag (`v0`) to the release (`release-published.yml`).
   Pre-releases (`vX.Y.Z-rc.1`) don't move it.

Anyone can verify an artifact:
`gh attestation verify tspages_X.Y.Z_linux_amd64.tar.gz -R rosskukulinski/tailscale-pages`
(or `oci://ghcr.io/rosskukulinski/tailscale-pages:X.Y.Z`).
