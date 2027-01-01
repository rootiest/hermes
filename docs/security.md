# Security: identities, credentials, revocation

Status: per-host credentials for ntfy and MQTT, host identity keys and signed writes are live on every host (2026-10-18); action tokens are signed with host keys (still switched off until M4); the manifest is signed by the owner and checked by every host that pins owner keys.

## The rule

**Every host has credentials of its own, and nothing secret is shared between hosts.** A leaked, stolen or retired host is revoked alone, and the cost of a
rotation is that one host plus a line in the manifest. Of what Hermes itself uses, the one exception is the token of the status page (`status-messages`):
everything that posts there has the same. The manifest holds only addresses, secret *names* and public keys; secret values live on each host in mode-0600
files that never enter git or the deploy.

## What protects what

| Layer | What it gives | What it does not |
|---|---|---|
| Tailscale (WireGuard) | Every byte between hosts is encrypted and authenticated to a node; the API binds only the tailnet address | It names the node, not the program on it that asks; a stolen node key is "that host" |
| Tailscale identity (`whois`, tag, owner) | The API knows which manifest host or device a caller is; unknown callers get 403 | The same: it is the node, not the program |
| **Host key** (this document) | A write from another host must be signed with that host's own ed25519 key. Its file is mode 0600 for the owner's account; root can read it too, and so can any account that can become root ([below](#an-account-for-automation)). The signature is bound to the method, path, body, target host, time and a nonce, so the request cannot be replayed, redirected or altered. Reads of replicas and lent copies are signed the same way, and a host can require it ([below](#signed-reads)) | It does not encrypt (WireGuard does) |
| **Owner signature on the manifest** | A host runs and installs only a manifest the owner signed (a FIDO2 key: a touch per deploy), never one signed before the one it runs. Protects the list of hosts, addresses and keys from a compromised Gitea, CI or working copy, and from an edit on a host | Someone who has the owner's account or root on a host (the docker group counts as root) can replace the binary and the pinned keys there |
| **Release key and passkey** ([passkey-deploys.md](passkey-deploys.md)) | A release is signed whole, binaries included, by the workstation's ML-DSA-87 key as well as by the owner. A passkey (ML-DSA-87) lets the owner approve one from a phone; each host checks both signatures itself, and takes an approval once | A compromised workstation can describe a bad release as a good one |
| **Host key on action tokens** | A button's token is signed by the host that issued it and checked against its manifest keys where it is pressed; nothing is shared, and removing a key voids that host's buttons only | |
| Per-host service credentials | ntfy token, MQTT user, Mattermost webhook per host, each with the least access (write one topic); a Gitea token per host for the read-only `hermes` user, which can read only the repositories it is added to ([icons.md](icons.md#gitea-token)) | |

## An account for automation

An account for scripts or other automation often needs Docker, `systemctl` or the package manager. One that is in the docker group, or may run `systemctl` or a
package manager through sudo without a password, can become root on its host: count it as root.

- **What it can do there:** read the host key and every other secret, replace the binary and the pinned keys, run any Hermes command, and change the journal.
- **What still holds:** it cannot sign a release, since neither the owner's keys nor the release key belongs on a host. Every other host still checks each
  release and each signed write itself. With a host key it can ask of the others what that one host may, and no more, and the key is replaced with a line in
  the manifest ([Runbooks](#runbooks)). If the same account exists on every host, the signatures protect the transport and the repository, not the hosts from
  that account.
- **Who ran what:** `journalctl -t sudo --since today` shows the account, the folder and the command of each sudo. What is done through Docker is not in it, and
  root can erase it, so it is a help, not proof.

## Who made the commits

A deploy ships `origin/main` of two repositories on Gitea. So `deploy.sh` first checks every commit that is new since the last deploy
([`deploy/verify-commits.sh`](../deploy/verify-commits.sh)): it must carry a good OpenPGP signature of a key in `~/.config/hermes/commit-signers.asc` on the
workstation (a signing subkey counts for its key; an expired or revoked key does not), or be a merge of two parents that adds nothing to them, or touch only
`wkd/` of rootiest-infra, which is not shipped. Gitea signs the merges it makes, but that key proves nothing when Gitea is what was broken into, so a merge is
made again and compared instead. Anything else, a rewritten `main`, a shallow clone or an error of git stops the deploy, and it says which commits and why.
The commit that was checked is the one that is shipped.

- **Turning it on:** `gpg --export --armor <fingerprint> > ~/.config/hermes/commit-signers.asc`. Export it again after a new subkey, a new expiry date or a
  revocation.
- **The first deploy** takes what is on `main` as good; from then on `refs/hermes/verified` in each checkout is the last commit checked. To have the history
  checked instead, set the mark to a commit you trust first: `git update-ref refs/hermes/verified <commit>` (hermes is signed since `4798fff`, rootiest-infra
  from its first commit).
- **Merge with a merge commit.** A squash, a rebase or an edit on Gitea's website makes a commit that Gitea signs, and that does not count. Solve conflicts in
  a signed commit on the branch.
- **What it does not cover:** a checkout pulled by hand before the deploy, whose own `deploy.sh` is then the one that runs, and `-w` and `-m`, which ship
  local files. A stolen signing key passes. A good signature says where a commit was made, not that somebody read it: read what you approve.
- **Replacing the key:** export the old and the new key into the file together, and take the old one out after the last commit it signed was checked. An empty
  file stops every deploy; without the file nothing is checked.

## Host identity keys

- `hermes keys init` makes `~/.config/hermes/host.key` (ed25519, PKCS#8 PEM, mode 0600; it is never replaced) and prints the public half,
  `ed25519:<base64>`, and a fingerprint. `hermes keys show` prints them again.
- The manifest lists it: `hosts.<h>.keys: ["ed25519:..."]` (at most two, for a rotation; a key listed for two hosts is refused).
- **Signed writes.** When a host asks another to do something (today: relaying a notification through `POST /v1/notify`) it sends
  `Hermes-Signature: host=<signer>; created=<unix>; nonce=<32 hex>; sig=<base64>` over
  `hermes-request-v1`, method, **target host**, path and query, created, nonce, SHA-256 of the body and the signer, one per line.
- **The receiver checks**, in order: the header is well formed; the signer is the host the Tailscale identity says sent it; the time is within 5 minutes of
  its clock; the signature verifies with one of the signer's manifest keys; the nonce is new (nonces are kept until they could no longer pass the time check).
  A refused request never uses up a nonce. Nonces that can be forgotten are cleared every 30 seconds, not on each request, so a check costs the same however
  many were received lately.
- **Roll-out.** A host with keys in the manifest **must** sign; one with none is let through unsigned and logged once. So keys go out a host at a time and the
  check is on for a host the moment its key is listed. A daemon whose key the manifest does not list (or that lists keys but has no key file) says so in its
  log: the other hosts will refuse it.

### Signed reads

A host's Hermes signs every read of a replica (`GET /v1/replica/<service>...`) and of a lent copy (`GET /v1/lend/...`) with its host key, a new signature
for each request. The host that serves them checks the signature after the usual access rule (only the hosts the manifest names for that service or window):

- **`require_signed_reads` off (the default):** every read the access rule allows is served, and a signature is only checked and noted. The log says once
  `api: replica reads from <host> are signed`, and at most once an hour for each host `api: served N replica read(s) from <host> without a good signature`,
  with the last path and the reason. So hosts can be deployed in any order: an older Hermes sends no signature and ignores one it is sent.
- **`hosts.<h>.require_signed_reads: true`:** that host answers `401` to a read that is not signed by the host that sent it, and logs it at the same rate
  (`api: refused N replica read(s) ...`). `hermes manifest check` refuses the switch while a host that copies from this one has no key.

**Turning it on**

1. Deploy a Hermes that signs reads to **every** host, with the switch in no manifest. (A Hermes that does not know the field refuses a manifest that has it.)
2. Wait until each host that serves copies has logged `replica reads from <host> are signed` for every host that copies from it, and has logged no
   `without a good signature` line for a day: `journalctl --user -u hermes | grep 'replica read'`. The count is of reads since the last line, so one line after
   the restart of an older host is expected. A reason other than `the request is not signed` is a key the manifest does not list or a clock that is off.
   Lent copies are read only during a failback or a drill; a host that signs its replica reads signs those with the same key.
3. Set `require_signed_reads: true` on one host that serves copies and deploy the manifest. Check on each host that copies from it that
   `hermes replicate report` shows new runs without errors, then do the next host. Set it on a failover group's backups as well as its home: a backup lends the home
   its data back.
4. To go back, remove the line and deploy the manifest.

With the switch on, a key is rotated as always ([Runbooks](#runbooks)): every host has the next key in its manifest before the host uses it.

## The signed manifest

- **Signing.** `make deploy` has the owner approve the whole release with a passkey ([passkey-deploys.md](passkey-deploys.md)).
  `make deploy TOKEN=1` signs once per deploy at the workstation instead, with `SIGN_KEY=~/.ssh/id_ed25519_sk_<token>`, `$HERMES_SIGN_KEY`, or else a key it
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

What a host can do rests on four things: its machine on the tailnet, its entry in the manifest, its own signed manifest (it keeps acting on that by itself), and
the credentials on its disk. End all four. The order depends on who has the host.

*Lost, or in someone else's hands: first what works at once.*

1. Tailscale: remove the machine in the admin console. Do not only take a tag away: with a tag of `access.device_tags` left it would count as one of your devices.
   If the tailnet is locked and this host may sign nodes, take its key out of the lock too (`tailscale lock remove <key>` on another signing node).
2. DNS: revoke its DNS token, if it has one.
3. If it is the home of a failover group: the group's decider asks you and promotes the backup once the tailnet does not reach the home **and** nothing answers
   at its public address ([failover.md](rollout/failover.md)). No command does it by hand. So if the host still answers there, switch it off at its provider. If
   it is a decider, look that the group still has one.
4. The manifest: remove the host and deploy. If it must stay for now (`hermes manifest check` refuses, or it will come back), replace its key instead:
   `hermes keys init --key <a new file>`, put the public key in its `keys`, delete the file, deploy. Do not only remove `keys`.
5. Every credential in the list below.

*Retired, and still yours: first what the others depend on.*

1. Move what it does (services, failover group, witness) and check the copies.
2. See that no failover request is open: taking its key out voids the buttons it signed, also those it passed on for another host.
3. The manifest: remove the host and deploy.
4. On the host: stop Hermes and disable it, then stop the containers. It no longer gets deploys, so until then it runs its tasks and sends alerts from its last
   manifest.
5. Every credential in the list below.
6. Erase its disk while you can still log in, then remove the machine from Tailscale, then end the contract.

*Credentials a host can hold.* The manifest names most of them. The values are on the host, most of them in `~/.config/hermes/`.

| Credential | Shared? | Revoke it |
|---|---|---|
| `host.key` | no | it goes out of the manifest with the host, or is replaced there, as above |
| ntfy tokens (`hermes-<host>`, `scripts-<host>`) | no | `ntfy token list hermes`, then `ntfy token remove hermes <token>`, in ntfy's container on its home |
| MQTT user `hermes-<host>` | no | on **every** broker in `notifiers`: its line in the password file and its block in the ACL, then a reload |
| Mattermost bot token or webhook | no | the bot's tokens, or the webhooks, in Mattermost |
| app passwords for mail (to send it, to read the providers' mailbox), key of an outside mail service | no | at the mail server, at the service |
| `status-messages` | **yes**, every host and device that posts | a new token on the page's hosts and everywhere else that has it ([status-messages.md](status-messages.md#setting-it-up)) |
| `status-command` | no | a new token of the slash command in Mattermost |
| `gitea-token` | no | the applications of the `hermes` user in Gitea |
| `cloudflare-dns-token`, `cloudflare-token` | no | the Cloudflare dashboard. Also take its address out of the address filters of other tokens |
| `courier.key` | no | its line in the SSH add-on of the host it carries to, and its name in `release.couriers` ([haos.md](haos.md#passed-on-by-a-courier)) |
| `ha-token` | no | the user's tokens in Home Assistant |
| backup keys | no | the storage key, at the provider. The password of its repository only if others share it |
| what its services held (`.env` files) | look | each service's own secrets, when the same file now runs elsewhere |
| SSH: its host key, private keys of people and jobs on it | look | their lines in the other hosts' `authorized_keys`; a `@revoked` line for a host certificate that has leaked |

`owner.keys` and `release.key.pub` are public keys: nothing to revoke. When you cannot tell whose a token is, revoke it too: a new one takes a minute.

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
2. On the host: `mv ~/.config/hermes/host.key.next ~/.config/hermes/host.key` and restart Hermes (`systemctl --user restart hermes`): a reload gives the new key to the
   notifications only, and what the daemon signs otherwise (its reads of replicas, a decider's requests) keeps the key it started with.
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
