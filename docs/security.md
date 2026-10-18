# Security: identities, credentials, revocation

Status: per-host credentials for ntfy and MQTT, host identity keys and signed writes are live on every host (2026-10-18); action tokens are signed with host keys (still switched off until M4).

## The rule

**Every host has credentials of its own, and nothing secret is shared between hosts.** A leaked, stolen or retired host is revoked alone, and the cost of a
rotation is that one host plus a line in the manifest. The manifest holds only addresses, secret *names* and public keys; secret values live on each host in
mode-0600 files that never enter git or the deploy.

## What protects what

| Layer | What it gives | What it does not |
|---|---|---|
| Tailscale (WireGuard) | Every byte between hosts is encrypted and authenticated to a node; the API binds only the tailnet address | It trusts everything on a node: a container on the host network, or a stolen node key, is "that host" |
| Tailscale identity (`whois`, tag, owner) | The API knows which manifest host or device a caller is; unknown callers get 403 | The same: it is the node, not the program |
| **Host key** (this document) | A write from another host must be signed with that host's own ed25519 key, which only Hermes can read (mode 0600 in its home). Bound to the method, path, body, target host, time and a nonce, so it cannot be replayed, redirected or altered | It does not encrypt (WireGuard does) |
| **Host key on action tokens** | A button's token is signed by the host that issued it and checked against its manifest keys where it is pressed; nothing is shared, and removing a key voids that host's buttons only | |
| Per-host service credentials | ntfy token, MQTT user, Mattermost webhook per host, each with the least access (write one topic) | |

## Host identity keys

- `hermes keys init` makes `~/.config/hermes/host.key` (ed25519, PKCS#8 PEM, mode 0600; it is never replaced) and prints the public half,
  `ed25519:<base64>`, and a fingerprint. `hermes keys show` prints them again.
- The manifest lists it: `hosts.<h>.keys: ["ed25519:..."]` (at most two, for a rotation; a key listed for two hosts is refused).
- **Signed writes.** When a host asks another to do something (today: relaying a notification through `POST /v1/notify`) it sends
  `Hermes-Signature: host=<signer>; created=<unix>; nonce=<32 hex>; sig=<base64>` over
  `hermes-request-v1`, method, **target host**, path and query, created, nonce, SHA-256 of the body and the signer, one per line.
- **The receiver checks**, in order: the header is well formed; the signer is the host the Tailscale identity says sent it; the time is within 5 minutes of
  its clock; the signature verifies with one of the signer's manifest keys; the nonce is new (nonces are kept until they could no longer pass the time check).
  A refused request never uses up a nonce.
- **Roll-out.** A host with keys in the manifest **must** sign; one with none is let through unsigned and logged once. So keys go out a host at a time and the
  check is on for a host the moment its key is listed. A daemon whose key the manifest does not list (or that lists keys but has no key file) says so in its
  log: the other hosts will refuse it.

## Runbooks

**Revoke a host** (it is lost, leaked or retired)

1. Hermes: remove its `keys` from the manifest and deploy. From then on every other host refuses what it signs, requests and buttons alike. (Removing the host from the manifest also
   removes it from the Tailscale allowlist.)
2. ntfy: `docker exec ntfy ntfy token list racknerd-monitor`, then `docker exec ntfy ntfy token remove racknerd-monitor <token>` for `hermes-<host>` (and
   `scripts-<host>` if it has one). Runs on Heracles; Atlas's copy follows with the user.db sync.
3. MQTT: on Hestia remove the `hermes-<host>` line from `/etc/mosquitto/passwd` and its two lines from `/etc/mosquitto/acl.failover`, then
   `sudo systemctl reload mosquitto`.
4. Tailscale: remove the node in the admin console.

None of this touches the other hosts.

**Rotate a host's Hermes key**

1. On the host: `hermes keys init --key ~/.config/hermes/host.key.next` and add the printed key to its `keys` (two are allowed). Deploy.
2. On the host: `mv ~/.config/hermes/host.key.next ~/.config/hermes/host.key` and reload Hermes (`systemctl --user reload hermes`).
3. Remove the old key from the manifest and deploy.

**Rotate a host's service credentials**

- ntfy: make a new token (`ntfy token add --label hermes-<host> racknerd-monitor`), put it in the host's `notify-secrets.yaml` (`ntfy-token`), reload
  Hermes, check with `hermes notify check --send`, then remove the old token.
- MQTT: `deploy/mqtt/mqtt-users.py` for that host, remove the old user's lines on Hestia, `sudo bash mqtt-apply.sh`, put the password in the host's file,
  reload Hermes, check.
- **Reload, not restart.** `systemctl --user reload hermes` (SIGHUP) reads the secrets file and the host key again, without dropping the API or the outbox, and
  logs `reload: N notifier secret(s), host key <fingerprint>` (never a value). A file it cannot use (unreadable, mode not 0600, invalid YAML) is logged and
  the credentials it had are kept. The token of an M2 `ntfy_env` is read again too; its URL and topic, the manifest and everything else still need a restart
  (a deploy restarts anyway). `hermes notify check --send` uses the files as they are on disk, so it checks a new credential before the reload as well.

## Planned

- **A signed manifest**: the owner signs the manifest with a key of their own and hosts refuse one that does not verify, which protects the list of keys
  itself. (A k-of-n vote among hosts to add or drop a key was considered and is not worth it at five hosts.)
- **TLS on the API with pinned host certificates** from the same keys, so it is mutual and does not rely on the tailnet; and with it, perhaps, a narrow
  signed endpoint reachable when the tailnet is not.
- ntfy behind Caddy shows a token's real last-access address only after ntfy has flushed it; Caddy forwards the client address.
