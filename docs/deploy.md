# Deploying Hermes

Hermes runs on every host as a **systemd user service** for the `rootiest` account. Nothing needs root except one command per host, once.

## One-time, per host (owner, needs sudo)

```sh
sudo loginctl enable-linger rootiest
```

Without lingering, the user's service manager stops when the last login ends and does not start at boot. The installer notices and prints this
command (`ACTION NEEDED`) when it is missing; `deploy.sh` repeats it at the end.

## Deploy

From a checkout of `hermes` with `rootiest-infra` next to it (any branch: what ships is `origin/main`, see below):

```sh
make deploy                       # every host in the manifest, canary first, until every host has it
make deploy HOSTS="prometheus"    # just those hosts (the first one named is the canary)
make deploy DRY=1                 # build, check the manifest, print the plan, change nothing
make deploy MANIFEST=/path/to/manifest.yaml   # ship this file as it is instead of rootiest-infra's origin/main
make deploy LOCAL=1               # build Hermes from this working tree instead of origin/main
make deploy SIGN_KEY=~/.ssh/id_ed25519_sk_<token>   # sign with this key (one touch); or set $HERMES_SIGN_KEY; or leave both out: it finds the key
```

Every host is reached as `rootiest` (`$HERMES_DEPLOY_USER`), whatever `~/.ssh/config` would pick: an agent session logs in to the servers as
`agents`, and a deploy there would install a second Hermes beside the real one (it happened once, 2026-11-25). `pin-owner-keys.sh` and
`restic/install.sh` do the same.

A host that pins owner keys installs only a manifest one of them signed ([security.md](security.md)). Without `SIGN_KEY` or `$HERMES_SIGN_KEY`, the
deploy finds the key before it touches any host: it reads the owner keys the canary pins, then signs with the inserted YubiKey's SSH key when the
pinned `yk-key` (or `$HERMES_YK_KEY`, a command that prints a key file) names one the canary pins, and otherwise tries each pinned
key with a key file in `~/.ssh` (`$HERMES_SIGN_KEY_DIR`) in name order. A FIDO2 key that is not plugged in fails at once without asking for a touch,
so only the plugged-in one asks. An inserted key that is not pinned, or no pinned key file at all, stops the deploy with nothing changed and names
the pinned keys. A canary that pins no keys gets the manifest unsigned, with a warning. `DRY=1` says which key it would use.

#### The pinned yk-key

`third_party/yk-key/yk-key` is a copy of [yk-key](https://git.rootiest.dev/rootiest/yk-key), a POSIX `sh` script that maps the inserted YubiKey
to its SSH key file (`yk-key current --ssh-key --silent`). It needs `jq` and `gpg`, and reads its database from `$YK_KEY_DB`, else
`${XDG_CONFIG_HOME:-~/.config}/yk-key/cards.json`; with no database, no card or a card it does not list, it answers nothing and the deploy goes on
to the key files. `third_party/yk-key/VERSION` records the release tag, its URL and the file's sha256, and `make test` fails when the copy no
longer matches it. The copy is never edited here: changes go to the yk-key repository, and a release is pinned with
`make vendor-yk-key YK_KEY_TAG=vX.Y.Z`, which fetches that tag, checks it parses and reports that version, and rewrites both files.

### What ships: origin/main

By default a deploy ships what is merged, whatever the checkouts hold. `deploy.sh` fetches both repositories, builds Hermes from `origin/main` in a
temporary worktree (the `deploy/` files it copies come from there too), and takes `manifest/manifest.yaml` from rootiest-infra's `origin/main`
(`$HERMES_INFRA`, default `../rootiest-infra`). It never switches or changes a checkout, so a branch or uncommitted work is not shipped by
accident. It prints the two commits it ships, and a note when a checkout differs from them:

```text
deploy: manifest from rootiest-infra origin/main (82f2920 Merge pull request '…' (#140) …)
deploy: hermes from origin/main (e13738a Merge pull request '…' (#239) …)
deploy: note: this checkout (feat/deploy-from-main) differs from origin/main; it is not shipped (-w ships it)
```

`MANIFEST=` (`-m`) and `LOCAL=1` (`-w`) ship exactly the file or working tree you point at, with a warning that it is not `main`: for testing,
and for the break-glass case below.

### How it installs

`deploy/deploy.sh` builds a static binary stamped with `git describe`, validates the manifest, signs it (once, before any host: a signing that
fails stops the deploy with nothing changed), and for each host in turn copies the binary, the manifest, the unit, `install-on-host.sh` and
`run-install.sh` into `~/.local/share/hermes/staging/<version>-<run>/` and starts the installer there. It needs the workstation and SSH and
**nothing else: not Gitea, not CI**. That is deliberate, so a deploy still works when the thing being deployed is what broke. Without Gitea the
fetch fails: `deploy.sh` warns and ships the last fetched `origin/main` (or use `-m`/`-w`).

**The install runs detached from SSH** (`run-install.sh`: its own session under `nohup setsid`, one install at a time per host under a lock), so a
dropped connection or a closed terminal cannot stop it between swapping `current` and its health check or roll-back. It records its output and exit
status in the stage, and `deploy.sh` follows it there.

**The deploy keeps going until every host has the release.** A host it cannot reach, whose install does not finish within five minutes, or whose
install fails, is tried again in the next round, the hosts left in their order, after a wait of 60 seconds that grows by half each round up to 15
minutes; an install still running is followed, not started again. Between rounds it says which hosts are left. It ends when every host is done, when
it is interrupted (Ctrl-C: it says which hosts were not deployed; running the same command again, with a new touch, finishes them), or when a host
**refuses** the release (rolled back after a failed check, or its manifest refused) before any host has taken it: that is a bad build or manifest,
the canary's verdict, and trying again would only restart Hermes everywhere every round. Once one host has taken the release, a refusal elsewhere is
tried again like any other failure. Running the same command again is always safe: it signs afresh (a host refuses only a signature older than the
one it has) and a host that already runs the release installs it again unchanged.

## A host left behind

Every deploy signs the manifest afresh, so the signing time orders deploys. Each host reports when the manifest it runs was signed
(`manifest_signed` in its snapshot's host facts, beside `hermes_version`) and, every five minutes, compares it with the hosts it can reach. When one
of them runs a manifest signed later, and still does half an hour on (a deploy goes host by host and retries the hosts it missed, up to 15 minutes
apart, so a few minutes is a deploy under way), the host that is behind says so on its own `/problems`, which the hub alerts on like any other
problem:

```
hermes behind the fleet since 2026-10-19 16:00 UTC: it runs 2ee7eba with the manifest signed 2026-10-19 15:57 UTC, atlas runs 4f1c2d0 with the manifest signed 2026-10-20 09:12 UTC; deploy it again (make deploy HOSTS=hestia)
```

Only the host that is behind reports it, so it is one alert, and it is raised even when only the workstation lost touch with that host. A host
down, or cut off from every peer, raises none (its other alerts do). A peer that did not answer is not believed. A deploy to some hosts only
(`HOSTS=...`) leaves the others behind too, and they say so after half an hour: deploy them as well.

## What the installer does on a host

`deploy/install-on-host.sh` (it can be run by hand from a staged directory too):

1. Verifies the binary's SHA-256, that it reports the expected version, that the manifest passes `hermes manifest check`, and (when the host pins owner keys)
   that the owner signed it and not before the manifest in use. Any failure here changes nothing.
2. Installs the release into `~/.local/share/hermes/releases/<version>/`, the manifest and its signature into `~/.config/hermes/manifest.yaml` and `.sig`
   (the previous ones are kept as `manifest.yaml.bak` and `manifest.yaml.sig.bak`), and the unit into `~/.config/systemd/user/hermes.service`.
3. Swaps the `current` symlink atomically (the previous release stays as `previous`), enables and restarts the service.
4. Waits up to 40 seconds for `http://<tailnet address>:8421/healthz` to report the new version, then (on a host whose manifest sets `heartbeat_port`) up to 40
   seconds for `/` and `/problems` on that port to answer: `/healthz` is a different listener from the pages the status page reads.
5. **If the restart or either check fails it rolls back**: `current` goes back to the previous release, the old manifest is restored, the service is
   restarted. A failed first install stops the service (nothing was running before).
6. Keeps the three newest releases (never removing `current` or `previous`).
7. Says what it ended on, for both the binary and the manifest: `install: f2b658a is running (was f2b658a)` and
   `install: manifest 03df634437a5 is in place (was aefa0042fbcb)` (`(unchanged)` when the manifest was the one already in use). The manifest's 12
   characters are the start of the SHA-256 of the installed `~/.config/hermes/manifest.yaml`, the same ones `deploy.sh` prints when it signs the
   manifest, so a host that did not take the deploy shows a different one.

```
~/.local/share/hermes/releases/<version>/hermes   current -> releases/<version>   previous -> releases/<older>
~/.config/hermes/manifest.yaml                    ~/.config/systemd/user/hermes.service
~/.local/bin/hermes -> ~/.local/share/hermes/current/hermes
```

The link in `~/.local/bin` (on the hosts' `PATH`, over ssh too) puts `hermes` on the command line. It goes through `current`, so it follows every upgrade and
roll-back without being rewritten. The install makes it when it is missing or points elsewhere; a real file at that path is left alone and the install says so.

## Operating it

```sh
systemctl --user status hermes        journalctl --user -u hermes -f
curl http://<tailnet address>:8421/healthz          # open to the tailnet; the other endpoints need a manifest host or device
hermes drift                                        # run on the host: the same checks the daemon serves
```

Manual rollback: `ln -sfn "$(readlink ~/.local/share/hermes/previous)" ~/.local/share/hermes/current` then `systemctl --user restart hermes`.

Shell completion (fish): `hermes completion fish > ~/.config/fish/completions/hermes.fish` writes completions for every command, subcommand and
flag. The flags are read from each command's own `-h` when it runs (every command answers `-h` with its usage and does nothing else; a test
holds them to it), so write the file again after updating Hermes.

## Tests

`tests/test-deploy.sh` runs the installer in a sandbox with stub `systemctl`, `curl` and `loginctl` and real binaries of several versions: first install,
upgrade, an unhealthy release rolled back, heartbeat pages that do not answer, a manifest change rolled back with it, a wrong checksum, an invalid manifest, a restart failure, pruning
and the lingering warning. It is part of `make test`.

## Later

A CI deploy (build and test on merge, canary host, then the rest, through a deploy key limited to the installer) is planned; it will call the same
scripts and never be required for a deploy to be possible. See [design.md](design.md), section 11.
