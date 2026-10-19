# Deploying Hermes

Hermes runs on every host as a **systemd user service** for the `rootiest` account. Nothing needs root except one command per host, once.

## One-time, per host (owner, needs sudo)

```sh
sudo loginctl enable-linger rootiest
```

Without lingering, the user's service manager stops when the last login ends and does not start at boot. The installer notices and prints this
command (`ACTION NEEDED`) when it is missing; `deploy.sh` repeats it at the end.

## Deploy

From a clean checkout of `hermes` with `rootiest-infra` next to it:

```sh
make deploy                       # every host in the manifest, canary first
make deploy HOSTS="prometheus"    # just those hosts (the first one named is the canary)
make deploy DRY=1                 # build, check the manifest, print the plan, change nothing
make deploy MANIFEST=/path/to/manifest.yaml
make deploy SIGN_KEY=~/.ssh/id_ed25519_sk_<token>   # sign the manifest for this deploy (one touch); or set $HERMES_SIGN_KEY
```

A host that pins owner keys installs only a manifest one of them signed ([security.md](security.md)); without `SIGN_KEY` the deploy warns and ships the
manifest unsigned, which such a host refuses before it changes anything.

`deploy/deploy.sh` builds a static binary stamped with `git describe`, validates the manifest, and for each host in turn copies the binary, the
manifest, the unit and `install-on-host.sh` into `~/.local/share/hermes/staging/<version>/` and runs the installer there over SSH. It stops at the
first host that fails, so a broken release never leaves the canary. It needs the workstation and SSH and **nothing else: not Gitea, not CI**.
That is deliberate, so a deploy still works when the thing being deployed is what broke.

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

```
~/.local/share/hermes/releases/<version>/hermes   current -> releases/<version>   previous -> releases/<older>
~/.config/hermes/manifest.yaml                    ~/.config/systemd/user/hermes.service
```

## Operating it

```sh
systemctl --user status hermes        journalctl --user -u hermes -f
curl http://<tailnet address>:8421/healthz          # open to the tailnet; the other endpoints need a manifest host or device
hermes drift                                        # run on the host: the same checks the daemon serves
```

Manual rollback: `ln -sfn "$(readlink ~/.local/share/hermes/previous)" ~/.local/share/hermes/current` then `systemctl --user restart hermes`.

## Tests

`tests/test-deploy.sh` runs the installer in a sandbox with stub `systemctl`, `curl` and `loginctl` and real binaries of several versions: first install,
upgrade, an unhealthy release rolled back, heartbeat pages that do not answer, a manifest change rolled back with it, a wrong checksum, an invalid manifest, a restart failure, pruning
and the lingering warning. It is part of `make test`.

## Later

A CI deploy (build and test on merge, canary host, then the rest, through a deploy key limited to the installer) is planned; it will call the same
scripts and never be required for a deploy to be possible. See [design.md](design.md), section 11.
