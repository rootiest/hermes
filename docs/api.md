# API and the daemon

`hermes run` is the daemon. It scans Docker and the host every 15 seconds and again, after a two-second quiet period, whenever Docker
reports a container event, and serves the result over HTTP/JSON. Reads come from memory, never from a fresh scan. A scan that fails keeps
the previous view. Design: [design.md](design.md), section 5.

```sh
hermes run [--manifest FILE] [--host NAME] [--docker SOCKET] [--listen ADDR] [--interval 15s]
```

- It listens on **this host's tailnet address** from the manifest, port **8421** (a placeholder, see design.md section 13). If the address
  does not exist yet (at boot, before Tailscale is up) it retries every five seconds while scanning continues.
- `--host` is found from the tailnet address by default. `--listen` overrides the address (tests, local checks).
- `SIGTERM` or `SIGINT` shuts down cleanly.

## Who may call

The listener binds only the tailnet address, so a connection can only arrive over the tailnet, where the source address is authenticated by
the node key. A caller is admitted when its address is that of a **host** or a **device** in the manifest; anything else gets `403`. Only
`/healthz` is open. Tailscale ACL tags (through tailscaled's whois) will add a second layer, and are required before any action endpoint
exists (design.md section 5.4). There are no write endpoints yet.

## Endpoints

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | `200` with version and scan age once a scan has succeeded, `503` before |
| `GET /v1/host` | This host's facts |
| `GET /v1/services` | Compose and declared services on this host. `?all=1` adds lone containers (CI job containers are only ever in the full snapshot) |
| `GET /v1/services/{id}` | One service, `404` if it is not on this host |
| `GET /v1/drift` | Findings from [catalog.md](catalog.md). `?all=1` adds the info-level ones |
| `GET /v1/snapshot` | This host's whole view (snapshot plus drift): what peers fetch |
| `GET /v1/fleet` | Every host in the manifest. This host's view is live; each peer is queried (3 s) and shown with its age. A peer that does not answer shows its **last-known view** with `stale: true` and the error, or no view if it has never answered since this daemon started |
| `GET /v1/events` | Server-sent events: `event: scan` with `{taken_at, services, drift}` after every scan, a keep-alive every 25 s |

Responses are JSON with `Cache-Control: no-store`. Errors are `{"error": "..."}` with the right status code.

## Not yet

Persisting the fleet cache across restarts, the action endpoints (promote, failback, hold, drill, flip, prune), and metrics.
