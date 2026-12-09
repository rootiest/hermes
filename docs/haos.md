# Hermes on Home Assistant OS

Talos is a Raspberry Pi 4 that runs Home Assistant OS. That system offers no systemd user service, no cron and no Docker socket for an outside program.
Hermes runs there as a Home Assistant add-on instead. The manifest marks such a host with `platform: haos`. Issue #336.

## What runs

| Part | On a `haos` host |
|---|---|
| Heartbeat pages (`/`, `/problems`, `/vitals`, `/checks`, `/net.json`, ...) | yes, at `heartbeat_port`, which is required |
| Vitals | yes, from `/proc` and `/sys` as on every host |
| Checks | `otbr` and `mqtt` only. `z2m` and `matter` need Docker |
| Notifications | yes, without buttons, since a press is answered through the API |
| Connectivity probe | yes, when `netprobe` lists the host |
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
- `z2m` and `matter` checks

No service may be homed on the host or fall back to it, and the host may not be in a failover group, on the status page's hosts or in a DNS target.
