---
title: Deploy
weight: 30
---

# Deploy

```sh
export TSPAGES_SERVER=https://pages.<tailnet>.ts.net

tspages deploy ./examples/hello              # site name defaults to dir name
tspages deploy -site docs ./dist
tspages list
tspages delete docs                          # also removes the docs node from the tailnet
tspages deployments docs                     # retained deployments, newest first; * marks the live one
tspages rollback docs                        # make the deployment before the live one live again
tspages rollback docs 20250102-150405.000-abc123   # or a specific retained deployment
tspages publish docs                         # serve docs on the public internet too (Funnel)
tspages unpublish docs                       # back to tailnet-only
tspages prune-devices                        # deleted sites' devices still on the tailnet (-yes removes them)
```

The server keeps the last `-keep` deployments of each site (default 3).
Rollback only moves the live pointer: it neither prunes nor creates a
deployment, and the next deploy prunes by age as usual.

An upload is at most `-max-upload-mb` MiB compressed (default 512). Once
extracted, one deployment may hold at most `-max-files` entries, files plus
directories (default 100,000), and 1 GiB of file contents. A deploy past
either limit is rejected and nothing goes live.

When run inside GitHub Actions, the CLI automatically records the commit,
ref and run URL with the deployment.
