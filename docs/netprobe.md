# Connectivity probe

Each host the manifest lists under `netprobe` measures, about once a minute:

- its **public IP**, the address its traffic leaves from, from Cloudflare's `/cdn-cgi/trace`
- **latency and loss** to a few anchors (by default `1.1.1.1:443`, `8.8.8.8:443` and the host's default gateway)
- its **boot time**

Every few hours it also runs a **speed test**. It serves the last result on its heartbeat port at `/net.json` and, with an `mqtt` block, publishes it
retained to a broker together with a presence topic that the broker marks `offline` when the host drops. Issue #335.

## Why

A host that goes dark all at once could be the host, or the whole site's internet. While it is dark there is nothing to ask. Afterwards, the record answers
it:

- **The last known public IP.** With it, the site's router can be checked from outside while the host is dark (only if the router answers ping or a port).
  A residential IP can change, so it has to be recorded, not written down once.
- **The boot time.** A gap in the record with the same boot time on either side means the network dropped while the host stayed up. A new boot time means it
  restarted or lost power.
- **The presence topic.** It turns `offline` within one and a half keepalives (90 s) of the connection dropping. The heartbeat pages show nothing once the
  host is unreachable.
- **Latency, loss and speed over time.** A slow or lossy link shows up before something fails.

## Measuring

| Anchor | Measured as |
|---|---|
| `host:port` | a timed TCP connect. A refused connection counts as an answer: the far end is reachable. No privilege needed |
| an IP address alone | an ICMP echo through an unprivileged ping socket |
| `gateway` | an ICMP echo to the IPv4 default gateway (from `/proc/net/route`, the lowest metric) |

Each anchor gets three attempts, 200 ms apart, 2 s each, all anchors at once. `rtt_ms` is the median of the answers and `loss` the share of attempts that
got none.

ICMP from an unprivileged account works only where `net.ipv4.ping_group_range` includes the account's group. On 2026-12-08 that was Hestia alone; the VPS
hosts had the kernel default `1 0`, so `gateway` reports `ping is not permitted for this account (net.ipv4.ping_group_range)` there. That is not counted
as loss (`sent: 0`). To allow it on a host, run once as root:

```sh
echo 'net.ipv4.ping_group_range = 0 2147483647' | sudo tee /etc/sysctl.d/60-ping-group.conf && sudo sysctl --system
```

The public IP comes from the first source that answers with an `ip=` line, `https://1.1.1.1/cdn-cgi/trace` then `https://1.0.0.1/cdn-cgi/trace` by
default. Over IPv4 literals, so the answer is the IPv4 address.

### Speed test

With `netprobe.speed`, the host downloads 25 MB and uploads 10 MB (by default) from `https://speed.cloudflare.com` (`GET /__down?bytes=N`,
`POST /__up`), every 6 hours by default, the first one a minute after Hermes starts. Each leg stops after 20 s and reports what moved by then.
The download is timed from its first byte, so the connection setup is not counted against the line.

It runs in the probe's own loop, one thing at a time. A measurement that falls due during a speed test waits until it is over, so latency is never sampled
while the test fills the line. The last speed test rides along in every measurement (`speed`, with its own `ts`).

At the defaults that is 140 MB a day per host. The capped plans on the VPS hosts are far above it.

## What is served and published

`GET /net.json` on the heartbeat port (tailnet only, like the other heartbeat pages, [heartbeat.md](heartbeat.md)) answers with the last measurement.
Before the first measurement the body is empty. A host that does not run the probe answers 404.

```json
{
  "host": "heracles",
  "ts": "2026-12-08T21:30:00Z",
  "public_ip": "192.0.2.10",
  "boot_time": "2026-11-18T13:01:34Z",
  "anchors": [
    {"name": "1.1.1.1:443", "method": "tcp", "sent": 3, "received": 3, "loss": 0, "rtt_ms": 15.4},
    {"name": "gateway", "target": "192.0.2.1", "method": "icmp", "sent": 0, "received": 0, "loss": 0,
     "error": "ping is not permitted for this account (net.ipv4.ping_group_range)"}
  ],
  "speed": {"ts": "2026-12-08T18:00:00Z", "down_mbps": 912.4, "up_mbps": 455.1, "down_bytes": 26148864, "up_bytes": 10485760},
  "hermes": "1f697f5"
}
```

`public_ip_error` replaces `public_ip` when no source answered. An anchor's `error` is its last failure. `speed` is absent until the first test. A speed
test that failed has `error`, and keeps the figure of a leg that ran.

With `netprobe.mqtt`, the host keeps one connection to the first of the notifier's brokers that accepts it:

| Topic (retained) | Payload |
|---|---|
| `<prefix>/status` | `online` once connected. `offline` is the connection's will: the broker publishes it when the connection drops without a goodbye (the host, its network or Hermes went away). `stopped` when Hermes stops cleanly (a restart or a deploy, the host up when it did) |
| `<prefix>/net` | each measurement, as `/net.json` serves it |

`<prefix>` is `mqtt.topic` with `{host}` replaced, `rootiest/hosts/{host}` by default. Messages are QoS 1, the keepalive 60 s, and an idle connection
pings every 30 s.

The probe uses the notifier's endpoints, user and secret, with a client id of its own (`hermes-<host>-net`). If it used the notifier's id, each alert's
connection would push the probe's connection off and fire its will. If the connection drops, it reconnects (5 s, doubling to 2 min). On a broker that
is not the first, it tries the first again every 10 minutes. Once back, it clears its retained messages on the other broker, so nothing stale stays there.
Without the secret in the host's notify secrets, the probe still measures and serves `/net.json`, and says why it does not publish in the log.

### Broker setup

Each `hermes-<host>` user may write its own prefix, on every broker of the notifier. Without that the broker refuses the will at CONNECT and the probe
logs `not authorized`. In Mosquitto's ACL file, beside the existing `rootiest/failover/alert` line of each user:

```text
user hermes-heracles
topic write rootiest/failover/alert
topic write rootiest/hosts/heracles/#
```

Readers (the hub, Home Assistant) need `read rootiest/hosts/#`. A bridge that should carry the topics needs them in its `topic` lines.

## Checking it by hand

```sh
hermes probe net            # one measurement now, as the daemon takes it (the manifest's anchors, or the defaults)
hermes probe net --speed    # and a speed test
hermes probe net --json     # as /net.json serves it
curl -s http://<tailnet-ip>:8098/net.json
mosquitto_sub -h <broker> -u <reader> -t 'rootiest/hosts/#' -v
```

`hermes probe net` publishes nothing and needs no manifest: without one it measures the defaults.

## Manifest

```yaml
netprobe:
  hosts: [iolaus, hestia, heracles, prometheus, atlas]
  every: 1m                                  # 30s to 1h
  anchors: ["1.1.1.1:443", "8.8.8.8:443", gateway]
  ip_sources: ["https://1.1.1.1/cdn-cgi/trace", "https://1.0.0.1/cdn-cgi/trace"]
  mqtt: {notifier: ha-mqtt, topic: "rootiest/hosts/{host}"}
  speed: {every: 6h, download_mb: 25, upload_mb: 10}   # url: defaults to https://speed.cloudflare.com
```

All but `hosts` are optional. Field rules: [manifest.md](manifest.md#netprobe).
