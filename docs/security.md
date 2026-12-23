# Security: identities, credentials, revocation

Status: per-host credentials for ntfy and MQTT, host identity keys and signed writes are live on every host (2026-10-18); action tokens are signed with host keys (still switched off until M4); the manifest is signed by the owner and checked by every host that pins owner keys.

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
| **Owner signature on the manifest** | A host runs and installs only a manifest the owner signed (a FIDO2 key: a touch per deploy), never one signed before the one it runs. Protects the list of hosts, addresses and keys from a compromised Gitea, CI or working copy, and from an edit on a host | Someone who has the owner's account on a host can replace the binary too |
| **Release key and passkey** ([passkey-deploys.md](passkey-deploys.md)) | A release is signed whole, binaries included, by the workstation's ML-DSA-87 key as well as by the owner. A passkey (ML-DSA-87) lets the owner approve one from a phone; each host checks both signatures itself, and takes an approval once | A compromised workstation can describe a bad release as a good one |
| **Host key on action tokens** | A button's token is signed by the host that issued it and checked against its manifest keys where it is pressed; nothing is shared, and removing a key voids that host's buttons only | |
| Per-host service credentials | ntfy token, MQTT user, Mattermost webhook per host, each with the least access (write one topic); a Gitea token per host for the read-only `hermes` user, which can read only the repositories it is added to ([icons.md](icons.md#gitea-token)) | |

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

## The signed manifest

- **Signing.** `make deploy` signs the manifest once per deploy, with `SIGN_KEY=~/.ssh/id_ed25519_sk_<token>`, `$HERMES_SIGN_KEY`, or else a key it
  finds among the ones the canary pins ([deploy.md](deploy.md)). It uses `hermes manifest sign`, which runs `ssh-keygen -Y sign -n hermes-manifest`: a FIDO2 key asks for one touch and its private key never leaves the token. The signature file is
  `manifest.yaml.sig` beside the manifest on each host:

  ```
  hermes-manifest-v1
  sha256 <hex of the manifest's bytes>
  signed <RFC 3339 UTC>
  -----BEGIN SSH SIGNATURE-----
  ...
  ```

  The SSH signature covers the first three lines. `hermes manifest sign` checks the new signature with the key's `.pub` before it writes it.
- **Pinning.** Each host lists the owner's public keys in `~/.config/hermes/owner.keys`: one authorized_keys line each (`sk-ssh-ed25519@openssh.com` or
  `ssh-ed25519`, no options), 1 to 7 (a token and its backups), not writable by group or others. They are **pinned by hand, once, and never come with a deploy
  or the manifest**: something that could replace them could sign for itself. The file also takes passkeys (`passkey-mldsa87`, counted with the owner
  keys) and up to two release keys (`release-mldsa87`); at least one key is an SSH key, so a deploy from the workstation always stays possible.
- **With a release key pinned** the signature must be a release's (`hermes-release-v1`), signed by the release key and by the owner, with an SSH key or a passkey. The
  form above is refused then. [passkey-deploys.md](passkey-deploys.md) has the statement, the checks and how to pin, use and revoke these keys.
- **Checks.** With owner keys pinned, every command that acts on the manifest (the daemon, `hermes job`/tasks, `notify`, `replicate`, `icons`, `catalog`)
  refuses one without a valid signature of exactly the bytes it reads: so the daemon does not start with a manifest edited on the host. The installer runs
  `hermes manifest verify --current` before it changes anything, which also refuses a manifest **signed before the one in use** (an old manifest that
  still lists a revoked key cannot be replayed) and one signed more than an hour in the future. A FIDO2 signature counts only if the token was touched. The
  manifest and its signature are installed, backed up and rolled back together; an installer rollback restores the pair it replaced.
- **Roll-out.** A host with no `owner.keys` checks nothing and says so in its log (`manifest signatures are not checked`) and in the installer's output.
  `hermes manifest check` and `hosts` (used on the workstation to validate a candidate) never check signatures.
- **A manifest-only deploy** (`make deploy MANIFEST_ONLY=1`, [deploy.md](deploy.md#a-manifest-only-deploy)) changes none of this: it signs once,
  and each host's installer runs the same `manifest check` (with the release that host runs) and `manifest verify --current` before it changes
  anything, and installs, backs up and rolls back the pair together. It restarts the daemon rather than reloading it, so the daemon's own signature
  check at start applies too: `SIGHUP` never reads the manifest.
- **Rolling back to an older manifest** on purpose: check it out and deploy it; the deploy signs it afresh.

## Runbooks

**Revoke a host** (it is lost, leaked or retired)

1. Hermes: remove its `keys` from the manifest and deploy. From then on every other host refuses what it signs, requests and buttons alike. (Removing the host from the manifest also
   removes it from the Tailscale allowlist.)
2. ntfy: `docker exec ntfy ntfy token list hermes`, then `docker exec ntfy ntfy token remove hermes <token>` for `hermes-<host>` (and
   `scripts-<host>` if it has one). Runs on Heracles; Atlas's copy follows with the user.db sync.
3. MQTT: on Hestia remove the `hermes-<host>` line from `/etc/mosquitto/passwd` and its two lines from `/etc/mosquitto/acl.failover`, then
   `sudo systemctl reload mosquitto`.
4. Tailscale: remove the node in the admin console.

None of this touches the other hosts.

**Pin the owner keys on a host** (once; again only to change them)

```sh
make deploy SIGN_KEY=~/.ssh/id_ed25519_sk_<token> MANIFEST=...       # first: a signed manifest on every host (one touch)
make pin OWNER_KEYS="~/.ssh/id_ed25519_sk_<token>.pub ~/.ssh/id_ed25519_sk_<backup>.pub" MANIFEST=...   # DRY=1 checks only; HOSTS=... for some
```

`deploy/pin-owner-keys.sh` goes host by host, canary first, and stops at the first failure. On each host it checks that the installed manifest verifies with
the keys (so the daemon will start), pins them (mode 0644; the file is the whole set, so dropping a key means pinning the others), restarts Hermes, waits
for `/healthz` and shows the daemon's `the manifest is signed by` line. If Hermes does not come back it puts the previous owner keys (or none) back.

**A lost or retired owner token**: remove its line from every host's `owner.keys` (by hand, as above) and deploy, signed with the other token. Add the
replacement token's line the same way.

**Pin, revoke or rotate a passkey or the release key**: [passkey-deploys.md](passkey-deploys.md#setting-it-up) and its runbooks.

**Rotate a host's Hermes key**

1. On the host: `hermes keys init --key ~/.config/hermes/host.key.next` and add the printed key to its `keys` (two are allowed). Deploy.
2. On the host: `mv ~/.config/hermes/host.key.next ~/.config/hermes/host.key` and reload Hermes (`systemctl --user reload hermes`).
3. Remove the old key from the manifest and deploy.

**Rotate a host's service credentials**

- ntfy: make a new token (`ntfy token add --label hermes-<host> hermes`, on Heracles: Atlas's ntfy gets its `user.db` from there), put it in the host's `notify-secrets.yaml` (`ntfy-token`), reload
  Hermes, check with `hermes notify check --send`, then remove the old token.
- MQTT: `deploy/mqtt/mqtt-users.py` for that host, remove the old user's lines on Hestia, `sudo bash mqtt-apply.sh`, put the password in the host's file,
  reload Hermes, check.
- Gitea: as the `hermes` user, make a token named after the host with the `read:repository` scope, write it to the host's
  `~/.config/hermes/gitea-token` (mode 0600; it is read on each request, so no reload), check with `hermes icons refresh` (no `the newest commit of N file(s) is unknown` line),
  then delete the old token in that user's settings.
- **Reload, not restart.** `systemctl --user reload hermes` (SIGHUP) reads the secrets file and the host key again, without dropping the API or the outbox, and
  logs `reload: N notifier secret(s), host key <fingerprint>` (never a value). A file it cannot use (unreadable, mode not 0600, invalid YAML) is logged and
  the credentials it had are kept. The token of an M2 `ntfy_env` is read again too; its URL and topic, the manifest and everything else still need a restart
  (a deploy restarts anyway, a manifest-only one too: [deploy.md](deploy.md#restart-not-reload) says why). `hermes notify check --send` uses the files as they are on disk, so it checks a new credential before the reload as well.

## Planned

- **TLS on the API with pinned host certificates** from the same keys, so it is mutual and does not rely on the tailnet; and with it, perhaps, a narrow
  signed endpoint reachable when the tailnet is not.
- ntfy behind Caddy shows a token's real last-access address only after ntfy has flushed it; Caddy forwards the client address.
