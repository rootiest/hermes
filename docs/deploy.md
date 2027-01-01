# Deploying Hermes

Hermes runs on every host as a **systemd user service** for the `rootiest` account. Nothing needs root except one command per host, once.

## One-time, per host (owner, needs sudo)

```sh
sudo loginctl enable-linger rootiest
```

Without lingering, the user's service manager stops when the last login ends and does not start at boot. The installer notices and prints this
command (`ACTION NEEDED`) when it is missing; `deploy.sh` repeats it at the end.

A Home Assistant OS host (`platform: haos`, Talos) runs Hermes as an add-on instead. It needs no lingering, but has its own one-time setup:
[haos.md](haos.md), "Setting up a host".

## Deploy

From a checkout of `hermes` with `rootiest-infra` next to it (any branch: what ships is `origin/main`, see below):

```sh
make deploy                       # every host in the manifest, in deploy_order, canary first; the owner approves it from a phone with a passkey
make deploy HOSTS="prometheus"    # just those hosts, in the order named (the first one named is the canary)
make deploy CANARY=heracles       # that host as the canary for this deploy (the rest keep their order): when the usual canary is down
make deploy DRY=1                 # build, check the manifest, print the plan, change nothing
make deploy MANIFEST=/path/to/manifest.yaml   # ship this file as it is instead of rootiest-infra's origin/main
make deploy LOCAL=1               # build Hermes from this working tree instead of origin/main
make deploy MANIFEST_ONLY=1       # only the manifest, to the Hermes each host already runs: no build, no new release (below)
make deploy NOTIFY="email app"    # ask, and say how it ended, on these channels of the manifest instead of its usual ones (all: every one)
make deploy TOKEN=1               # with the hardware token at the workstation, over SSH, until every host has it
make deploy SIGN_KEY=~/.ssh/id_ed25519_sk_<token>   # the same, signed with this key (one touch); without it, $HERMES_SIGN_KEY or a key it finds
```

**Two ways to approve.** `make deploy` asks for a passkey, on a phone or anywhere else with a browser: nobody has to be at the workstation, and no SSH is
used. [passkey-deploys.md](passkey-deploys.md) describes it. `TOKEN=1` signs with the hardware token at the workstation and installs over SSH, which is
what the rest of this page describes. `SIGN_KEY=` and `AS_OWNER=1` belong to that way and choose it by themselves. It is needed:

- before and after pinning other owner keys ([passkey-deploys.md](passkey-deploys.md#runbooks))
- for a first install, and for a Home Assistant OS host without a courier ([haos.md](haos.md#passed-on-by-a-courier))
- when the approval page, the login in front of it or the passkey is not available

`APPROVE=1` still works and says the default out loud. `deploy/deploy.sh`, run by itself, uses the hardware token unless it is given `-a`. A passkey
deploy tries each host once; the rounds described below are the hardware token's.

**Order.** A full deploy takes the hosts in the manifest's `deploy_order`, and the first one is the canary. Hosts the list leaves out come after the
listed ones, by name, and the deploy still installs them, with a warning in the plan and above each one's install, so that the list can be kept
complete; `hermes manifest check` notes them too. A manifest without `deploy_order` deploys every host by name, without warnings.

Every host is reached as `rootiest` (`$HERMES_DEPLOY_USER`), whatever `~/.ssh/config` would pick: an agent session logs in to the servers as
`agents`, and a deploy there would install a second Hermes beside the real one (it happened once, 2026-11-25). `pin-owner-keys.sh` and
`restic/install.sh` do the same.

From an agent session (`ROOTIEST_AGENT` set), `~/.ssh/config` offers only the agent's keys, and the hosts do not take them for `rootiest`.
So a `TOKEN=1` deploy started there runs its ssh and scp without that flag, and they log in with the owner's keys: the hardware token and
the post-quantum key. Each host gets one connection of the deploy's own, in a private directory under `$XDG_RUNTIME_DIR`, closed when the deploy
ends. The token asks for one touch to sign and one per host, each announced in the output (`touch the key if it asks`), and no connection is
left open for anything else to use. One that sits unused for ten minutes closes by itself, so a deploy that is killed leaves none behind for
long; a host tried again after a longer wait asks for another touch. Someone has to be at the token: a login nobody touches fails, and the
canary's stops the deploy.

`AS_OWNER=1` (`deploy.sh -o`) asks for the same anywhere else. With `$HERMES_DEPLOY_USER` set, an agent session keeps its own keys unless
`AS_OWNER=1` is given. `pin-owner-keys.sh` (`make pin`) and `restic/install.sh <host>` work the same way. All three share
`deploy/owner-ssh.sh`.

A host that pins owner keys installs only a manifest one of them signed ([security.md](security.md)). Without `SIGN_KEY` or `$HERMES_SIGN_KEY`, the
deploy finds the key before it touches any host: it reads the owner keys the canary pins, then signs with the inserted YubiKey's SSH key when the
pinned `yk-key` (or `$HERMES_YK_KEY`, a command that prints a key file) names one the canary pins, and otherwise tries each pinned
key with a key file in `~/.ssh` (`$HERMES_SIGN_KEY_DIR`) in name order. A FIDO2 key that is not plugged in fails at once without asking for a touch,
so only the plugged-in one asks. An inserted key that is not pinned, or no pinned key file at all, stops the deploy with nothing changed and names
the pinned keys. A canary that pins no keys gets the manifest unsigned, with a warning. `DRY=1` says which key it would use.

When the workstation has a release key (`$HERMES_RELEASE_KEY`, default `~/.config/hermes/release.key`), it signs beside the owner's key, with the
same touches, and both signatures cover the whole release: the binaries as well as the manifest ([passkey-deploys.md](passkey-deploys.md)). A host that
pins the release key takes nothing without it, so a deploy from a workstation that lacks it stops before it signs. A manifest-only deploy to a host
whose Hermes is too old to read a release's signature signs the manifest alone, and stops before it signs when the canary pins a release key.

#### The pinned yk-key

`third_party/yk-key/yk-key` is a copy of [yk-key](https://git.rootiest.dev/rootiest/yk-key), a POSIX `sh` script that maps the inserted YubiKey
to its SSH key file (`yk-key current --ssh-key --silent`). It needs `jq` and `gpg`, and reads its database from `$YK_KEY_DB`, else
`${XDG_CONFIG_HOME:-~/.config}/yk-key/cards.json`; with no database, no card or a card it does not list, it answers nothing and the deploy goes on
to the key files. `third_party/yk-key/VERSION` records the release tag, its URL and the file's sha256, and `make test` fails when the copy no
longer matches it. The copy is never edited here: changes go to the yk-key repository, and a release is pinned with
`make vendor-yk-key YK_KEY_TAG=vX.Y.Z`, which fetches that tag, checks it parses and reports that version, and rewrites both files.

### What ships: origin/main

By default a deploy ships what is merged, whatever the checkouts hold. `deploy.sh` fetches both repositories, builds Hermes from `origin/main` in a
temporary worktree (the `deploy/` files it copies come from there too, and when its `deploy.sh` is not the checkout's, that one takes over), and takes `manifest/manifest.yaml` from rootiest-infra's `origin/main`
(`$HERMES_INFRA`, default `../rootiest-infra`). It never switches or changes a checkout, so a branch or uncommitted work is not shipped by
accident. It prints the two commits it ships, and a note when a checkout differs from them:

```text
deploy: manifest from rootiest-infra origin/main (82f2920 Merge pull request '…' (#140) …)
deploy: hermes from origin/main (e13738a Merge pull request '…' (#239) …)
deploy: note: this checkout (feat/deploy-from-main) differs from origin/main; it is not shipped (-w ships it)
```

`MANIFEST=` (`-m`) and `LOCAL=1` (`-w`) ship exactly the file or working tree you point at, with a warning that it is not `main`: for testing,
and for the break-glass case below. `MANIFEST=` leaves out the commit check ([security.md](security.md#who-made-the-commits)) of rootiest-infra, `LOCAL=1`
that of hermes.

### How it installs

`deploy/deploy.sh` builds a static binary stamped with `git describe`, validates the manifest, signs it (once, before any host: a signing that
fails stops the deploy with nothing changed), and for each host in turn copies the binary, the manifest, the unit, `install-on-host.sh` and
`run-install.sh` into `~/.local/share/hermes/staging/<version>-<run>/` and starts the installer there. It needs the workstation and SSH and
**nothing else: not Gitea, not CI**. That is deliberate, so a deploy still works when the thing being deployed is what broke. Without Gitea the
fetch fails: `deploy.sh` warns and ships the last fetched `origin/main` (or use `-m`/`-w`).

**The install runs detached from SSH** (`run-install.sh`: its own session under `nohup setsid`, one install at a time per host under a lock), so a
dropped connection or a closed terminal cannot stop it between swapping `current` and its health check or roll-back. It records its output and exit
status in the stage, and `deploy.sh` follows it there.

**The canary goes alone, first.** No other host is touched until the canary has taken the release. A canary that cannot be reached, whose
install cannot be started, or that **refuses** the release (rolled back after a failed check, or its manifest refused) stops the deploy: a refusal
is a bad build or manifest, and an unreachable canary has not tested anything. A slow install is followed for up to three rounds of polling (about
fifteen minutes) and never started twice; one still running after that stops the deploy too, and running the same command again follows it. The
message names another canary for this deploy, `make deploy TOKEN=1 CANARY=<host>`: the manifest's witness (Heracles), unless it is the canary or not
among the hosts being deployed. Iolaus being down does not then block a deploy, and a release only reaches Heracles first when you say so.

**After the canary, the deploy keeps going until every host has the release.** A host it cannot reach, whose install does not finish within
five minutes, or whose install fails, is tried again in the next round, the hosts left in their order, after a wait of 60 seconds that grows by
half each round up to 15 minutes; an install still running is followed, not started again. Between rounds it says which hosts are left. It ends
when every host is done or when it is interrupted (Ctrl-C: it says which hosts were not deployed; running the same command again, with a new
touch, finishes them). Running the same command again is always safe: it signs afresh (a host refuses only a signature older than the one it
has) and a host that already runs the release installs it again unchanged.

**Then this workstation gets the release too.** Once every host has it, `deploy.sh` installs the same binary as `~/.local/bin/hermes` here
(`$HERMES_LOCAL_BIN`; empty turns it off) and says what it replaced: `deploy: this workstation's hermes (…): 7d3abc6 -> f2b658a`. The local
`hermes` reads the manifest (`hermes manifest check`, `hermes docs`, the Pocket ID icon deploys), so one older than the fleet refuses a
manifest the hosts take. A manifest-only deploy leaves it alone, and so does a link at that path (a host's, to its `current`). A failure there
only warns: the hosts already have the release.

**And the manifest.** Every deploy, a manifest-only one too, puts the manifest it shipped in `~/.config/hermes/manifest.yaml` here (`$HERMES_LOCAL_MANIFEST`;
empty turns it off), where the local `hermes` looks for one: `hermes status` and `hermes devices windows --fleet` find the hosts in it. Changes made to
that file by hand are lost. A link there is left alone, and so is a manifest with a `.sig` beside it (a host's own).

## A manifest-only deploy

Most manifest changes are a line of config (an icon target, a job, a note) for a Hermes every host already runs. `make deploy MANIFEST_ONLY=1`
(`deploy.sh -M`; `HOSTS=`, `CANARY=`, `MANIFEST=`, `SIGN_KEY=`, `DRY=1` and `LOCAL=1` work as for a full deploy) ships just that:

1. It builds nothing to ship. A local `hermes` reads and signs the manifest: `$HERMES_BIN`, else `bin/hermes` in this checkout (built when missing,
   never copied to a host). It must accept the manifest itself; if it is older than the manifest, `make build` or point `$HERMES_BIN` at a newer one.
2. **Before it signs**, it asks every host it can reach whether the Hermes it runs accepts the manifest (`run-install.sh check`: `hermes manifest
   check` with that host's `current` release). A host that refuses it, typically because the manifest uses a field its release does not know, or a
   host with no Hermes installed, stops the deploy with nothing signed or changed and names the host: deploy Hermes with that manifest instead
   (`make deploy`). A host it cannot reach is checked again by its own installer when it is reached. `DRY=1` asks every host too, and leaves nothing
   behind.
3. It signs once (one touch; with a passkey, the owner approves it) and goes host by host, canary first, with the same rounds, retries and refusal rules as a full deploy. Each host gets
   only the manifest, its signature, `install-on-host.sh` and `run-install.sh`; its installer runs with `MANIFEST_ONLY=1`: it checks the manifest with the
   running release and the owner's signature exactly as a full install does, installs the pair (the old one kept as `.bak`), restarts Hermes and waits
   for `/healthz` to report the same version **and the new manifest**, then for the heartbeat pages. If any of that fails, the `.bak` pair goes back
   and Hermes restarts on it (`install: back on manifest <sum>`). The release, `current`, the unit and `hermes-job` are not touched.
4. A host whose daemon already runs that manifest (it was installed and `/healthz` reports it) is not restarted: `nothing to do, not restarted`.
5. The deploy ends with the manifest each host reports in use (a full deploy does too):

   ```text
   deploy: manifest 03df634437a5 shipped; in use: atlas=03df634437a5 heracles=03df634437a5 hestia=03df634437a5 ...
   ```

   A host whose Hermes is older than the `manifest` field of `/healthz` shows `?` and is listed as not confirmed. A host the deploy did not reach is
   caught by [A host left behind](#a-host-left-behind): a manifest-only deploy signs afresh too, so the hosts that took it run a manifest signed later.

### Restart, not reload

A manifest-only deploy **restarts** each daemon; `SIGHUP` (`systemctl --user reload hermes`) still reloads only the notify secrets and the host key
([security.md](security.md)). Taking a new manifest up in place was considered and turned down, for these reasons:

- **Nearly everything holds the manifest.** The daemon reads it once and hands it to the catalog watcher, the API (and its allowlist or Tailscale
  rules), the fleet view, the task scheduler and maintenance windows, the notifier, placement, the shadow and receive paths, drills, the live and
  edge checks, both fences, the standby, compose and catalog watchers, icons, the replica owner and fallbacks, and the behind check. A reload that
  swaps it safely has to stop and start each of them with the new one: a restart done inside the process, without the clean slate and supervision
  systemd gives a real one.
- **What must not change underneath is already a restart's problem.** A failover, promote or failback in progress, a running task, a maintenance
  window and the replication schedule must not see the manifest change mid-way. Every full deploy restarts every daemon, so these paths already
  have to come through a restart, and are exercised by one on every deploy. A reload would be a second, rarely used path that each of them would
  have to be made and kept safe against.
- **Rollback stays one mechanism.** The installer's check is the restarted daemon reporting the new manifest on `/healthz`, and its rollback is the
  `.bak` pair and another restart: the same as a full deploy. A reload would need the daemon to judge, refuse and keep its old manifest itself, and a
  way to report that it had.
- **The restart is not what cost the time.** A full deploy for one changed line built Hermes, staged and swapped a binary on every host and waited for
  all of them; the restart itself is seconds per host. A manifest-only deploy drops the build and the release, keeps the single touch, and skips the
  restart on a host that already runs the manifest.
- **A restart waits for a scheduled update in progress.** A daemon stopped while its update task is applying finishes the service it is on before it
  exits (up to 15 minutes; the unit's `TimeoutStopSec` is 20 minutes), so `systemctl --user restart hermes`, and the deploy with it, can take that long
  on that host. The services after it are taken by the next run (hermes #366; [tasks.md](tasks.md), "Stopping"). It waits the same way for an update
  it carries on after its start, and for its part of a live pair's update that another host asked for.
- **It waits for a promotion or a failback in progress too**, up to 10 minutes, during which its API still serves (the home of a failback fetches its
  data from it). Both waits run from the moment of the stop. An update, a promotion or a failback that takes longer is left as a crash leaves it: nothing
  is undone, its record stays `running`, and the next start carries it on from the step it was on, or finishes its undo when that had begun
  ([rollout/failover.md](rollout/failover.md), "One rule for a plan that is cut short"). The unit's `KillMode=mixed` sends the stop to Hermes alone,
  so the `docker` commands it waits for run to their end.

Worth revisiting if a restart ever becomes disruptive in itself (a long start, or state that a restart loses); `/healthz`'s `manifest` field is what a
reload would report through as well.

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

`deploy/install-on-host.sh` (it can be run by hand from a staged directory too). On a Home Assistant OS host, `deploy/haos/install-haos.sh` does
the same through the Supervisor: [haos.md](haos.md), "Deploying".

1. Verifies the binary's SHA-256, that it reports the expected version, that the manifest passes `hermes manifest check`, and (when the host pins owner keys)
   that the owner signed it and not before the manifest in use. The release in use checks this, not the new one, and a signed release must name the very
   binary that was staged (a first install, or one over a Hermes that cannot read a release, leaves it to the new one). Any failure here changes nothing.
2. Installs the release into `~/.local/share/hermes/releases/<version>/`, the manifest and its signature into `~/.config/hermes/manifest.yaml` and `.sig`
   (the previous ones are kept as `manifest.yaml.bak` and `manifest.yaml.sig.bak`), and the unit into `~/.config/systemd/user/hermes.service`.
3. Swaps the `current` symlink atomically (the previous release stays as `previous`), enables and restarts the service.
4. Waits up to 40 seconds for `http://<tailnet address>:8421/healthz` to report the new version (and, when it reports one, the manifest just
   installed: `manifest`, the first 12 characters of its SHA-256; a Hermes from before that field passes on its version), then (on a host whose manifest sets `heartbeat_port`) up to 40
   seconds for `/` and `/problems` on that port to answer: `/healthz` is a different listener from the pages the status page reads.
5. **If the restart or any check fails it rolls back**: `current` goes back to the previous release, the old manifest is restored, the service is
   restarted. A failed first install stops the service (nothing was running before).
6. Keeps the three newest releases (never removing `current` or `previous`).
7. Says what it ended on, for both the binary and the manifest: `install: f2b658a is running (was f2b658a)` and
   `install: manifest 03df634437a5 is in place (was aefa0042fbcb)` (`(unchanged)` when the manifest was the one already in use). The manifest's 12
   characters are the start of the SHA-256 of the installed `~/.config/hermes/manifest.yaml`, the same ones `deploy.sh` prints when it signs the
   manifest, so a host that did not take the deploy shows a different one. Then what the restarted daemon reports:
   `install: hermes f2b658a reports manifest 03df634437a5 in use`.

With `MANIFEST_ONLY=1` it installs only the manifest pair, checked by the release in `current`, and leaves the release, the unit and `hermes-job` as they
are ([A manifest-only deploy](#a-manifest-only-deploy)).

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
flag, and for this host's task names after `hermes tasks run`, `plan` and `history`. The flags are read from each command's own `-h` when it runs (every command answers `-h` with its usage and does nothing else; a test
holds them to it), so write the file again after updating Hermes.

## Tests

`tests/test-deploy.sh` runs the installer in a sandbox with stub `systemctl`, `curl` and `loginctl` and real binaries of several versions: first install,
upgrade, an unhealthy release rolled back, heartbeat pages that do not answer, a manifest change rolled back with it, a wrong checksum, an invalid manifest, a restart failure, pruning
and the lingering warning; the manifest-only install (installed, unchanged and not restarted, a daemon that does not take it up rolled back, a manifest
the running release refuses, an older Hermes, no Hermes); and `deploy.sh` against three sandbox hosts, `-M` included (a dry run, every host taking it
and confirming it, a host whose Hermes refuses it or that has none stopping the deploy before it signs). It is part of `make test`.

`internal/release`'s tests run whole deploys approved with a passkey against three sandbox hosts, with the real installer and a passkey in software.

## Later

A CI deploy (build and test on merge, canary host, then the rest, through a deploy key limited to the installer) is planned; it will call the same
scripts and never be required for a deploy to be possible. Every deploy needs the owner, at the hardware token or with a passkey ([passkey-deploys.md](passkey-deploys.md)), so an unattended deploy is an open question of its own ([design.md](design.md), section 14).
