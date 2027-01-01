# Messages on the status page

`hermes status` writes on the **Recent events** list of the status page (rootiest-hub): an outage you already know about, planned work, anything people reading the page should hear. It can send the same words as a [notification](notify.md), or send only the notification. The page stores and shows them; what it accepts, and who reads what, is in [rootiest-hub docs/README.md](https://git.rootiest.dev/rootiest/rootiest-hub/src/branch/main/docs/README.md#messages-on-the-recent-events-list).

```
hermes status post --to public --severity critical "Photos is down, we are on it"
hermes status post --to signed-in "Maintenance tonight at 22:00"
hermes status post --to vip,family --severity notice "Back in an hour"
hermes status post --to public --severity notice --until 3h "Servers restarting one at a time tonight"
hermes status post --to public --severity warn --notify yes "Photos is slow tonight"
hermes status post --to none --notify yes "Only for my phone"
hermes status list [--json]
hermes status delete <id>
hermes status sync
```

- **`--to` is required**, so nothing is ever public by accident: `public`, `signed-in`, groups separated by commas, or `none` (also `nobody`) for no page at all. A group must be one the page's catalog names; a page that refuses one lists the ones it knows. Staff see every message.
- **`--severity`** is `info` (the default), `notice`, `warn` or `critical`, the same ladder as [notifications](notify.md). On the page it changes how the line looks; with `--notify yes` it also picks the route and the priority.
- **`--until`** makes the message withdraw itself: a duration from now (`90m`, `3h`, `2d`) or an RFC 3339 time (`2026-11-18T22:00:00Z`), after now and at most 90 days on. See [Messages that withdraw themselves](#messages-that-withdraw-themselves). Not with `--to none`, which leaves nothing to withdraw.
- **`--notify`** is `yes` or `no` (also `true`/`false`, `on`/`off`, `1`/`0`), `no` by default. It is always given a value, and it stands apart from `--to`, as the table shows.
- **Flags come before the text.** A flag after it is refused, so it cannot be published as part of the message.

## Notifications

| `--to` | `--notify` | Recent events | Notification |
|---|---|---|---|
| an audience | `no`, or left out | yes | no |
| an audience | `yes` | yes | yes |
| `none` | `yes` | no | yes |
| `none` | `no`, or left out | refused: it would go nowhere | |

A notification goes where every other one does: the routes of the manifest, to the owner's channels. It is the same whoever `--to` names.

A post with `--notify yes` also asks the pages to wake the Android apps, so they refresh at once instead of at their next check. That carries no text: each app fetches only what its viewer may see. `--to none` wakes nothing, since there is nothing new to fetch, and `sync` never wakes anyone. The app lists the messages its viewer may read, and posts a phone notification for one posted with `--notify yes`, so a plain post appears there without buzzing anyone. That notification follows `--to`: **`--to public --notify yes` reaches every phone with the app**.

The pages must be a version that takes `wake` before this version of Hermes posts with `--notify yes`, or they refuse the post.

The post comes first. A message every page refuses is not notified, and the answer says so. One that reaches only some pages is notified, and `sync` catches up the rest without sending it again.

A message can also carry a title and a link to open. `hermes status post` sets neither; `hermes status list --json` has them as `title` and `link`, and `sync` copies both. The pages
must be a version that takes them: an older page refuses the message with `unknown field "title"`. A message without them sends neither, and works with either.

Hermes's own notifications can take this way too: a notifier of `kind: app` posts them on the pages for the groups it names, with a title, sometimes a link, and an end
([notify.md](notify.md#the-status-app)). They are messages like any other: listed, synced, and withdrawn with `delete`.

A notification alone leaves no message behind: it has no id, is not in `hermes status list` and cannot be withdrawn. `hermes notify log` on the host that sent it records it.

**Who sends it.** A host sends for itself, like `hermes notify`. A device, which holds no notifier credentials, asks a host: `POST /v1/status/notify` on each of `status_page.hosts`, the next only when one could not take it. The same token that posts on the page lets it, so there is nothing new to set up. The exit status is 1 when a notification could not be sent, held by a maintenance window or rate limited, and 0 when it was queued for retry; a machine that cannot send one posts nothing either. Below `critical`, a notification sent during a [maintenance window](maintenance.md) is held like any other.

## Both pages

The page runs on Heracles and Atlas, and each keeps its own database, so every command goes to both and says which did it. It exits 1 if either did not.

A message's id and time are made once, by the command, so both pages hold the same message. If one page missed something, it is said by name: `hermes status sync`, once that page is back, copies what it lacks and finishes any withdrawal it missed. It changes nothing unless it can read every page, since a page that does not answer cannot be told from one without the message. `hermes status list` marks what the pages disagree about.

`delete` withdraws a message: it leaves every list and its text is erased, and posting the same id again does not bring it back.

## Messages that withdraw themselves

A message posted with `--until` is sent to the pages with that time, and **the pages withdraw it themselves**: at its `until` it leaves the page, `/api/status` and the
feed, and at the page's next check (a minute at most) it is withdrawn exactly as `delete` does it, text erased and the apps woken to drop it. Each page holds the same
time and acts on its own, so this happens on time even if the host that posted it, or every Hermes host, is down then. Nothing else needs to run.

`list` shows `[until ...]` (UTC) on such a message and `--json` has `until`. A message can still be withdrawn early with `delete`. `sync` copies the `until` with the
message; a copy that reaches a page after its `until` is stored already withdrawn there, as on the other pages.

The pages must be a version that takes `until` (rootiest-hub, after #263 of Hermes) before this version of Hermes posts with `--until`: an older page refuses the post
with `unknown field "until"`. A post without `--until` sends no `until`, and works with either.

A [maintenance window](maintenance.md#a-notice-on-the-status-page) can post its own notice, ending with the window, and replace it with a "done" message when the work is
over (`hermes maintenance on 30m --notice ... --to public`, then `hermes maintenance done --complete ...`), or once the host has rebooted and is healthy again
(`--until-reboot`, [the rolling reboot](maintenance.md#a-rolling-reboot)). A host without the token has a host running the page do it.

## The Mattermost command

The same four, typed in Mattermost, for when a terminal is not at hand. The answer is seen only by who typed it.

```
/statuspage post --to public --severity warn Photos is slow tonight
/statuspage post --to public --until 2h Photos is back in two hours
/statuspage post --to none --notify yes Only for my phone
/statuspage list
/statuspage delete <id>
/statuspage sync
/statuspage help
```

Mattermost calls `POST /v1/status/mattermost` on one host's Hermes ([api.md](api.md)). A call is carried out only when it comes from the host the mattermost notifier names as `server`, carries the slash command's token, and is typed by a user that notifier lists. The name recorded with the message is the notifier's name for that user.

## Setting it up

The manifest section is read by Hermes strictly, so **deploy this version of Hermes everywhere before the manifest that has `status_page`**.

1. **The token.** `openssl rand -hex 32`, then `STATUS_MESSAGE_TOKEN=<it>` in `~/docker/hub/.env` on Heracles and Atlas (the same on both), `STATUS_TAILNET_ADDR` already set, and recreate `hub-status` ([rootiest-hub docs/deploy.md](https://git.rootiest.dev/rootiest/rootiest-hub/src/branch/main/docs/deploy.md)).
2. **The manifest.** The [`status_page`](manifest.md#status_page) section.
3. **The secret, wherever `hermes status` will run.** In that machine's `~/.config/hermes/notify-secrets.yaml` (mode 0600), under `notifiers:`, `status-messages: <the token>`. `deploy/notify-secrets.sh --force` rewrites that file from the bash scripts' credentials and would drop it.
4. **On a workstation**, which is a device and not a host, Hermes also needs the manifest: `make deploy` keeps `~/.config/hermes/manifest.yaml` current on the workstation it runs on ([deploy.md](deploy.md)). On another one, copy it there, or pass `--manifest`.

For the Mattermost command as well:

5. **The slash command.** In Mattermost, Integrations, Slash Commands, add one: trigger `statuspage`, request URL `http://<tailnet address of the receiving host>:8421/v1/status/mattermost`, method POST. It shows a token. The receiving host must **not** be the Mattermost host: a call from the container to its own host arrives over the Docker bridge, not the tailnet, and the identity check refuses it (the same limit as buttons, [notify.md](notify.md)). `AllowedUntrustedInternalConnections` must let Mattermost reach the tailnet, which buttons already needed.
6. **The two secrets on the receiving host**, in its notify secrets file: `status-messages` as above and `status-command: <the slash command's token>`. They are read at each use, so Hermes needs no restart.

Mattermost has one URL for the command, so it is as available as the host it names. If that host is down, use `hermes status` from anywhere else that has the secret.
