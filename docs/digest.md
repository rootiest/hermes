# The weekly fleet digest

Status: **plan, agreed with the owner on 2026-12-04** (decisions 11 and 12 in [notify.md](notify.md), 2026-12-04). Built, and on since 2026-12-04; the decisions are at the end.

**Goal:** one message a week that says how the whole fleet did since the last one, instead of a push per host per night. Successful updates are only told
here. Something that needs a person is still told the moment it happens, as today, **and** again in the digest, so the week reads in one place.

## What changes for the owner

| Today | With the digest |
|---|---|
| Up to five ntfy pushes a night: one update digest per host, at `notice` when something was updated | Nothing for a successful update. A rollback or a failed update is still told at once, at `warn` (ntfy and the `service-alerts` channel) |
| The weekly icon digest on ntfy (Monday 08:00 UTC), when an icon needs attention | Its findings are a section of the fleet digest; the `icon-digest` task is switched off once the fleet digest has run cleanly (a later step, decided 2026-12-04) |
| Nothing says "all is well" | Every Monday at 10:00 Eastern: the digest by email (to `hermes-digest@rootiest.fyi` and `hermes-digest@rootiest.dev`) and in the `hermes-digest` channel, also when the week was clean |
| | When the week was **not** clean, also one short ntfy push ("Weekly digest: 3 issues, 2 rollbacks: see email"), so a bad week is not missed in an inbox |

## Where it runs

On the **witness** (Heracles), as a task, `digest`, beside `icon-digest`, which already gathers the whole fleet the same way. The task's **plan** collects
and renders the digest (`hermes tasks plan digest` shows the text without sending anything); **apply** sends it. In `dry-run` it is rendered and
recorded but not sent, so it can be read for a week or two before it is switched on, like every other task.

```yaml
hosts:
  heracles:
    maintenance:
      digest: {mode: on, schedule: "mon 10:00 America/New_York"}
```

### A digest on demand

On the witness, `hermes tasks run digest --apply` sends a digest of the last 7 days at once, by email and in the `hermes-digest` channel, without the
ntfy push. The weekly digest is not affected: it still goes out on its schedule and covers its whole week. `hermes tasks plan digest` shows what would
be sent.

### Tags

Each issue, and each update that failed or was rolled back, starts with a tag, coloured in the email. Only **`[Broken]`** ones are counted in the subject, and a
week without any is clean; the summary says how many are fixed and ignored.

- **`[Broken]`**: the default. Nothing says it is fixed.
- **`[Fixed]`**: Hermes knows that it no longer holds (a task's last run worked, the service was updated since, the failover group was moved home again, the standby
  runs its home's images again, none of a security notice's advisories covers a version that runs any more), or you said so. If it happens again after you said so, it is broken again.
  A security notice is looked at again by each scheduled [update](tasks.md) run. It stays broken while one of its advisories still applies or could not be
  checked, and when the same message also told of a failed or rolled back update.
- **`[Ignored]`**: you put it off, for 30 days unless you say how long. A critical issue cannot be ignored, and one that becomes critical is broken again.

On the witness, `hermes issues` lists the last 7 days' issues with their IDs, and `hermes issues fixed ID`, `ignore [--days N] ID` and `broken ID` (takes
back either) tag them. A warning that is told only once (the standby runs other images) and still holds stays in later digests, under "Needs attention now".

### Schedules with a time zone

Schedules are UTC today. "Monday 10:00 Eastern" is 15:00 UTC in winter and 14:00 UTC in summer, so a fixed UTC time would move by an hour twice a year.
A schedule gains an optional **IANA zone** after the time (`mon 10:00 America/New_York`, `daily 03:30 Europe/London`); without one it stays UTC, so
every schedule in the manifest today means what it means now. The time-zone database is built into the binary (`time/tzdata`), so a host without
`tzdata` installed still knows the zone, and an unknown zone is a manifest error. On the night the clocks change, a time that does not exist that day
(02:30 in spring) runs an hour later (03:30), and one that happens twice (01:30 in autumn) runs once.

## What each host shares

A new read-only route, **`GET /v1/history?since=<unix seconds>`**, answers what this host recorded since then. **Only a host** may ask (the identity
check, as for `/v1/reach`); the owner's devices read the same things with `hermes tasks history` and `hermes notify log`. It reads the state database
through Hermes (never `sqlite3` on a live database) and answers, at most 14 days back:

| Field | From | What |
|---|---|---|
| `runs` | `task_runs`, `task_items` | every task run that did not end `ok` (`failed`, `timeout`, `panic`), and every run of `update` with its items (what was updated from which version to which, what was rolled back and why, what failed) |
| `notifications` | the notification log | every message at `warn` or `critical` this host sent, queued or dropped: time, severity, source, key, title, status (`delivered`, `queued`, `failed`, `expired`, `held`) and how many duplicates were suppressed |
| `failover` | `failover_events` | the events that change something or ask the owner: `ask`, `promote`, `failback`, and `drill` (drill mode opening and ending, which says which of the others were a drill) |
| `problems` | `/problems` | what is wrong **now** (a digest that only looked back would call a week clean while a problem is still open) |
| `held` | the last update run | updates a check held, and newer versions outside the range |
| `covered` | | the time the answer runs to, which the witness keeps as where the next digest starts for this host |

Held updates and newer versions are not history: `held` is what the host's last scheduled update run saw. Updates that run would take and did not come
from the `update-available` findings in the fleet view, and the icon findings come the same way.

## The window

The digest covers each host **from where the last digest that reached it left off** to now. The witness keeps, per host, the `covered` time of the
last answer it got (in its state database). So:

- A host that could not be asked this Monday is named as **unreachable**, the week counts as not clean, and next Monday's digest covers that host's two
  weeks.
- The first digest covers the last 7 days.
- History older than what a host keeps (14 days for notifications) is gone; when a window would reach past it, the digest says so instead of
  pretending the gap was quiet.
- The witness's per-host marks move only after the digest was **delivered** (or queued in the outbox, which retries it for 24 hours), so a digest that could not be sent is said again in full next time.

## What the digest says

Title, and the email's subject: `2026-12-07 (3⚠|1↺|9⟳) - Summary`, the counts first so a subject cut short still shows them: `⚠` issues (hosts not
reached and lost notifications among them), `↺` rollbacks, `✗` failed updates, `⟳` updates, and `✓` for a clean week.

Sections, in this order, each left out when empty:

1. **Summary**: the period, the hosts covered, any host that could not be asked, and one line of counts.
2. **Needs attention now**: each host's current `/problems`.
3. **Issues this week**: the `warn` and `critical` notifications from every host, grouped by host and key (or title, for a message without a key),
   with how many times, first and last; failed task runs; failover events. Already-told issues are included on purpose. When Updates says what went
   wrong, the update task's own alert is listed there, not here. The digest's own push is left out, or one bad week would make the
   next one unclean, and so are the requests to approve a deploy ([passkey-deploys.md](passkey-deploys.md)). Either one is still listed when it
   did not arrive.
4. **Updates**: per host, what was updated (`gitea: 1.25.2 -> 1.25.3`), rolled back (with the reason) or failed.
5. **Held and newer**: updates a check held, and newer versions outside the range, as each host's findings say now.
6. **Icons**: the icon findings that need attention (what the `icon-digest` task sent).
7. **Drills**: failover drills, and what happened during them. They are not issues and not counted.
8. **Notifications that did not arrive**: messages that failed or expired undelivered, by host; their being missed is the reason to read this.

**Clean** means: every host answered, nothing broken (see "Tags") in sections 2, 3 and 8, and nothing rolled back or failed in section 4. Updates that went well, holds,
newer versions, icons and drills do not make a week unclean: they are news, not problems.

The text is plain, with light Markdown (`**bold**` headings, `- ` lists), so it reads as is in an email and renders in Mattermost. It is cut short,
with a line saying how much was left out, at the notification body's limit (16 KB); the email and the Mattermost post carry the same text. The
email has an HTML part too (decision 2).

## Routes

The digest is sent on a named route, `digest`, and the short push on `digest-push`, so the manifest decides where each goes:

```yaml
notifications:
  routes:
    digest:      {notifiers: [[mail, mail-resend], mm-digest], deliver: all}   # email through our server or Resend, and the hermes-digest channel
    digest-push: {notifiers: [ntfy]}                                           # only when the week was not clean
```

The digest goes at `notice`, the push at `warn`. Both carry the key `fleet-digest` and skip dedupe (one a week, never a duplicate).

## The update task becomes quiet

When the manifest has a `digest` task that is `on` on some host, the update task on every host sends **only** what needs a person: a rollback or a
failure, at `warn`, at once. Everything else it says today (updated, would update, held, newer) is left to the digest. While no digest task is `on`, it
behaves exactly as now, so switching the digest off, or never on, can never make updates go unreported.

## Pieces

One pull request each, in this order:

1. **Schedules with a zone** (`internal/schedule`, the scheduler, the manifest check, `time/tzdata`), with tests on the two nights the clocks change. *Built.*
2. **`GET /v1/history`** and the state queries behind it, host-only, with tests. *Built.*
3. **The `digest` task**: collect, render, the per-host marks, the clean rule, the two routes; the update task's quiet mode; tests on a fake fleet
   (a clean week, a bad week, an unreachable host and the week after, a digest that could not be sent). *Built.*
4. **rootiest-infra**: the notifiers and routes (once #323 and #324 are deployed), the task in `dry-run` on Heracles, the secrets on every host.
5. The task `on` (2026-12-04), then the icon section and `icon-digest` off. *Built.*
6. The HTML part of the email (decision 2). *Built*, for every email Hermes sends ([notify.md](notify.md), "Email").

## Decisions (owner, 2026-12-04)

| # | Question | Decision |
|---|---|---|
| 1 | A Monday the witness misses | The `digest` task **catches up**: at the next start, when a slot has passed since the last delivered digest, it runs shortly after Hermes starts. (First agreed as "more than 7 days and 1 hour old", which would have missed a witness that was down for only a few minutes at 10:00) (the window rule makes the late digest complete) |
| 2 | An HTML part for the email | **Yes, long term.** Plain text with light Markdown first; an HTML part (a table per section, a colour per severity) follows as its own piece, with the plain text kept as the other part |
| 3 | Drills | Listed, and not counted against a clean week. In a section of their own (first agreed as marked lines under Issues, where they made the count look wrong) |
