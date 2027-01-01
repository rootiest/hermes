# hermes documentation

Per-host agent for the Rootiest servers: service catalog, heartbeat, replication and failover, deploy. One Go binary on every host.

## Policy: docs are the single source of truth

Everything about this project is documented here. A change is not done until the docs
under this directory describe it. Generated documents are never edited by hand: edit
the source and regenerate.

## Contents

- [design.md](design.md): start here. What Hermes is and why, its invariants, the architecture, authority and fencing, failover, testing and deploy, as built.
- [manifest.md](manifest.md): the manifest schema and how to validate one.
- [catalog.md](catalog.md): `hermes catalog` and `hermes drift`, what they record and the drift codes.
- [compose.md](compose.md): `hermes compose check`, the compose standard's rules as Hermes checks them, and their exceptions; `hermes compose perms`, which hands what the agents user created or replaced in `~/docker` back to the owner.
- [security.md](security.md): identities and credentials: each host's own keys and secrets, the signed manifest and owner keys, and how a host is revoked.
- [api.md](api.md): `hermes run`, the endpoints and who may call them.
- [deploy.md](deploy.md): deploying and rolling back with `make deploy`, and the one command each host needs.
- [passkey-deploys.md](passkey-deploys.md): `make deploy`, approved from a phone with a passkey: the two signatures, where the owner is asked and told (`NOTIFY=`), what a host checks, what it protects against, setting it up and revoking a key.
- [ship-it.md](ship-it.md): the rules for pull requests, merging and deploying, step by step.
- [heartbeat.md](heartbeat.md): the heartbeat pages Hermes serves, what `/problems` reports, the message after an unclean stop, and `hermes probe`.
- [devices.md](devices.md): the smart home devices watched through Home Assistant: the labels, what counts as offline, silent or low on battery, temperatures that are impossible, too low or too high, devices that wake up, device windows for known problems, and `hermes devices`.
- [netprobe.md](netprobe.md): the connectivity probe: each host's public IP, latency to a few anchors, boot time and a speed test now and then, at `/net.json` and over MQTT with a presence topic the broker marks offline.
- [haos.md](haos.md): Hermes as a Home Assistant OS add-on (Talos), what runs there and what the manifest refuses on such a host.
- [tasks.md](tasks.md): the maintenance tasks on each host: state, schedules, modes and how to stop them.
- [backup.md](backup.md): the restic job on each host (`deploy/restic`): what it backs up, the B2 repositories, the weekly restore check and restoring.
- [icons.md](icons.md): icon tracking: which icon each service shows, whether it is the current one in rootiest-icons.
- [notify.md](notify.md): the plan for one notification function (notifiers, routes, failover) between M3 and M4.
- [digest.md](digest.md): the weekly fleet digest (plan): one message a week by email and Mattermost instead of a push per host per night, what it says, when a week is clean.
- [flip.md](flip.md): the flip: every public name is a CNAME to a target whose records Hermes points itself, in place of Cloudflare's load balancers.
- [provider-notices.md](provider-notices.md): the watch on the hosting providers' maintenance feeds: what is told, for which server, how loud, and what happens when a feed cannot be read.
- [maintenance.md](maintenance.md): maintenance windows: `hermes maintenance on 30m`, what a host holds while one is open, the file bash monitors read, and the slices.
- [status-messages.md](status-messages.md): writing on the status page's Recent events list: `hermes status`, the Mattermost command and how to set them up.

## Rollout history

[rollout/](rollout/README.md) holds the plans and records of the milestones (M0 to M6) in which Hermes replaced the
bash scripts, one piece at a time: what the estate looked like, the decisions and why, and how each cutover and drill went.
Commits and code comments name these milestones by code (M4g, for example); the index there maps each code to its document.
