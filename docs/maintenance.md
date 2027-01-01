# Maintenance windows

A **maintenance window** says "this host is being worked on until T". While it is open, Hermes holds the notifications this host would send below `critical`, and
the bash monitors that read the same file hold their fault alerts. It ends by itself. It is separate from the [kill switch](tasks.md#how-a-task-runs), which stops
tasks from acting; a window changes what is *sent*, never what runs. For one smart home device there are [device windows](devices.md#device-windows).

**Why.** On 2026-10-20 at 20:57 EDT `dockerd` was restarted on Atlas (to turn on `live-restore` and log rotation). The `livesync` container never stopped, but Docker
reports its health as `starting` for up to a minute after a daemon restart, and the LiveSync check, which runs every minute, sent `LiveSync problem on Atlas: container
is starting` and, a minute later, the all-clear. The check was fixed to tolerate a brief `starting` (obsidian-livesync #6); the owner asked for the general answer: a
way to say "I am working on this host" so planned restarts, deploys and reboots do not page anyone.

## Rules

- **Per host.** A window is on one host, in `~/.config/hermes/maintenance`. Atlas in maintenance does not silence Heracles: each node's own monitoring keeps reporting
  that a peer is down, which is the failure the two-node designs exist to catch. A message Heracles sends *about* Atlas is Heracles's, and is sent.
- **Time-boxed.** `on` takes a duration, from 1 minute to 24 hours, and there is no way to open one that does not end. A forgotten window must not blind a host for days.
  `on` again replaces the window (that is how it is extended or shortened), keeping when it started and its reason when the new command gives none; `off` ends it now.
- **Hold, not delay.** A held message is logged with the status `held` and is gone: it is not queued and not replayed when the window ends. A held alert about
  something that is still wrong is raised again by the thing that raises it (the check runs every minute); one about something that fixed itself is exactly the
  noise the window is for.
- **What is not held.** These are sent as usual, window or not:

  | Message | Why it goes through |
  |---|---|
  | severity `critical` | a failover, a full disk, a silent witness: a planned restart must not hide a real one |
  | a message with buttons (`actions`) | it is a question the owner has to answer; holding it would stall a failover decision |
  | a message with a link to open | the request to approve a deploy ([passkey-deploys.md](passkey-deploys.md)): it expires in minutes |
  | a message its sender marks so (`NoHold`) | the end of something the owner is waiting for, such as a deploy they have just approved |
  | a message another host *relayed* here | that host chose to send it and reached this one only because its own channels failed; it is not about this host's work |

- **Fail open.** A missing, expired, empty or unreadable window file is no window. An alert wrongly sent costs a glance; one wrongly held can cost an outage. The
  daemon logs an unreadable file once, not at every send.
- **The window is a file, and the file is the contract.** Hermes and the bash monitors share nothing but its format, so a monitor needs no Hermes binary.

## The file

`~/.config/hermes/maintenance` (beside `tasks.off`), one line:

```
<until> <started> <reason...>
```

`until` and `started` are Unix epoch seconds, the reason is free text on the same line. It is written beside the file and renamed into place, so a reader sees the old
window or the new one, never half a line. An expired file is harmless and is replaced or removed by the next `on` or `off`. From bash:

```sh
until=; { read -r until _ < ~/.config/hermes/maintenance; } 2>/dev/null
[ "${until:-0}" -gt "$(date +%s)" ] && echo "in a window"
```

`hermes maintenance active` does the same and exits 0 in a window, 1 outside one.

## Commands

```sh
hermes maintenance on 30m restarting docker   # hold this host's notifications below critical for 30 minutes (1m to 24h; 30m, 2h, 1d)
hermes maintenance on 30m --notice TEXT --to public [--until-reboot --complete TEXT] reason   # and say so on the status page; see below
hermes maintenance done [--complete TEXT]     # end it now: off, plus withdrawing its notice and posting that the work is done
hermes maintenance status [--json]            # is a window open, until when, since when, why, how many messages it has held, and what is planned
hermes maintenance on 2h --from 22:00 reason  # plan a window that opens by itself; see below
hermes maintenance cancel 3                   # forget planned window #3
hermes maintenance history [-n N] [--json]    # the windows that have ended, and what they held; see below
hermes maintenance off                        # end it now, and print what it held
hermes maintenance active                     # exit 0 in a window, 1 outside one (for scripts)
```

`done` is the same command as `off`; it also takes the status page flags below. `off` is where the owner learns what they missed: it prints the number of messages held and one line per kind (severity, source, title, and `xN` for repeats), newest
first, at most ten kinds; `hermes notify log` has every one. A window that ran out by itself is reported by `status` ("the window ended at ..., it held N") until the
next `on` or `off`. All times are UTC, like the notification log. `--state FILE` points at another state database (the default is the daemon's).

The daemon needs no restart: the engine reads the file at each send, so a window opened or closed with the CLI applies to a daemon that is already running.

## Planning a window

Work that is known ahead, such as a provider's maintenance tonight, needs nobody at a terminal when it begins:

```sh
hermes maintenance on 2h --from "2026-12-31 22:00" --notice "Atlas may restart" --to public provider maintenance
hermes maintenance status       # planned: #1 from 2026-12-31 22:00 UTC for 2h0m0s: provider maintenance; notice for public: Atlas may restart
hermes maintenance cancel 1
```

- **`--from TIME`** is `22:00` (the next one), `"2026-12-31 22:00"` in the host's time zone, or RFC 3339, as for [device windows](devices.md#device-windows), at most 90 days
  ahead. Everything else `on` takes works as usual: the duration counts from the start, a notice is posted when the window opens, and `--until-reboot` waits for a
  reboot after that.
- **Nothing is held before it opens.** Plans are in `~/.config/hermes/maintenance.planned`, a JSON file of Hermes's own. The daemon writes the window file when the time comes
  (up to 15 seconds late), so the bash monitors, the status page and `active` see an ordinary window. A plan does not touch a window that is open now.
- **Two planned windows cannot overlap.** When a window is open as a planned one starts, the planned one takes it over: its reason, its notice and the later of the two
  ends. An update run, which ends its own window when it is done, leaves that one alone.
- **The daemon has to run.** If it was off at the start, it opens the window late, until the planned end. If the end has passed too, the window is not opened, and the history
  says so. A plan file that cannot be read opens nothing, and the log and `status` say so.

## History

`hermes maintenance history` lists the windows that have ended, the newest first: when each began, how long it was open, how it ended (closed by hand, after the reboot, or
its time was up), its reason, and how many messages it held, with a line for each kind. The last 200 are kept, in `~/.config/hermes/maintenance.history`, so they outlast the
notification log, which is pruned after two weeks. The windows Hermes opens itself to update services are left out: there is one every night, and `hermes tasks history` has
those runs.

## A notice on the status page

A window can tell the people who read the [status page](status-messages.md), and say when the work is over, with no one at a terminal to clean up after it:

```sh
hermes maintenance on 30m --notice "Atlas is restarting for updates" --to public kernel update
hermes maintenance done --complete "Atlas is back" --for 3h
```

- **`on --notice TEXT --to AUDIENCE`** posts TEXT on the Recent events list (both pages), for AUDIENCE (`public`, `signed-in` or groups, as `hermes status post`), at `--severity`
  `notice` unless told otherwise, with no phone notification. It is posted with the window's end as its `until`, so **the pages withdraw it by themselves when the window
  ends**, even if this host never comes back. The window is opened first: a notice that fails leaves the window on and exits 1.
- **`on` again** (extending or shortening an open window) moves the notice to the new end: a message's `until` cannot change, so the same words are posted again as a new
  message and the old one withdrawn. `on` with a new `--notice` replaces the old notice. `on` with no `--notice` when no window is open posts nothing.
- **`done`** (or `off`) closes the window, then withdraws the notice. A notice that could not be withdrawn stays recorded, so `done` again tries again (and it still goes at
  the window's end). **`--complete TEXT`** then posts that the work is done, as `info`, to the notice's audience (or `--to`), for `--for` (default 3h, at most 7 days),
  after which it too withdraws itself. A window with no notice touches no page.
- **`status`** names the notice (`--json`: `notice`). It is kept in `~/.config/hermes/maintenance.notice`, a small JSON file beside the window; the window file itself is
  unchanged, so the bash monitors read it as before.
- **Exit status** of `on` and `done` is 1 when a page missed something (`hermes status sync` catches it up) or nothing could be posted; the window itself is always opened or
  closed first. A flag that the command does not take (`--complete` on `on`), `--notice` without `--to` or the other way round, and `--for` without `--complete` exit 2 and
  do nothing.

**Who posts it.** A machine with the status page's token in its notify secrets (`status-messages`, [status-messages.md](status-messages.md#setting-it-up)) writes on the pages
itself. A host without it asks a host running the page, `POST /v1/status/relay` ([api.md](api.md)), signed with its [host key](security.md), the first of
`status_page.hosts` that answers. That host posts with its own token, and lets a host post or withdraw only **its own** notices: the id starts with the host's name
(`atlas-1f2e...`), every relayed notice must withdraw itself within 7 days, and it is recorded as by that host and wakes no app. So the token stays on the hosts running the
page. A host running the page takes these only if it is a version that has the endpoint, and a host asks only those of `status_page.hosts`.

## Closing after a reboot

A reboot does not need anyone to come back and say it is over:

```sh
hermes maintenance on 30m --until-reboot --notice "Atlas is restarting for updates" --to public --complete "Atlas is back" --for 3h kernel update
sudo systemctl reboot
```

- **`--until-reboot`** records this boot's id (`/proc/sys/kernel/random/boot_id`) in `~/.config/hermes/maintenance.reboot`, beside the window. `--complete` and `--for` given
  to `on` are kept there too, for when it closes; with `--until-reboot` they need `--to` (the notice's audience, when there is one).
- **When the daemon starts** on a different boot with the window still open, it waits **2 minutes** (for Docker to start what it restarts, which `/problems` does not yet
  miss), then checks the host's own **`/problems`** every 30 seconds ([heartbeat.md](heartbeat.md)): the same page the status page reads, so "healthy" means what the
  witness would see. A host with component checks (**`/checks`**) also waits until none of them has been `down` or `unknown` for **2 minutes**: Home Assistant's devices are
  `unknown` for its first 5 minutes, and the status page, which keeps their last state until then, needs three reads to believe that they are back. A window that closed
  sooner would release the alert the page held. Once `/problems` is empty on **two checks in a row** and the checks are up, the daemon does what `hermes maintenance done` does: closes the window, says in its log what it held,
  withdraws the notice and posts the completion. A host with no heartbeat pages waits the 2 minutes alone.
- **A host that is not healthy** keeps its window until the window's own end, and then alerts as usual about whatever is still wrong. Its notice leaves the page at that
  end too, and no completion is posted: "back" would not be true.
- **A daemon that restarts on the same boot** (a deploy, `systemctl --user restart hermes`) does nothing: the host was not rebooted.
- **By hand** it still works as before: `done` closes the window early (and the daemon stops waiting), `on` again extends it and keeps `--until-reboot`, and `on` with no
  window open starts a new one without it. `status` says whether it closes itself and whether the host has rebooted since (`--json`: `until_reboot`).
- **A host that stops uncleanly** in its window (a reset, a forced reboot) sends no message about it ([heartbeat.md](heartbeat.md#after-an-unclean-stop)), with or without
  `--until-reboot`. A window that Hermes opens itself to update services does not silence it.
- The daemon needs the boot id to be readable; `on --until-reboot` on a machine where it is not exits 1 and opens nothing.

### A rolling reboot

The work of 2026-11-18, five hosts one at a time, as one line per host and nothing to clean up afterwards:

```sh
ssh atlas 'hermes maintenance on 30m --until-reboot --notice "Atlas is restarting for updates; some services may be slow" --to public --complete "Atlas is back" --for 3h kernel update && sudo systemctl reboot'
ssh atlas 'hermes maintenance status'   # once it answers: wait for "maintenance: off" before the next host
```

`hermes` is on the hosts' `PATH`, interactive or not, through the `~/.local/bin/hermes` link each install makes ([deploy.md](deploy.md)). Scripts and
jobs still name the release, `~/.local/share/hermes/current/hermes`, so they do not depend on a shell's `PATH`.

1. `on` opens the window (this host's alerts below `critical` are held) and posts the notice on both pages, ending with the window.
2. The host reboots. Hermes starts with it (a user unit with linger), sees the new boot, waits for its checks, and closes the window: the notice is withdrawn and "Atlas is
   back" is posted for 3 hours, after which the pages withdraw it by themselves.
3. If it does not come back healthy within the 30 minutes, the window ends, the notice leaves the page, and the alerts about what is still wrong go out as for any fault.

Each host does this for itself, so the next host's line can follow as soon as `status` says `off`. A host without the status page's token has Heracles or Atlas post for it
(see above), so the same line works on every host.

## What a held message looks like

In `hermes notify log` the message is there with the status `held` and the reason in its error column (`maintenance until 13:00 UTC: docker restart`).
`hermes notify` prints `notification 7: held (route <name>): maintenance until ...` and exits 0, like a duplicate or a rate-limited message. Held messages are checked
before the dedupe and the rate limit, which count only what was sent, so the first message after the window is never mistaken for a repeat of one that was held.
They are pruned with the rest of the log after 14 days.

## The bash monitors

A monitor that sends its own alerts reads the file itself. The pattern, from `livesync-check.sh` (obsidian-livesync):

- **A new fault inside a window is held:** logged `held (maintenance)`, not sent, and its "last alerted" stamp is *not* written. The fault is still recorded, so a fault
  that is still there when the window ends is a fault that has never been announced, and alerts on the next run.
- **An all-clear follows what was announced.** A fault that was alerted before the window still gets its all-clear, inside the window too; otherwise the owner would be left
  with an open alert. A fault that cleared inside the window was never announced, and gets none.
- **Held only below priority 5**, and never the `--test` alert.

The other bash alert paths (the failover watchers, `standby/alert.sh`, the snapshot and pull scripts of rootiest-hub) are not changed yet; see the slices.

## Slices

Built one pull request at a time, each useful alone.

| Slice | What | State |
|---|---|---|
| **Ma** | The window file (`internal/maintenance`), `hermes maintenance on\|off\|status\|active`, the engine's hold and the `held` status, what `off` prints | built (2026-10-21) |
| **Mb** | The LiveSync check reads the file (obsidian-livesync), and `tests/test-monitor-maintenance.sh` | built (2026-10-21); not deployed to Atlas and Heracles until its pull request is merged |
| **Mc** | The end of a window announced: the daemon notices an expired window and sends one `notice` with what it held, so a window that ran out is not silent | planned |
| **Md** | A heartbeat page, `/maintenance`, so the status page on the witness can show a host as in maintenance and hold its own alerts about it (rootiest-hub). It also lists the drills a host decides and the plans they run ([heartbeat.md](heartbeat.md#what-maintenance-reports)) | built (2026-10-23); the status page reads it since rootiest-hub #101 |
| **Me** | The other bash alert paths use the same gate until they move to `hermes notify` ([notify.md](notify.md), Slices) | planned |
| **Mf** | `make deploy` opens a short window on the host it is installing on | planned; to be decided, because a deploy that fails inside its own window hides that failure |
| **Mg** | A notice on the status page that ends with the window, `done` with a completion that withdraws itself, and `POST /v1/status/relay` for hosts without the token (#263) | built (2026-11-18) |
| **Mh** | `on --until-reboot`: the daemon closes the window by itself once the host has rebooted and its checks pass (#263) | built (2026-11-18) |

### Ma: what to know

- **The package** `internal/maintenance` has no dependencies on the rest of Hermes: `Read(path, now)`, `Open(path, now, d, reason)`, `Close(path)`, `ParseDuration`, and the
  limits `Min` (1 minute) and `Max` (24 hours). `Read` returns a `State` with `Active` and `Expired`; the end of the window is outside it (a window until 13:00 is over at 13:00).
- **The engine** has one new field, `Engine.Maintenance func(now) maintenance.State`, nil meaning never. Both places an engine is made (the CLI and the daemon) set it
  with `useMaintenance`, which reads the default file at each send. The decision is `heldByMaintenance`, in `Send` after the origin check and before dedupe: not for a
  relayed message, a message with actions or a link, one marked `NoHold`, or severity `critical`.
- **No schema change.** `held` is a new value of the existing `status` column, which has no constraint, so `state.db` stays at its schema version and an older binary reading a
  newer database sees an unknown status and shows it as it is. `DB.HeldSince(since)` lists the held messages for `off` and `status`.
- **`off` counts from the window's start**, not from the last 24 hours, so a message held by an earlier window is not reported as this one's. A host with no state database
  held nothing and says `held: 0`.
- **Exit statuses.** `on` and `off` exit 0; a duration that is missing, malformed, under a minute or over 24 hours exits 2 and opens nothing. `active` exits 0 or 1 only.
- **A relay is not held.** The window belongs to the host it is on. Atlas in maintenance still takes and sends a message Heracles relays to it, because Heracles asked for it
  after its own channels failed.

### Mb: what to know

- **Nothing changed for a monitor outside a window.** The check reads the file once per fault decision (`in_maintenance`), with `MAINT_FILE` to override the path in tests.
- **`send` returns 3 when it held a message**, and the caller then skips writing `last-alert`. It returns 0 otherwise, as before: delivery errors are only logged.
- **The rebuild notice is not held.** It reports what a client did to the database, not downtime, and is rare and deliberate.
- **Tested against stubs.** `tests/test-monitor-maintenance.sh` runs the real script with a stub `docker` (health from a file) and `curl` (a log) in a temporary home, and checks: a
  fault outside a window is sent and recorded; inside it, held, tracked and not recorded as announced; a fault that clears inside it gets no all-clear; a fault that outlasts the
  window alerts at once; an announced fault's all-clear goes out inside a window; an expired or unreadable file holds nothing; `--test` is never held. It runs in
  `tests/run-tests.sh`, which CI runs.
- **Deploying it** is a copy of `deploy/monitor/livesync-check.sh` to `~/docker/livesync/` on Atlas and Heracles (the same way the `starting` fix went out). Until then a window
  holds Hermes's messages and not the LiveSync check's.

## Decisions

Made when it was built, on 2026-10-21, after the false alert above; they follow the proposal the owner was shown and asked to start on.

| # | Question | Decision |
|---|---|---|
| 1 | Where it lives | In Hermes, as a command and a file, not a flag only the bash scripts read: it needs the expiry, a status and the priority rule anyway. The file is plain enough for a monitor with no Hermes |
| 2 | Per host or fleet-wide | Per host. A fleet-wide mute would silence the peer that is supposed to notice a host that stays down |
| 3 | How long | At most 24 hours, at least a minute, and always ending. There is no "until I turn it off" |
| 4 | Held or delayed | Held. A message is not queued or replayed; a condition that persists raises its alert again, and one that does not was noise |
| 5 | What still goes through | `critical`, messages with buttons, relayed messages |
| 6 | An unreadable file | No window |

Mg and Mh (#263), on 2026-11-18, after rolling kernel reboots of all five hosts that needed a person at every step:

| # | Question | Decision |
|---|---|---|
| 7 | Who posts for a host without the status page token | A host running the page, asked with a signed request (`POST /v1/status/relay`), rather than the token on every host. It takes only the caller's own ids, with an `until` within 7 days |
| 8 | How "the work is done" names the work | It is the host's window: one per host, so `done` needs no name, job or token. From elsewhere, `ssh host 'hermes maintenance done'` |
| 9 | Who clears a message | The pages, at its `until` ([status-messages.md](status-messages.md#messages-that-withdraw-themselves)): every notice ends with its window, so it goes even if the host never comes back |
| 10 | What "back and healthy" means | The host's own `/problems` empty on two checks in a row, after 2 minutes: what the status page itself reads. Unhealthy until the window's end means no completion is posted |

Planning and history (#419), on 2026-12-31:

| # | Question | Decision |
|---|---|---|
| 11 | Who opens a planned window | The daemon, by writing the window file at the start. The file keeps its meaning, "open now", so no monitor and no status page has to change |
| 12 | Where plans and history are kept | In files beside the window, not the state database: a new schema would keep an older Hermes from starting after a rollback |
| 13 | Longer, open-ended or partial windows | Not decided. Every window still ends within 24 hours of its start and covers the whole host |

## Tests

- `internal/maintenance`: no file is no window; open, read and close (and the exact line a bash monitor reads); an expired window is inactive but reported; replacing a window and
  leaving no temporary file; empty, malformed and negative files fail open; duration parsing (accepted forms, limits).
- `internal/notify`: held below critical (all three steps) and logged; critical goes through; a relayed message and a message with actions go through; the window ends by itself
  and the dedupe is not used up by held messages; no hook or a closed window sends as before; a held message is not queued.
- Mg: the notice file (`internal/maintenance`); the relay's id ownership and limits, the direct client's results, the relay client asking the next host and signing for
  each (`internal/statuspage`); `POST /v1/status/relay` signed, a device, another host's id, no or far `until`, a host with no token or no page (`internal/api`); in
  `cmd/hermes`, a notice through `on`, `status`, an extension and `done --complete`, a window with none touching no page, failures (window still opened and closed, a notice
  not withdrawn kept for the next `done`), the refusals, and the token or the host key choosing who posts.
- Mh: `on --until-reboot` writes the record (boot id, completion), `status` says it and whether the host has rebooted, `on` again keeps it and a new window drops it, `done`
  forgets it, the refusals and an unreadable boot id; the watch: nothing on the same boot, the settle time, closing after two clean `/problems` in a row, waiting for the component checks and the time after them, giving up at the
  window's end, stopping when done by hand, and closing as `done` does (window, notice, completion).
- `cmd/hermes`: `on`, `status` (text and JSON), `active` and `off` through a window; refusals (no duration, seconds, over a day, not a duration, no command); `on` again extends;
  `off` reports only what this window held, grouped; an expired file is off; `hermes notify` end to end: held in a window and not sent, `critical` delivered, delivered after `off`.
- Planning and history: plans in order, each taken once, numbers never given twice, overlaps and limits refused, an unreadable file left alone, plans added at the same time
  all kept; a planned window that opens at its time with its notice and the boot of that moment, opens late, is missed, or takes over an open one; the history's entries
  (by hand, by time, replaced by a new window), what it held and nothing later, and no update windows.
- obsidian-livesync `tests/test-monitor-maintenance.sh`: see Mb.

## Risks

- **Muting a real problem.** A window is a promise that the owner is watching. The limits are the answer: it ends by itself within a day, `critical` goes through, `status` and `off`
  say what was held, and `hermes notify log` has all of it. A window opened and forgotten ends in at most 24 hours.
- **Whoever can run `hermes` as the user can open one.** The same trust as the kill switch and the keys; the file is world-readable (monitors may run as another user) but is written only by
  its owner.
- **Two readers, one format.** A change to the file's format has to change Hermes and every monitor that reads it together. The format is one line on purpose.
- **Clocks.** A monitor compares the epoch in the file with its own `date +%s`, Hermes with its own clock; hosts are kept in time by NTP, and a skew of seconds moves the end of a window by seconds.
- **A deploy that fails inside its own window** would be held (Mf is not built for this reason).
- **A host can write on the public page.** Through the relay, any host of the manifest with its key can post a notice for any audience. It cannot touch another host's
  messages, wakes no app, and its notice withdraws itself within 7 days; the page logs who posted it (`by`). The same host can already page the owner with `POST /v1/notify`.
- **A window that closes itself too soon.** `/problems` empty and `/checks` all up is the bar: a fault they do not report (an application that answers wrongly) is not waited for. The
  2-minute settle covers containers Docker has not restarted yet; a host whose services take longer to come up should not use `--until-reboot`, or should check by hand.

## Not in this slice

Fleet-wide windows, a window that repeats on a schedule, a window opened from the API or from a notification button (a button would have to be a signed action; see [rollout/failover.md](rollout/failover.md)), holding
`critical`, and any change to what the heartbeat's `/problems` reports (a host in maintenance still lists a stopped container: that page says what is wrong, not whether anyone minds).
