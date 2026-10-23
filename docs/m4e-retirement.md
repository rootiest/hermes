# M4e: retiring the bash failover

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
   on 2026-10-22 while surveying: another reason to remove it, not rotate), and the retired `failover-reply` topic's ACL (docs/m4.md decision 4).
4. **Cloudflare**: the watchers' `CF_TOKEN` (`failover/rev.env` on Atlas, `standby/cf.env` on Heracles) is retired with them (docs/m4.md decision 3): revoke it
   in the dashboard, after checking each decider's own Hermes token still verifies (`hermes failover takeover --check`).
5. **Home Assistant**: the bash-era automation in `rootiest-hub/deploy/failover/homeassistant-failover.yaml` that answers `failover-reply`; Hermes's
   `deploy/homeassistant/hermes-failover.yaml` replaced it.
6. After a week with nothing missed: delete the archives (they hold tokens).

## Phase 2: the boot guards (the fence is built; drill it first)

`boot-guard.sh a|b` runs once at boot: a home that reboots while its backup serves must not start its stale copies. Hermes's **continuous fence**
(docs/m4.md, "Fencing and the boot guard") does that every 30 seconds and defaults to a dry run. To retire the guards:

1. Deploy, and look at `hermes failover fence a` (on Atlas) and `b` (on Heracles) in the normal state: "the group is at home", no copies to stop.
2. During a drill, with the home's services quiesced and the backup serving, the fence logs "would stop ..." only if copies run on the home
   (`hermes failover events -g <group>`, kind `fence`). Start one by hand on the home to see it say so.
3. Set `fence: on` for the group in the manifest, deploy, and drill again: **reboot the home mid-promotion** (the backup holds the group) and see
   the home's copies stopped within a couple of minutes of the daemon starting, with a critical notice. Then fail back and see the fence leave the
   home's copies alone once its receive has begun.
4. Then retire `boot-guard.sh`, `lib-rev.sh`, the two `@reboot` lines, the `standby-sync*` keys and `mqtt.opts`'s last user, and the manifest's
   `promoted_marker` location can stay (Hermes reads it) or move.

Self-fencing (the split-tailnet stop and restart) is not in the daemon yet; the boot guard never did it either.

## Phase 3: the repositories and the manifest

- **rootiest-hub**: `deploy/failover/` (the scripts above, `drill-a.sh`, `drill-b.sh`, `install.sh`, `setup-*.sh`, `homeassistant-failover.yaml`), `tests/test-failover-rev.sh`
  and its CI entry (`tests/run-tests.sh`), and `docs/failover.md` (replace with a pointer to hermes `docs/m4.md`). Keep what Phase 2 still needs until then.
- **hermes**: `takeover`/`handback` need the watcher's script; once it is gone `handback` has nothing to put back. Decide whether to keep them as the
  record of the hand-over or remove them with the manifest's `failover_groups.<g>.watcher` keys. Mark M4e done in docs/m4.md.
- **rootiest-infra manifest**: the `installed_stamp: docker/standby/LAST_SNAPSHOT` / `docker/failover/LAST_SNAPSHOT` guards (Hermes refuses to install
  within 15 minutes of the old pull's stamp; with no old pull they only cost a stat), the `watcher:` keys, and the notes naming the scripts.

## Undoing it

Phase 1: `retire-bash-failover.sh --restore <archive>` on each host, then re-add the two `authorized_keys` lines and the crontab line(s) from their backups
(the takeover itself kept `~/.local/share/hermes/crontab.before-takeover-*`), then `hermes failover handback <group>` puts the bash watcher back and
Hermes off. MQTT user and Cloudflare token revocations are the part that is not undone by files: recreate them if the bash side must come back.
