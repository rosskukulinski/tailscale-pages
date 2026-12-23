#!/bin/sh
# labels.sh: create or update this repo's labels (AGENTS.md, "Labels").
# Idempotent: `gh label create --force` updates an existing label's color
# and description. GitHub's defaults (bug, enhancement, documentation, …)
# are left as they are. Run: make labels
set -eu
label() { gh label create "$1" --color "$2" --description "$3" --force; }
label security       B60205 "Security hardening or a security finding"
label breaking       B60205 "Changes behavior users rely on; called out first in the release notes"
label flaky-test     FBCA04 "Test fails intermittently; not caused by the PR it failed on"
label skip-changelog EDEDED "Leave this PR out of the release notes"
label needs-decision D93F0B "Blocked on the maintainer: a design choice, product call or answer (see AGENTS.md)"
label agent-ready    0E8A16 "Scoped and decided: an agent can pick it up without asking (see AGENTS.md)"
