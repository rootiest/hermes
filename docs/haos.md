# Hermes on Home Assistant OS

Talos is a Raspberry Pi 4 that runs Home Assistant OS. That system offers no systemd user service, no cron and no Docker socket for an outside program.
Hermes runs there as a Home Assistant add-on instead. The manifest marks such a host with `platform: haos`. Issue #336.

## What runs

| Part | On a `haos` host |
|---|---|
| Heartbeat pages (`/`, `/problems`, `/vitals`, `/checks`, `/net.json`, ...) | yes, at `heartbeat_port`, which is required |
| Vitals | yes, from `/proc` and `/sys` as on every host |
| Checks | `otbr`, `mqtt`, `matter`, `bluetooth` and `devices`. `z2m` needs Docker. A `matter` check skips the container test, and counts the nodes through the Matter server's WebSocket API (`/ws`, `get_nodes`) on the target's port, so its line is the one a Docker host writes: `ct-matter up 4ms 1 node` |
| Notifications | yes, without buttons, since a press is answered through the API |
| The message after an unclean stop ([heartbeat.md](heartbeat.md#after-an-unclean-stop)) | yes |
| Connectivity probe | yes, when `netprobe` lists the host |
| `/healthz` | yes, beside the heartbeat pages: what a deploy reads to confirm the version and manifest |
| API on `:8421` | no (below) |
| Docker scan, compose standard, update and maintenance tasks, fences, replication, failover | no |

`/problems` lists no containers: the host runs none that the manifest knows. Home Assistant watches its own add-ons and updates.

## No API

The API identifies callers by asking tailscaled (`access` in the manifest). Inside an add-on, tailscaled's socket belongs to the Tailscale add-on and is
out of reach, so the API could not tell callers apart. It is not served. The other hosts know this from the manifest and leave the host out of:

- the fleet view (`/v1/fleet`), and so `hermes docs` and the check that a host is behind
- the weekly digest's history
- notification relays
- the witnesses asked about a failover group or a live target

## The heartbeat address

On Talos, a listener bound to the tailnet address refuses every client. The pages are therefore served on every address, at `heartbeat_port`. They
answer tailnet callers (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`) and loopback. Anyone else gets a 403.

## What the manifest refuses on a `haos` host

The host's `role` must be `standalone`. These fields are refused:

- `units`, `backups`, `backup_job`, `backup_reports`, `maintenance` and `jobs`
- `promoted_marker` and `maintenance_pages`
- `support_dirs`, `secret_readers` and `compose_exceptions`
- `z2m` checks

No service may be homed on the host or fall back to it, and the host may not be in a failover group, on the status page's hosts or in a DNS target.

## The add-on

`deploy/haos` holds the add-on: `config.yaml`, `Dockerfile` and `install-haos.sh`. It is a **local add-on**. The Supervisor builds it on the host
from `/addons/hermes`, so no image registry is involved.

| | |
|---|---|
| Image | `alpine:3.21` (for its CA certificates) with the release's static binary at `/usr/bin/hermes`, run as `hermes run` |
| Home | the add-on's config folder (`/addon_configs/local_hermes` on the host, `/config` inside), set as `HOME`. The layout is the one every host has: `.config/hermes/manifest.yaml` and `.sig`, `owner.keys`, `notify-secrets.yaml`, `.local/share/hermes/state.db` |
| Network | `host_network: true`, for the tailnet address |
| Start | `boot: auto`, `startup: services`. The Supervisor's watchdog restarts it when the heartbeat port stops accepting connections |
| Home Assistant API | `homeassistant_api: true`, for the `bluetooth` and `devices` checks: they reach Home Assistant through the Supervisor (`target: supervisor`) with the add-on's own `SUPERVISOR_TOKEN`, so no token is made or stored. That token has an administrator's rights in Home Assistant; Hermes only reads the state of Bluetooth and of the labelled devices with it |
| Backups | `backup: hot`, so a Home Assistant backup does not stop it. Its home is part of the backup |

The add-on has no access to Docker or the Supervisor API, and asks for none.

## Deploying

`make deploy TOKEN=1` takes a `haos` host with the others. For such a host it:

- builds a second binary for `$HERMES_HAOS_ARCH` (default `arm64`)
- logs in as `$HERMES_HAOS_USER` (default `root`): the SSH add-on, where `/addons`, `/addon_configs` and the `ha` CLI are
- stages the binary, the manifest pair and `deploy/haos`

`run-install.sh` sees it is on a Home Assistant OS host (`/addon_configs` and `ha` are there) and runs `install-haos.sh` in place of
`install-on-host.sh`. The installer:

1. checks the binary's checksum and version, and the manifest. When the add-on's home pins owner keys, it also checks the owner's signature, as on
   every host.
2. puts the manifest pair in the add-on's home, and the binary, `Dockerfile` and `config.yaml` in `/addons/hermes`. The release's version and the
   heartbeat port go into `config.yaml`.
3. has the Supervisor take it: `ha apps install` the first time, `ha apps update` for a new version (the Supervisor rebuilds the image), or
   `ha apps restart` for the same version with a new manifest.
4. waits up to five minutes for `/healthz` on `127.0.0.1:<heartbeat_port>` to report the version and the manifest. A first build on a Raspberry
   Pi pulls its base image.

5. asks Home Assistant to look at the add-on's version again (`homeassistant.update_entity` for `update.hermes_update`). Home Assistant does so only
   every 15 minutes by itself, and until then offers an update that is already installed. If that does not work the install stands all the same.

6. makes `hermes` a command in the SSH add-on ([below](#the-hermes-command)).

**Nothing has to be updated in Home Assistant.** The update it shows for Hermes while a deploy runs is that deploy. Its **changelog** lists the last 30
merges, one section for each version. `deploy/changelog.sh` makes it from the git history when Hermes is built. It is inside the signed binary
(`hermes release changelog`), and the installer puts it in `/addons/hermes/CHANGELOG.md`.

If any of that fails, it puts back the add-on folder, the manifest pair and the version the Supervisor ran. A manifest-only deploy (`-M`) changes
only the manifest pair and restarts the add-on. It does nothing when the add-on already runs that manifest.

### The `hermes` command

`ssh talos 'hermes devices windows --all'` works as on any other host. The installer writes `/addon_configs/local_hermes/bin/hermes`, which runs the
release with the add-on's home as `HOME`, and links it as `/usr/local/bin/hermes`. A file there that is not a link is left alone.

The script stays, but the link is in the SSH add-on's own container and is gone when that add-on restarts or is updated, until the next deploy. To have it
made at every start, add this once to `init_commands` in the SSH add-on's configuration:

```yaml
init_commands:
  - ln -sfn /addon_configs/local_hermes/bin/hermes /usr/local/bin/hermes
```

### Passed on by a courier

A deploy approved with a passkey (`make deploy`, [passkey-deploys.md](passkey-deploys.md)) cannot reach a `haos` host by itself: the add-on serves no API to
send a release to, and cannot replace itself. The hosts in the manifest's `release.couriers` pass it on:

1. The deploy names the host in the release the owner approves, builds its binary, and leaves that with the couriers it goes to. A courier keeps it
   in `~/.local/share/hermes/carry/` once the approval has verified there.
2. A courier looks every minute, and waits until **every other host of the manifest** is healthy on that release. Once it has seen that, a host that goes
   down later changes nothing.
3. The first courier passes it on. Each next one waits 20 minutes longer, and does it only if the host still does not run the release.
4. On the host, `hermes release receive` checks it with the owner keys pinned **there**: both signatures (ML-DSA-87), that the release names this host,
   that the manifest and the binary are the signed ones, and that it is newer than what runs and than the last one taken. Then the usual installer runs, with
   its health check and rollback.
5. The courier tells the owner that the deploy is done, on every host: a deploy to the whole fleet sends no message of its own when it went well.
   A release that was refused or rolled back here is reported at once and not tried again: it needs a new deploy. A host that cannot be reached is tried
   every minute. The owner hears of that once, an hour after the approval, and again when it has worked.

A manifest-only deploy takes the same way. A newer release replaces one that still waits, and a deploy with the hardware token ends the wait.

**What a courier can do.** Its SSH key runs one command on the host, from the courier's address, and nothing else: no shell, no forwarding. So someone
who takes over a courier can hold a release back, or send one the owner has approved for this host with a passkey and that is newer than what runs there.
They cannot change one or make one. The difference to the other hosts is the time: an approval is taken after its ten minutes here, because the host may
have been away. Such a release may be one that failed on the others.

**Setting it up**, once, with a Hermes that knows couriers on every host (the `haos` host too: `make deploy TOKEN=1`):

1. Add `couriers` to the manifest's `release` and deploy it. Until the next steps are done the deploys skip the host and say why.
2. On each courier, run `hermes release courier-key`. It makes `~/.config/hermes/courier.key`, writes the host's SSH key down in `courier.known_hosts` (compare the
   fingerprint it shows), and prints one line.
3. Add each line to the authorized keys in the SSH add-on's configuration, and restart that add-on.
4. Test it from a courier. This asks for a release that does not exist, and must answer `"state":"none"` without an error:

   ```sh
   ssh -F /dev/null -i ~/.config/hermes/courier.key -o IdentitiesOnly=yes -o UserKnownHostsFile=~/.config/hermes/courier.known_hosts root@<tailnet address> status 00000000000000000000000000000000
   ```

To retire a courier, take its line out of the SSH add-on and its name out of `release.couriers`. Its log says what it waits for: `journalctl --user -u hermes | grep courier:`.

`make pin` pins owner keys in the add-on's home the same way, restarting the add-on through the Supervisor.

## Setting up a host

Once per host, before its first deploy:

1. Install the **Advanced SSH & Web Terminal** add-on, which gives `root` a shell with `/addons`, `/addon_configs` and the `ha` CLI. Authorize the
   workstation's key there, and add an SSH alias for the host (`ssh: [talos]` in the manifest).
2. Give the host its broker user and secrets as on any host: `notify-secrets.yaml` goes in `/addon_configs/local_hermes/.config/hermes/`.
3. Add the host to the manifest (`role: standalone`, `platform: haos`, `heartbeat_port`) and deploy (`make deploy TOKEN=1`). Then run `make pin HOSTS=<host>`.
