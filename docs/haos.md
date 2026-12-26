# Hermes on Home Assistant OS

Talos is a Raspberry Pi 4 that runs Home Assistant OS. That system offers no systemd user service, no cron and no Docker socket for an outside program.
Hermes runs there as a Home Assistant add-on instead. The manifest marks such a host with `platform: haos`. Issue #336.

## What runs

| Part | On a `haos` host |
|---|---|
| Heartbeat pages (`/`, `/problems`, `/vitals`, `/checks`, `/net.json`, ...) | yes, at `heartbeat_port`, which is required |
| Vitals | yes, from `/proc` and `/sys` as on every host |
| Checks | `otbr`, `mqtt` and `matter`. `z2m` needs Docker. A `matter` check skips the container test, and counts the nodes through the Matter server's WebSocket API (`/ws`, `get_nodes`) on the target's port, so its line is the one a Docker host writes: `ct-matter up 4ms 1 node` |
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

If any of that fails, it puts back the add-on folder, the manifest pair and the version the Supervisor ran. A manifest-only deploy (`-M`) changes
only the manifest pair and restarts the add-on. It does nothing when the add-on already runs that manifest.

A deploy approved with a passkey (`make deploy`, [passkey-deploys.md](passkey-deploys.md)) skips a `haos` host and says so: the add-on serves no
API to send a release to, and cannot replace itself. Deploy it with the hardware token: `make deploy TOKEN=1 HOSTS=talos`.

`make pin` pins owner keys in the add-on's home the same way, restarting the add-on through the Supervisor.

## Setting up a host

Once per host, before its first deploy:

1. Install the **Advanced SSH & Web Terminal** add-on, which gives `root` a shell with `/addons`, `/addon_configs` and the `ha` CLI. Authorize the
   workstation's key there, and add an SSH alias for the host (`ssh: [talos]` in the manifest).
2. Give the host its broker user and secrets as on any host: `notify-secrets.yaml` goes in `/addon_configs/local_hermes/.config/hermes/`.
3. Add the host to the manifest (`role: standalone`, `platform: haos`, `heartbeat_port`) and deploy (`make deploy TOKEN=1`). Then run `make pin HOSTS=<host>`.
