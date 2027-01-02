# Approving a deploy with a passkey

`make deploy` runs on the workstation with nobody there. It sends the release to the hosts, asks the owner (on the manifest's usual channels, or
[wherever the deploy says](#where-the-owner-is-asked-and-told)), and the hosts install it once a passkey has approved exactly that release (hermes #369).
It uses no SSH and no hardware token at the workstation. The deploy signed with the hardware token (`make deploy TOKEN=1`, [deploy.md](deploy.md)) needs none
of this: not the page, the notification or RootiestID.

## Two signatures

A host takes a release this way only with both:

| Signature | Made by | Algorithm |
|---|---|---|
| The **release key's** | the workstation, before the owner is asked: a key file, `~/.config/hermes/release.key` (mode 0600) | ML-DSA-87 (FIPS 204, the highest level, post-quantum) |
| The **owner's** | a passkey on a security key, used on the approval page: touched, and its PIN checked | ML-DSA-87, through WebAuthn |

Both sign the same statement:

```
hermes-release-v1
id <32 hex, random>
version <version, or manifest-<12 hex> for the manifest alone>
manifest sha512 <hex>
binary linux/amd64 sha512 <hex>
hosts <host> <host> ...
made <RFC 3339 UTC>
expires <RFC 3339 UTC>
```

There is one `binary` line per platform, and none for a manifest-only deploy. A release signed with the hardware token has no `hosts` and no `expires` line. The passkey signs the statement's SHA-512 as its WebAuthn challenge. The
scripts and the systemd unit that install a release are inside the binary (`deploy/embed.go`), so the signature on the binary covers them too.

Hosts accept no other algorithm for either key, so there is no weaker one to fall back to.

## What a host checks

Each host checks everything itself, with the keys pinned on it and its own clock. Whoever carries the approval can change nothing in it.

1. The caller is a device the manifest names in `release.from`, at that device's tailnet address. This is only the outer door.
2. The statement is in its one form, a pinned release key signed it, it names this host, and the manifest and the binary match its hashes. Until then no
   file is taken.
3. The passkey is a pinned one made for `release.site`, and it signed **this** statement's challenge, on `https://<release.site>` (the origin and the
   relying party), not inside another site's frame, touched and with its user verified.
4. The approval arrived before `expires`, at most 15 minutes after `made` (a deploy asks for 10). The page stops taking one 20 seconds earlier, so that it
   still reaches every host. A Home Assistant OS host is the exception: a courier brings it the release later.
5. The release is newer than the one in use, and newer than the last one approved there. That one is written to
   `~/.local/share/hermes/approved-release.json` before anything else happens, so an approval is used once, even one whose install then failed.
6. The install starts within 30 minutes of the approval. The keys and hashes are checked once more just before it.

Nothing from the release runs before all of that. The install itself is the usual one ([deploy.md](deploy.md#what-the-installer-does-on-a-host)), with its
health check and rollback. It runs in a systemd unit of its own, because it restarts Hermes.

The installed manifest's `.sig` is the statement with both signatures, and the daemon checks it at every start. The expiry no longer counts by then.

## A deploy, step by step

1. `make deploy` builds and checks as usual, then sends the release to every host at once. A host that refuses it (nothing pinned, an older
   Hermes, a manifest it cannot read) ends the deploy before anybody is asked. So does a canary that does not answer. Another host that does not answer is
   left out, and the page says so.
2. The owner gets a notification with a link, on each of the deploy's [channels](#where-the-owner-is-asked-and-told). The page shows where the release
   comes from, the hosts, the commits they do not run yet, the changes to the manifest, the time left and a digest.
3. **Compare the digest** with the one the deploy printed when you can see its output, and read the page. Then approve with the key, or reject. Approving
   works in Chrome and in Firefox; only [making a passkey](#setting-it-up) needs Chrome.
4. The hosts install it one after another, the canary first and alone. If the canary fails, no other host is touched. Another host that fails does not
   stop the rest. One whose install was started but not seen to end is reported as still installing.
5. A second notification says how it ended, once for the whole deploy, on the channels the request went out on:
   - **Done** comes when every host has the release. With a Home Assistant OS host in the deploy that is when a courier has passed it on, a few minutes
     after the deploy itself ends; the deploy says so in its output.
   - **Did not finish** comes at once, whatever failed: a host that refuses the approval, the canary, another host, or the Home Assistant OS host at the
     end. A courier does not report it a second time that it waits for a deploy that failed.

   If a notifier is down it is
   kept and sent later, like any other message ([notify.md](notify.md)). The request itself is sent at once or not at all, and the deploy prints the link
   too.

A deploy that is rejected, expires or is interrupted (Ctrl-C, a closed terminal, a signal to `make`) before the canary starts leaves every host as it was. An approval is tried once: a host that was
left out or failed needs a new deploy. `DRY=1`, `HOSTS=`, `CANARY=`, `MANIFEST_ONLY=1`, `MANIFEST=` and `LOCAL=1` work as they do with `TOKEN=1`, and
the page says so when what ships is not `origin/main`.

A Home Assistant OS host (Talos) serves no API and cannot replace itself. It gets the same release a little later from another host, a **courier**
(`release.couriers`), once every other host runs it, and checks both signatures itself
([haos.md](haos.md#passed-on-by-a-courier)). The deploy names it on the page and at its end, but does not wait for it: the courier sends the notification that all is done. A deploy to only some of the servers (`HOSTS=`)
reports its own end, because the Home Assistant OS host waits for the others. Without a courier it is skipped, with a note:
`make deploy TOKEN=1 HOSTS=talos` deploys it.

## Where the owner is asked, and told

The manifest names the channels a deploy can use (`release.channels`, [manifest.md](manifest.md#release)), each with the notification route it is sent by,
and the ones it uses when it is told nothing (`release.notify`). `NOTIFY=` picks others for one deploy:

```sh
make deploy                        # release.notify, such as the status app
make deploy NOTIFY=ntfy            # this one only
make deploy NOTIFY="email app"     # these (commas work too)
make deploy NOTIFY=all             # every channel of the manifest
```

A name the manifest does not have is refused before anything is sent, and `NOTIFY=` with `TOKEN=1` is a mistake the deploy stops at. `DRY=1` prints
the channels it would use.

- The page's host sends on every channel at once, each by its own route. One that takes it is enough. The other page host is asked only for the channels
  that did not take it, so nobody is told twice, and the request is on every page host in any case.
- The deploy says what became of it: `deploy: asked by: email, app`, and `deploy: not by app: <page host>: <why>` for one that did not. When none took it,
  open the link the deploy prints. For the app this means that the status page has the message, not that the phone has shown it.
- **How it ended goes to the channels the request went out on** (`deploy: told by: email, app`), also in a maintenance window. One that the new manifest no
  longer has is left out. When none is left, or no channel took the request, it goes to `release.notify`. A result that waits to be sent again counts as
  taken.
- Once the request is approved, rejected or withdrawn, the message is taken back from the status page, and with it the app's notification. When nobody
  answers it goes by itself when the request expires. An email or a push message stays: its link then leads to a page that says how it ended, or that there
  is no such request. How the deploy ended stays in the app for 6 hours.

Without `release.channels` both messages go by severity, the request at `warn` and the result at `notice`, as one message each, and a maintenance window
holds the result.

**What a notification gives away.** The request names the version, the hosts, the digest and the time it expires, and carries the link. The result names
the hosts and what failed on them. Neither carries anything that approves a release, so an unencrypted email is good enough. The link has the page's random
name in it: whoever reads the message and gets past the login in front of the page can see the commits and the manifest's changes there, and can reject the
deploy. Approving it takes the passkey.

A workstation and page hosts of different versions work together. A page host from before channels sends by severity whatever it is asked, and the deploy
says so: a deploy that brings the first channels to the hosts still asks the old way. A channel that the shipped manifest adds can be named (`NOTIFY=`)
from the next deploy on: the page hosts know the channels of the manifest they run, and refuse another one before anything is sent.

## What it protects against, and what it does not

It holds against:

- someone who has the release key, the workstation's address or both, without the passkey
- someone who takes over the page's host, the proxy, RootiestID or the notification: they can hide, delay or reject a request, never approve one
- a replayed, changed, late or redirected approval (a late one can reach a Home Assistant OS host: [haos.md](haos.md#passed-on-by-a-courier))
- a quantum computer that breaks the elliptic curves SSH and TLS use

It does not hold against:

- **a compromised workstation.** It can build a bad release and describe it as a good one, and the page shows what it is told. The digest on both ends
  proves that the page and the deploy speak of the same release, not that the release is good. The hardware-token deploy has the same limit.
- **the owner's account on a host.** Whoever has it, over SSH for one, can replace anything there. The same goes for root, and for any account in the docker
  group or with root tools it may run without a password ([security.md](security.md#an-account-for-automation)).
- the order. The statement names the hosts, but that the canary goes first, and alone, is the workstation's doing.
- **the security key's own weaknesses.** RS-Key's chip (RP2350) is not a secure element, so someone who holds the key may be able to extract its secrets,
  and its ML-DSA support is marked experimental.
- WebAuthn's use of SHA-256 inside, which cannot be chosen. It is not considered at risk.

## Setting it up

Every host must run a Hermes that knows these keys **before** they are pinned: an older one refuses the key file and does not start.

1. Make the workstation's release key: `hermes release keygen`. It prints the fingerprint, and writes `~/.config/hermes/release.key.pub`.
2. Add the `release` section to the manifest ([manifest.md](manifest.md#release)), and give the page its name: a DNS record and a reverse proxy route to
   port 8422 of the hosts in `release.hosts`, over HTTPS, behind a login. The proxy must pass the `Host` header on unchanged. Name the channels there too
   (`release.channels` and `release.notify`), or leave them out to be told by severity.
3. Deploy once with the hardware token (`make deploy TOKEN=1`). From then on that deploy signs the whole release with both the token and the release key, with the same touches.
4. Open `https://<release.site>/passkey` in Chrome (Firefox cannot make an ML-DSA-87 passkey yet, though it approves with one), make the passkey, and save
   the line it shows as `~/.config/hermes/passkey-phone.pub` on the workstation.
5. Pin all of them. The list is the whole set:

   ```sh
   make pin OWNER_KEYS="~/.ssh/id_ed25519_sk_<token>.pub ~/.ssh/id_ed25519_sk_<backup>.pub ~/.config/hermes/release.key.pub ~/.config/hermes/passkey-phone.pub"
   ```

6. Try it: `make deploy` and **reject** it, then approve one. An approval that works proves that the pinned passkey is the one on your key.

`owner.keys` holds up to seven owner keys, SSH keys and passkeys together, of which at least one is an SSH key, and up to two release keys. A passkey needs a
release key beside it. `hermes release keys` lists what a host pins.

**Once a release key is pinned, a host takes nothing without its signature**, from the hardware token either.

## Runbooks

**Revoke a passkey** (the key is lost, or you replace it). Deploy with the hardware token first: a host does not start with a release whose approval it can
no longer check, and `make pin` refuses for the same reason. Then `make pin` with the list without that passkey.

**Move the page to another name.** A passkey is bound to `release.site`, so the new name needs a new one.

1. Give the new name its DNS record and proxy route.
2. Change `release.site` in the manifest and deploy with the hardware token.
3. Make a passkey on `https://<the new name>/passkey`.
4. `make pin` with the whole list, the new passkey in place of the old one. Until then no deploy can be approved from a phone.

**Rotate the release key, or when the release key is lost**

1. Keep the old public half (`release.key.pub`, or its line in `~/.config/hermes/owner.keys` on any host).
2. Move the old `release.key` away and make a new one with `hermes release keygen`.
3. `make pin` with **both** public halves, the old and the new, and everything else as before: the installed release still carries the old signature.
4. Deploy with the hardware token, then `make pin` again without the old one. If the old key may be in somebody's hands, do this at once: it cannot install
   anything by itself, but it can put requests in front of you.

**Go back to a Hermes from before this.** Such a Hermes reads neither these keys, nor these signatures, nor the `release` section. All of it with the
hardware token, in this order:

1. Take the `release` section out of the manifest and deploy it, with the Hermes in use.
2. `make pin` with the SSH keys alone.
3. `make deploy TOKEN=1 MANIFEST_ONLY=1 HERMES_RELEASE_KEY=/nonexistent`: the hosts then hold a manifest signed alone, as before, which the older Hermes can read.
4. Deploy the older Hermes from a checkout of it: `make deploy TOKEN=1 LOCAL=1`, or `make deploy LOCAL=1` in a checkout from before `TOKEN=1`.

Moving the `current` link back by hand ([deploy.md](deploy.md#operating-it)) does not work across this: the older Hermes would not start.

## On a host

A release that waits for its approval, or was installed, is in `~/.local/share/hermes/staging/approve-<id>/`: `statement`, `release.sig`, `approved`, `started`
and the installer's `install.log` and `install.rc`. The daemon's log has a line for every approval taken or refused. The unit is
`hermes-install-<id>.service`, in the user's journal.

The code is `internal/release` (the host, the page and the deploy), `internal/trust` (the statement and its signatures) and `cmd/hermes/release.go`.
