# hermes documentation

Per-host agent for the Rootiest servers: service catalog, heartbeat, replication and failover, deploy. One Go binary on every host.

## Policy: docs are the single source of truth

Everything about this project is documented here. A change is not done until the docs
under this directory describe it. Generated documents are never edited by hand: edit
the source and regenerate.

## Contents

- [manifest.md](manifest.md): the manifest schema and how to validate one.
- [catalog.md](catalog.md): `hermes catalog` and `hermes drift`, what they record and the drift codes.
- [compose.md](compose.md): `hermes compose check`, the compose standard's rules as Hermes checks them, and their exceptions; `hermes compose perms`, which hands what the agents user created or replaced in `~/docker` back to the owner.
- [api.md](api.md): `hermes run`, the endpoints and who may call them.
- [deploy.md](deploy.md): deploying and rolling back with `make deploy`, and the one command each host needs.
- [ship-it.md](ship-it.md): the rules for pull requests, merging and deploying, step by step.
- [heartbeat.md](heartbeat.md): the heartbeat pages Hermes serves, what `/problems` reports, and `hermes probe`.
- [netprobe.md](netprobe.md): the connectivity probe: each host's public IP, latency to a few anchors, boot time and a speed test now and then, at `/net.json` and over MQTT with a presence topic the broker marks offline.
- [haos.md](haos.md): Hermes as a Home Assistant OS add-on (Talos), what runs there and what the manifest refuses on such a host.
- [m1.md](m1.md): the heartbeat milestone (done): what the hub reads and how the cutover went.
- [tasks.md](tasks.md): the maintenance tasks on each host: state, schedules, modes and how to stop them.
- [backup.md](backup.md): the restic job on each host (`deploy/restic`): what it backs up, the B2 repositories, the weekly restore check and restoring.
- [icons.md](icons.md): icon tracking: which icon each service shows, whether it is the current one in rootiest-icons.
- [m2.md](m2.md): the plan for maintenance tasks, job observation and icon records.
- [notify.md](notify.md): the plan for one notification function (notifiers, routes, failover) between M3 and M4.
- [digest.md](digest.md): the weekly fleet digest (plan): one message a week by email and Mattermost instead of a push per host per night, what it says, when a week is clean.
- [maintenance.md](maintenance.md): maintenance windows: `hermes maintenance on 30m`, what a host holds while one is open, the file bash monitors read, and the slices.
- [status-messages.md](status-messages.md): writing on the status page's Recent events list: `hermes status`, the Mattermost command and how to set them up.
- [m4g.md](m4g.md): a failover group's second backup (group C: Heracles, then Atlas): the design, the decisions and the PRs.
- [m5.md](m5.md): backups and icon deploys, the plan (decided 2026-10-26): what the restic jobs do today, the gaps (a failed-over group's data is backed up nowhere), and the milestones.
- [design.md](design.md): what Hermes is, the catalog and API, authority and fencing, failover, testing, deploy and the migration plan.

More documents (operations, API reference) are added as each milestone lands.
