# Shipping this project

Instructions for `/ship-it` and its steps. Each `##` section is read by the step of the same
name; anything left out uses that step's defaults.

## ship-it
- Follow the PR lifecycle in `CONTRIBUTING.md`. `ship-it` does not label: add the `Kind/*` and
  `Area/*` labels as soon as `push-it` opens the PR, and `Reviewed/Fixed` to each closed issue
  after `merge-it` merges.

## doc-it
- `docs/` is the documentation root. `docs/README.md` lists every document under Contents; add
  a line there for a new one.
- Milestone work is recorded in its milestone document (`rollout/heartbeat.md` to `rollout/generated-docs.md`, `rollout/bash-failover-retirement.md`,
  `rollout/gitea-move.md`, `rollout/second-backup.md`) Those are records now. A change is documented in the topic document it belongs to, and in `design.md` when it changes Hermes's shape (its mechanisms, invariants or decisions).
- Servers have one name each, Greek (Atlas, Daedalus, Heracles, Hestia, Iolaus, Prometheus, Talos): in prose, config,
  commands and tests alike. The old provider-style names are retired.
- `hermes docs` writes the generated infra reference in `rootiest-ai-private`. When a change
  alters what it writes, regenerate there in a PR of that repo; don't edit those files by hand.

## push-it
- Branch `<type>/<topic>`, with the commit type: `feat/`, `fix/`, `docs/`, `chore/`.
- Commit scopes in use: the subsystem (`compose`, `failover`, `restic`, `replicate`, `dns`,
  `placement`, `manifest`, `deploy`, `heartbeat`, `images`, `backup`, `flip`) or the milestone
  (`m4f`, `m4g`, `m5`, `m6`).
- Before pushing, run `./tests/run-tests.sh` (`make test`). The pre-push hook
  (`.githooks/pre-push`) refuses a push to `main` and, when commit signing is on, unsigned
  commits.
- PR body: the template's `## Summary` (ending with `Closes #N` when it resolves an issue) and
  its `## Verification` checkbox list, checked only for what was actually verified.
- Labels at creation: exactly one `Kind/*` and at least one `Area/*` for each area touched:
  `Area/Catalog`, `Area/CI`, `Area/Deploy`, `Area/Docs`, `Area/Failover`, `Area/Maintenance`,
  `Area/Replication`, `Area/Tests`.

## verify-it
- `CI` runs `./tests/run-tests.sh` on Gitea for every PR and every push to `main`, in the
  `hermes-ci` image. The tests take about four minutes: that is measured in a local run on the
  workstation (3 min 41 s, with other work going on), not in CI, which can take longer.
- `CI image` runs only when `go.mod`, `go.sum`, `ci/`, `tests/run-tests.sh` or its own workflow
  changes. It builds on the `docker` runner.
- Both are skipped on the GitHub mirror.
- `CI` runs one at a time per branch or PR: a newer push cancels the run it supersedes. A
  cancelled run of a superseded commit is not a failure. Judge the newest commit.

## merge-it
- Merge method: merge commit.
- `main` is protected on Gitea: no direct push, no force push, and a PR merges once
  `CI / test (pull_request)` is green. Squash and rebase are switched off, because the commits
  they make are not signed by their author and a deploy refuses them.
- Merge what was reviewed: `gt pr merge <n> --merge --match-head-commit <sha>`. Not `--auto`: it
  also merges what was pushed after the review.
- When no runner can run the check, run `make test` and ask the maintainer. Only with their word
  for that PR: add `--admin`. On the website, also from a phone: tick "Merge without waiting for
  requirements to be met (bypass rules)", then merge and confirm.
- Always ask before merging. An approval covers the head commit CI checked; a new push needs a
  new approval.
- **Batch independent PRs.** When none of the PRs is stacked on another, and each is mergeable
  with CI green on its current head, merge them back to back without watching CI on each merge
  commit: `main` does not require a PR to be up to date, and each PR has already passed on its
  own head. Watch CI once, on the last merge commit. `CI` cancels the runs of the earlier merge
  commits (`concurrency` in `ci.yml`), so those show as cancelled, not failed.
- **If that last run fails**, find the merge that broke it: check out each earlier merge commit,
  oldest first, and run `make test` (faster than waiting on CI for each). The first that fails
  is the culprit. Fix it forward on a new branch, and deploy nothing until `main` is green.
- Stacked PRs still merge bottom-up, each retargeted onto `main` once its parent merges. With
  merge commits nothing needs rebasing, and the wait between them can be skipped in the same way.
- After the merge, label each issue the PR closed `Reviewed/Fixed`.

## sync-it
- No automated commits follow a merge.

## deploy-it
Deploying installs the merged Hermes on every host with `make deploy` (`docs/deploy.md` is the
reference). Always ask before deploying: it restarts Hermes on every host, and it needs the
owner to approve it with a passkey, on a phone or in any browser.

**Nothing to deploy** when the merge changed only `docs/`, `tests/`, `ci/`, `.github/` or
Markdown files. Files under `deploy/` that are not part of the Hermes install (`restic/`,
`mqtt/`, `homeassistant/`, `notify-secrets.sh`, `pin-*.sh`) have their own install steps in
their docs. When one changed, say so and ask before doing anything with it.

1. **What ships.** The deploy builds Hermes from `origin/main` and takes the manifest from
   `rootiest-infra`'s `origin/main` (checked out at `../rootiest-infra`). It fetches both itself
   and never touches either checkout, so the branch you are on does not matter. Don't use
   `LOCAL=1` or `MANIFEST=` unless the user asks for them.
2. **Plan:** `make deploy DRY=1`. Show the two commits it would ship and the host order.
3. **Deploy:** `make deploy` sends the release to the hosts and asks the owner. The request reaches
   their phone within seconds and lasts 10 minutes, so ask first, and give them the digest it
   prints to compare. The canary goes first; each host is tried once, and one that was left out or
   failed needs a new deploy. A Home Assistant OS host follows later from a
   courier ([haos.md](haos.md#passed-on-by-a-courier)), which sends the only
   notification that the deploy is done: say so.
   **With the hardware token**, when the user asks for it or the passkey way is not available:
   `make deploy TOKEN=1`. It finds the signing key itself (the inserted YubiKey, else the
   first pinned key file that signs; [deploy.md](deploy.md)). Add `SIGN_KEY=<key>` only for a key
   the user names, and expect `HERMES_SIGN_KEY`, when set, to win. Tell the user to touch the
   key when it asks: it signs once, before any host changes. Run it in the background and follow
   its output. It goes canary first and retries unreachable or failed hosts with growing waits
   (up to 15 minutes) until every host has the release. To stop early, interrupt it; running the
   same command again is safe and finishes the rest. When the user runs it themselves (the key
   may want a PIN), give it as one line chained with `&&`, which fish, zsh and bash all accept:
   `cd ~/projects/hermes && make deploy TOKEN=1`.
4. **Verify:** each host prints `install: <version> is running` and
   `install: manifest <hash> is in place`, all with the same version and hash. Report hosts by
   nickname. (A passkey deploy prints the same lines, from each host's install log.)
   After a full deploy (not `MANIFEST_ONLY`) it also prints
   `deploy: this workstation's hermes (~/.local/bin/hermes): <old> -> <version>`; check that
   `hermes version` here now reports the version the hosts run.

A host that refuses the release before any host has taken it means a bad build or manifest:
report it and stop. Don't retry.

**Rollback:** each host rolls itself back when its health check fails. For a manual rollback,
ask first, then on the host:
`ln -sfn (readlink ~/.local/share/hermes/previous) ~/.local/share/hermes/current` and
`systemctl --user restart hermes`. That runs in the host's fish shell.
