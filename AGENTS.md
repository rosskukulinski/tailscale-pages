# Working on Tailscale Pages

Notes for agents (and people) changing this repo. The README covers what the
project is and how it's used.

## Build and test

- `make test` runs `go vet` and `go test ./...`. CI also checks `gofmt`, runs
  the tests with `-race`, and runs `shellcheck scripts/*.sh`. Run those
  locally before you push rather than pushing to find out.
- `internal/server/action_test.go` drives `scripts/action.sh` (the GitHub
  Action) against a stand-in control plane. Change the action's behaviour
  there, not only in the script.
- Nothing in CI starts a real tsnet node. If you change node startup,
  shutdown, certs or `WhoIs` auth, say in the PR how you checked it on a
  real tailnet.

## Layout

- `internal/store`: on-disk deployments. Site trees are immutable once
  written; going live is only the `current` symlink swap.
- `internal/server`: tsnet nodes, the control API, auth and static serving.
- `cmd/tspages`: the CLI. `action.yml` + `scripts/action.sh`: the Action.

## Issue labels: who acts next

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
