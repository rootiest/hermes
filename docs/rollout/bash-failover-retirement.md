# Retiring the bash failover (M4e)

Hermes decides group B (since 2026-10-22 03:30 UTC) and group A (03:59 UTC); the bash watchers' cron lines are commented out. This is what is
left to retire, in the order it can be done, and how to undo it. Tracking issue: hermes #143. Nothing here is done by merging this page.

**Survey (2026-10-22, read-only, both hosts).** Atlas decides group B's failback side and is group A's home; Heracles is group A's first backup.

| Host | Retired by Phase 1 | Stays until Phase 2 |
|---|---|---|
| Atlas | `failover/{watch-rev,pull-rev,promote-rev,failback-rev,failback-recv-fwd}.sh`, `core.sh`, `Dockerfile.rsync`, `rev.env`, `mqtt.opts`, `rev.log`, locks, `snap/`; `~/docker/.standby/` (161 MB: `snapshot.sh` and its snapshots); their `.bak-*` copies | `boot-guard.sh`, `lib-rev.sh`, the `@reboot ... boot-guard.sh a` line, `failover/PROMOTED-REV`'s directory, `LAST_SNAPSHOT` |
| Heracles | `failover/{watch-fwd,failback-fwd}.sh`, `core.sh`, `rev.env`, `mqtt.opts`, `rev.log`; `standby/{pull,watch,promote,alert}.sh`, `cf.env`, `pull.log`, `snap/` (93 MB); `~/docker/.standby-rev/`; `.bak-*` | `boot-guard.sh`, `lib-rev.sh`, the `@reboot ... boot-guard.sh b` line, `standby/PROMOTED`'s directory, `LAST_SNAPSHOT` |

**Not safe to retire yet: the `standby-sync*` SSH keys** (`rrsync -ro ~/docker`, one on each host). They look like the old pull's, but the boot guards
still read the peer's promoted marker through them (`boot-guard.sh`: "over the existing sync key"). They go with the boot guards in Phase 2. The
`caddy-sync@racknerd-2` key is Heracles's `caddy-sync` job: it stays.

## Gate

All of: the 24-hour watch is over (group B 2026-10-23 03:30 UTC, group A 03:59 UTC) with no alert and the live decider's checks agreeing with
`watch-*.sh --check`; `hermes failover status` shows both groups `at home`, decided by `hermes`; `hermes failover check-standby <group>` is clean on
each backup; no promotion or drill is open. After Phase 1 there is **no handback**: the bash watchers are gone (restore the archive first).

**Where it stands (2026-10-23).** Phases 1 and 2 are applied on both hosts; Phase 3 is the repositories (below). Phase 1: the watchers and the old pull are archived
(Atlas `retired-bash-failover/20261023T035127Z`, Heracles `.../20261023T035928Z`), the `failover-trigger@` keys and the dead crontab comments are
gone, the broker user `failover` is deleted on Hestia, both watcher Cloudflare tokens are revoked, and the three bash-era Home Assistant
automations are deleted. Phase 2: the boot guards, `lib-rev.sh`, both `@reboot` lines and the `standby-sync*` keys are retired
(`.../20261023T072027Z-boot-guards` on each). Left: deleting the archives and the leftovers after a week (hermes #161, 2026-10-30).

## Phase 1: archive the watchers and the old pull (reversible)

On each host, `scripts/retire-bash-failover.sh` moves them into `~/.local/share/hermes/retired-bash-failover/<UTC time>/` (mode 700: it holds the old
tokens), writes `MOVED.txt`, and refuses unless it is safe (no active crontab line for a retired script, no promoted marker, no watcher holding its lock).
Dry run first; `--restore DIR` puts everything back and never overwrites.

```
ssh atlas    'env bash -s' < scripts/retire-bash-failover.sh            # dry run: the list and "dry run"
ssh atlas    'env bash -s -- --apply' < scripts/retire-bash-failover.sh
ssh heracles 'env bash -s' < scripts/retire-bash-failover.sh
ssh heracles 'env bash -s -- --apply' < scripts/retire-bash-failover.sh
```

Then by hand, each with a backup first (`cp -p file file.bak-<time>`), after showing the diff:

1. **`authorized_keys`**: remove the forced-command keys of the retired failback, by comment: `failover-trigger@racknerd-2` on Atlas (`command=".../failback-recv-fwd.sh"`),
   `failover-trigger@rootiest-racknerd` on Heracles (`command=".../.standby-rev/failback-recv.sh"`). Keep `standby-sync*`, `caddy-sync@racknerd-2`, `livesync-backup@hestia`.
2. **The crontab**: delete the dead comment lines (`#cutover-a`, `#cutover-b`, `#takeover a|b`, `#REPLACED-BY-watch-fwd#`). Keep `@reboot ... boot-guard.sh`.
3. **MQTT**: `scripts/retire-mqtt-failover-user.sh` (run as root on **Hestia**, whose Mosquitto the watchers used: `sudo bash -s [-- --apply] < scripts/retire-mqtt-failover-user.sh`; dry run first, backs the files up, reloads with SIGHUP so Zigbee does not blink) deletes the broker user `failover` (the watchers' client; its password sat in `mqtt.opts` on the command line, and was printed once in a session
   on 2026-10-22 while surveying: another reason to remove it, not rotate), and the retired `failover-reply` topic's ACL (docs/rollout/failover.md decision 4).
4. **Cloudflare**: the watchers' `CF_TOKEN` (`failover/rev.env` on Atlas, `standby/cf.env` on Heracles) is retired with them (docs/rollout/failover.md decision 3): revoke it
   in the dashboard, after checking each decider's own Hermes token still verifies (`hermes failover takeover --check`).
5. **Home Assistant**: the bash-era automation in `rootiest-hub/deploy/failover/homeassistant-failover.yaml` that answers `failover-reply`; Hermes's
   `deploy/homeassistant/hermes-failover.yaml` replaced it.
6. After a week with nothing missed: delete the archives (they hold tokens).

## Phase 2: the boot guards (done 2026-10-23)

`boot-guard.sh a|b` ran once at boot: a home that rebooted while its backup served must not start its stale copies. Hermes's **continuous fence**
(docs/rollout/failover.md, "Fencing and the boot guard") does that every 30 seconds. It was drilled first: a dry run, then `fence: on` with a real reboot of
Atlas mid-promotion for group A (its copies stopped 17 s after the daemon started), then group B (`hub-support` stopped, `hub-status`, Caddy and
ntfy left alone), and in every failback it left the home alone once its receive began.

`scripts/retire-boot-guards.sh` does the whole phase on a host, dry run first, into `~/.local/share/hermes/retired-bash-failover/<UTC time>-boot-guards/`
(mode 700):

```
ssh atlas    'env bash -s' < scripts/retire-boot-guards.sh            # dry run
ssh atlas    'env bash -s -- --apply' < scripts/retire-boot-guards.sh
ssh heracles 'env bash -s' < scripts/retire-boot-guards.sh
ssh heracles 'env bash -s -- --apply' < scripts/retire-boot-guards.sh
```

- the `@reboot ... boot-guard.sh a|b` crontab line (the crontab before is kept in the archive)
- `docker/failover/boot-guard.sh` and `lib-rev.sh` (only the guard sourced it), their `.bak-*` copies, the bash era's `crontab.bak-*`
- from `authorized_keys`, the read-only `rrsync` key the peer's guard asked through: `standby-sync@racknerd-2` on Atlas, `standby-sync-rev@racknerd`
  on Heracles (the file before is kept in the archive)
- the private keys only the guard and the retired failback used: `~/.ssh/standby-sync` (Heracles), `standby-sync-rev` (Atlas), `failover-trigger` (both)

It refuses unless Hermes's fence is `on` for the group this host is the home of and the group is at home (`hermes failover fence`), and no promoted
marker exists. It leaves the marker directories (Hermes sets the markers there), `LAST_SNAPSHOT` (the manifest's `installed_stamp`, Phase 3),
`caddy-sync`, `livesync-backup` and `docker/failover/dns-backup` (a `resolv.conf` from a DNS change, not the failover's). `mqtt.opts` had no user
left: Phase 1 archived it.

Note: group B's guard also stopped **ntfy** on Heracles, from before ntfy ran on both hosts at once. ntfy is `live: [atlas, heracles]` now and in
no group, so the fence rightly leaves it: retiring the guard removed a stop of a live service, not a protection.

Undo: `ssh <host> 'env bash -s -- --restore <archive>' < scripts/retire-boot-guards.sh` puts the files, the crontab line and the `authorized_keys`
line back (it never overwrites a file, and adds a line only once).

Self-fencing (the split-tailnet stop and restart) is not in the daemon yet; the boot guard never did it either.

## Phase 3: the repositories and the manifest (2026-10-23)

- **rootiest-hub** (#104): `deploy/failover/` and `deploy/standby/` are removed, and so is `tests/test-failover-rev.sh` with its line in
  `tests/run-tests.sh`. The one live file, Heracles's Portainer override (it bind-mounts `standby-data/`, which Hermes's replica fills), moves to
  `deploy/portainer/heracles-override.yaml`. `docs/failover.md` now points to `docs/rollout/failover.md` and keeps what is still true for the hub: its groups,
  hosts, DNS (`edge2.rootiest.dev`) and the Hestia broker's IPv6 note.
- **hermes**: a takeover only switches Hermes on. Its checks are the ones that say Hermes can decide the group: the live decider runs, the home is
  healthy, the plans build, the standby is ready (no image skew), and no marker is set. `handback` is removed, because there is no watcher to hand
  back to. A real group's drill needs it taken over, not a watcher. The manifest's `failover_groups.<g>.watcher` key is refused as an unknown field.
- **rootiest-infra**:
  - the `watcher:` keys and the `installed_stamp: .../LAST_SNAPSHOT` guards are removed (the old pull that wrote the stamps is gone);
  - the notes and comments that named the bash scripts are reworded;
  - `failback-rsync` and `standby-sqlite` (the bash helpers' images) leave `tooling_images`.

  This manifest validates with Hermes both before and after the hermes change, so the order is infra, then hermes, then a deploy. A deploy
  of the new Hermes with the old manifest is refused by its own manifest check.

After the deploy, by hand (hermes #161, with the archives): the `LAST_SNAPSHOT` files (`docker/standby/` on Heracles, `docker/failover/` on Atlas),
the `failback-rsync` and `standby-sqlite` images, and `~/.local/share/hermes/crontab.before-takeover-*`. The marker directories stay: Hermes sets
the promoted markers there.

## Undoing it

Phase 2: `retire-boot-guards.sh --restore <archive>` on each host (above). Phase 1: `retire-bash-failover.sh --restore <archive>` on each host, then re-add the two `authorized_keys` lines and the crontab line(s) from their backups
(the takeover itself kept `~/.local/share/hermes/crontab.before-takeover-*`), then `hermes failover handback <group>` puts the bash watcher back and
Hermes off. MQTT user and Cloudflare token revocations are the part that is not undone by files: recreate them if the bash side must come back.
