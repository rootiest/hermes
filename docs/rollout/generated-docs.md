# The facts come from Hermes (M6)

Status: **done, 2026-10-28.** Part of [design.md](../design.md), section 12. M6a is hermes #226; M6b, M6c and M6d are rootiest-ai-private #96, #97,
#98 and #99 and rootiest-infra #94 (each slice's "As built" note below). Pending the owner's merge: rootiest-ai-private #99 (M6d).

**Goal.** The infra skills in `rootiest-ai-private` stop keeping facts by hand. What runs where, on which ports and images, which host
serves which group and what each host is, comes from Hermes. It comes in two forms: reference files generated from the manifest and the
fleet view and committed beside the skills, and the API for anything that must be current. The prose that stays explains why things are
the way they are, how to change them, and what happened. It no longer lists what Hermes can say.

**Exit** (design.md, section 12, reworded where the survey shows it was wrong):
- every table of hosts, services, containers, compose directories, hostnames, roles and failover groups in the infra skills is generated
  by `hermes docs`, and none is kept by hand;
- the skills ask the API when they need the current state (who serves a group, what is running, what drifts), with one script and its tests;
- `infra-verify` checks with Hermes what Hermes can see, and checks by hand only what it cannot (Caddy, Cloudflare, Pocket ID);
- the narrative that remains is correct as of the day M6 ends.

**Iolaus stays** (the owner, 2026-10-27). The design's M6 row also retired Iolaus. The owner may keep it, or replace it with a bigger VPS.
Its contract runs until January or February 2027, and it carries the MQTT alert broker. Its retirement, or its replacement, is decided
later and is not in M6. When it happens, the broker would most likely move to Prometheus.

## What exists today (surveyed 2026-10-27, read-only)

The facts live in `rootiest-ai-private`, under `plugins/rootiest-infra/skills/`:

| File | Lines | Verified | Holds |
|---|---|---|---|
| `infra/reference/services.md` | 242 | 2026-10-11 | Hosts table; public services per host (hostname, upstream, auth, long notes); redirects; external sites; DNS rules; OIDC clients; icons; gating chain; monitoring and backups; the container index |
| `infra-hosts-ssh/reference/hosts.md` | 350 | 2026-10-07 | Nicknames; maintenance windows; SSH server and host certificates; layout per host; Tailscale addresses; MQTT brokers; Prometheus's setup; runner labels; DNS resolvers |
| `infra-docker-caddy/reference/layout.md` | 205 | 2026-10-07 | Caddy layout, error pages, the standby Caddy |
| `infra-troubleshoot/reference/failover.md` | 181 | 2026-10-10 | The bash failover between Atlas and Heracles |
| `infra-troubleshoot/reference/known-issues.md` | 69 | 2026-10-11 | Open and fixed problems |
| `infra-verify/scripts/verify.sh`, `services-check.sh` | 88, 73 | | Live checks over SSH; containers, Caddy sites, DNS names and OIDC clients that `services.md` does not mention |

From the workstation, `GET /v1/fleet` on any host answers for all five hosts. The workstation is a device in the manifest. The answer
lists 86 long-running containers: Atlas 25, Heracles 19, Hestia 31, Iolaus 4, Prometheus 7. The manifest already holds each service's
compose directory per host, home, backups or `live` hosts, failover group, criticality and public hostnames (`edge.hostnames`, 22
services). It also holds each host's addresses, role, SSH aliases, tasks, jobs and backups.

## Findings

1. **The hand-written facts are right by name but wrong by place and time.** Every `Verified:` stamp is 16 to 23 days old. Some examples:
   - Gitea is still listed under "Public services on atlas", though its home has been Prometheus since M4f.
   - `failover.md` describes the bash watchers and standby scripts that M4e retired.
   - The backups table is from 2026-10-11 and puts the restic job in rootiest-hub (moved to Hermes in M5e).
   - The container index lists `ha-mcp` on Atlas and `proton-bridge` and `tailscale-bridge` on Hestia, and none of them runs.
   - Heracles's `restic-server` is in the manifest and running, but appears nowhere in the prose.
2. **`services-check.sh` never looks at Heracles.** It collects containers from Atlas, Hestia, Iolaus and Prometheus only. Hermes's drift
   covers all five hosts.
3. **Hermes already reports the drift that `services-check.sh` hunts for.** It finds a running container that is not in the manifest, and
   a port bound to every interface without being declared. Today its only warning is the `ha-tailnet` Compose project on Hestia, which
   is running but not declared in the manifest.
4. **Some facts are not Hermes's to know.** These stay hand-written, or come from their own tools (`cf.sh`, `rid.sh`):
   - a site's upstream port and auth method, which are in the Caddyfile;
   - the OIDC clients, which are in Pocket ID;
   - the DNS rules and redirects, which are in Cloudflare;
   - the runner labels, which are in Gitea;
   - host certificates and Tailnet Lock.
   A generated table must not pretend to cover them.

## Rules

- **Generated is generated.** A generated file starts with a line that says so and names the command. Nobody edits it by hand.
  `hermes docs --check` fails when a file differs from what the command would write.
- **A diff means a change.** Generated files hold only what changes when someone changes something: a deploy, the manifest, a compose
  file. They leave out state: memory in use, load, uptime, health, start times, and who serves a group right now. State is the API's job.
  The only stamp is the manifest's signing time, which changes only with a deploy.
- **Nothing secret.** Generated files hold the same kinds of facts as today's hand-written ones: names, addresses, ports and images. They
  never hold environment values, labels or file contents. The catalog never records those anyway (design.md, section 5.1).
  `tests/scan-built.sh` keeps scanning the built plugins.
- **The skills never act through the API.** It is read-only for devices, and M6 adds no write endpoint.

## Milestones

### M6a: `hermes docs` (M)

A workstation command: `hermes docs [--from HOST] [--manifest FILE] --out DIR [--check]`.
- It reads `/v1/fleet` from one host (default the witness, then the others in turn) and the manifest from the rootiest-infra checkout.
- It refuses to write when a host's view is stale or missing, so a down host never wipes its section. A Home Assistant OS host (`platform: haos`,
  [haos.md](../haos.md)) has no API and is never in the fleet view: its hosts.md section comes from the manifest alone, and it has no services or containers.

It writes three files:

- **`hosts.md`:** per host:
  - nickname, backend name, SSH aliases, tailnet and public addresses, role, edge, heartbeat port;
  - CPUs, memory and disk totals; kernel, Docker and Hermes versions;
  - its maintenance tasks with their modes, its watched cron jobs and its backups;
  - the failover groups it is home, backup or decider of.
- **`services.md`:** per service:
  - name and id;
  - each host that carries it, with its role there (home, backup, live, standby) and its compose directory;
  - public hostnames, failover group, criticality and backups;
  - its containers, with image and tag, restart policy, and published ports with the address they are bound to.
- **`containers.md`:** every container per host, the service it belongs to, and the host's role for that service (owner, standby, live or
  unexpected, from `catalog.RoleOn` as in `services.md`; `-` for a container no manifest service declares). This is today's container index,
  which `grep` finds, so a failover service's stopped standby copies read `standby` rather than looking like they run there. It skips CI job
  containers and `job-*` containers, as `services-check.sh` does.

Order is fixed (hosts and services by id), so two runs on the same estate write the same bytes.

Tests use a fleet fixture, a golden output, and a fixture with a stale host that must be refused.

**As built (2026-10-27).** `internal/docs` renders, and `cmd/hermes/docs.go` reads and writes:

```sh
hermes docs --manifest ~/projects/rootiest-infra/manifest/manifest.yaml --out <dir>          # wrote / unchanged, per file
hermes docs --manifest ~/projects/rootiest-infra/manifest/manifest.yaml --out <dir> --check  # current / stale / missing; exit 1 if any is not current
```

- **The manifest check.** Each host now reports the hash of the manifest it runs (`manifest_sha256` in its host facts, beside
  `manifest_signed`). `hermes docs` refuses a manifest file whose hash differs from the hosts'. The hosts report it only after the next deploy;
  until then a note says they don't, and the file given is taken to be theirs.
- **First run against the estate:**
  - hosts.md is 159 lines, services.md 389 and containers.md 117.
  - A second run wrote the same bytes.
  - Two things it shows belong to M6c:
    - Prometheus runs a `caddy` container that the manifest's `caddy` service does not place there, so the role says `unexpected`.
    - Hestia's `ha-tailnet` is not in the manifest.
- **Expected churn.** Hestia's Home Assistant add-ons update their image tags on their own, and every deploy changes the Hermes version in
  hosts.md. Both are real changes, so `--check` reports them, and running `hermes docs` again absorbs them.

### M6b: the skills ask Hermes (S to M)

`infra-hosts-ssh/scripts/fleet.sh`, beside `rexec.sh`:
- **Commands:** `fleet.sh hosts | services | where <service> | placement | drift | tasks | jobs | icons`.
- **How it reads:** `curl` to `:8421` on Heracles, then Atlas, then Prometheus. `jq` shapes the output into short lines.
- **Failures:** it exits non-zero, with the reason, when no host answers or the caller is refused. It never falls back to SSH.
- **Tests:** stubbed `curl`, like the other scripts' tests.

The router skill (`infra`) and the skills that need current state (`infra-troubleshoot`, `infra-docker-caddy`, `infra-hosts-ssh`) say:
read the generated files first; run `fleet.sh` for anything that must be current.

To check in M6b: whether the cloud agent's Tailscale node is admitted as a device. Today it is admitted only if it is untagged and
owned by the owner. If it is refused, cloud sessions use the generated files only. Admitting it is the owner's decision, not part of M6,
because the cloud environment's variables can be read by anyone who uses that environment (`cloud-agent.md`).

**As built (2026-10-27, rootiest-ai-private #96).** `fleet.sh` reads `/v1/fleet` and `/v1/placement` from the first host that answers
(Heracles, Atlas, Prometheus, then Hestia and Iolaus: any host answers for all five), and `/v1/tasks` and `/v1/icons` from every host or the
one named (`jobs` is the `jobs` field of `/v1/tasks`). `drift` prints `host<TAB>kind<TAB>subject<TAB>detail` and exits 0 (none), 1 (drift; a
stale or missing host is an `unreachable` line) or 2 (no host answered, refused, usage); M6c relies on it. 30 cases against a stubbed `curl`.
**The cloud agent is not admitted:** its node is tagged `tag:claude-cloud`, which the manifest's `access` block refuses (and the tailnet
policy gives it port 22 only), so cloud sessions get `refused (403)` and the skill sends them to the generated files. Admitting it stays the
owner's decision.

### M6c: `infra-verify` through Hermes (S to M)

- **`services-check.sh`:**
  - Its container check is replaced by `fleet.sh drift`, which covers all five hosts.
  - Its Caddy-site and DNS-name checks compare against the manifest's `edge.hostnames` and `dns.names`, not against the prose. Any
    hostname that is not a service's hostname is listed with a reason in the prose.
  - Its OIDC check stays as it is: the client list is Pocket ID's, not Hermes's.
- **`verify.sh`:** keeps the checks Hermes cannot make: the Caddy catch-all, Hestia's native Caddy staying off, the gate's 401. It drops
  the ones Hermes covers, and adds `hermes docs --check` against the committed files.
- **The weekly `rootiest-services-check.timer`** runs the new pair. Drift in the generated files shows as `DRIFT generated`.
- **Hestia's `ha-tailnet`** is declared in the manifest. That clears Hermes's one warning before the timer starts relying on drift.

**As built (2026-10-27/28, rootiest-ai-private #97 and #98, rootiest-infra #94).**
- `services-check.sh`: `fleet` is `fleet.sh drift`; `caddy` and `dns` compare the live Caddyfile and Cloudflare with the manifest and a new
  table in services.md, "Hostnames that are not a service's" (about 50 names, each with its reason); `hostnames` checks the other way; `oidc`
  as before.
- `verify.sh` keeps the stamps, Hestia's native Caddy, the pages and gate answers and the catch-all, and adds `generated` (`hermes docs --check`
  against the committed files: `DRIFT generated` when stale). The tests stub `fleet.sh` and `hermes`.
- `tests/scan-built.sh` lets a whole `sha256:<64 hex>` image digest through (the generated files hold them).
- The weekly timer is a systemd user unit on the workstation only; `services-check-scheduled.sh` runs the pair, so the unit was unchanged. It
  finds hermes through `HERMES=~/projects/hermes/bin/hermes` in `~/.config/rootiest-infra/services-check.env` (the binary `make deploy` builds).
- The manifest declares Hestia's `ha-tailnet` and puts Prometheus's Caddy in `caddy`'s `live` list. Deployed 2026-10-28 00:18 UTC (manifest
  `912fd3e41870`); `fleet.sh drift` is clean since, and the generated files were refreshed (#98).

### M6d: the narrative (M)

This happens in `rootiest-ai-private`, with the generated files committed under `infra/reference/generated/`:

- **`services.md`:**
  - **Removed:** the hosts table, the container index, and the host and upstream columns where the generated `services.md` says the
    same.
  - **Kept**, under each service's id as a heading: the long notes (why, how to change it, what to recheck after an upgrade). Also the
    OIDC clients, redirects, external sites, DNS rules and the gating chain.
  - **Rewritten:** the backups section, from M5's state.
- **`hosts.md`:** the layout table and the Tailscale addresses go. The nicknames, SSH, certificates, maintenance windows, brokers,
  Prometheus's setup, runner labels and DNS sections stay. Each is checked against the hosts and stamped again.
- **`failover.md`:** rewritten for Hermes. It covers the groups and who decides, how to read the placement (`fleet.sh placement`), what a
  person may run (hold, drill, failback), and pointers to this repository's docs. Nothing of the retired bash failover stays, except
  the history line.
- **`known-issues.md` and `layout.md`:** checked and stamped again. Fixed issues move to "Resolved".
- **The README's "Keeping the services map current":** says how the generated files are refreshed: `hermes docs` from the workstation,
  committed through a PR, and checked weekly.

**As built (2026-10-28, rootiest-ai-private #99).** services.md is one heading per manifest id (hostnames, Caddy upstream, auth, the notes)
with the hosts table, the container index and the per-host grouping gone; its DNS rules describe the targets and its backups section M5.
hosts.md lost the layout table and the address list. failover.md is rewritten for Hermes (the policy, the targets, what a person may run,
LiveSync, one history paragraph). known-issues.md moves the backup gaps and the runners' 502 (#158) to Resolved and adds #223 and #224;
layout.md describes Heracles as the second edge and Prometheus's own Caddy. Checked read-only against the hosts as it was written: Gitea's SSH
passthrough is on all three of its hosts; `proton-bridge` and `tailscale-bridge` are gone from Hestia. **Found, not fixed:** Prometheus's
Gitea has no webhook allow-list in its environment and Prometheus has no `hooks_net`; how its webhooks reach Mattermost is to be checked.

## Not in M6

- **Retiring or replacing Iolaus** (above).
- **The status page reading the catalog** instead of rootiest-hub's `config/catalog.json` (design.md, section 5.5, "Feeds"). The hub's
  catalog and the manifest are now joined by service name and compared, in the hub's CI and as `catalog:<id>` drift on the hosts that
  run the hub (rootiest-hub#138, #242; catalog.md, "The status page's catalog"), which this would build on.
- **Generating Caddy, DNS or Pocket ID facts.** Hermes does not read those systems. `hermes dns plan` already compares DNS records to the
  manifest's `dns` section, for the names Hermes moves.
- **Write endpoints for the skills.**

## Order

M6a, then M6b and M6c side by side, then M6d. Each slice is one PR in hermes and, from M6b on, one in rootiest-ai-private.
M6a changes nothing on the hosts: it runs on the workstation and only reads. No deploy is needed until M6c adds `ha-tailnet` to the
manifest.
