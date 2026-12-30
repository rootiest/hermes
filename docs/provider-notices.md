# The hosting providers' maintenance notices

A provider announces maintenance on its status page, where nobody looks until a server has already gone down. Hermes reads those pages' feeds, works out which of
the servers a notice can touch, and tells the owner.

The settings are in the manifest: [`provider_notices`](manifest.md#provider_notices) (the feeds, and the hosts that watch them), each host's `provider`, and the task
`provider-notices` on every watching host.

## What is told

| When | Severity |
|---|---|
| A notice that can touch a server appears | `notice` |
| It changes: another time or date, longer than planned, postponed, cancelled, or another of our servers added | `notice` |
| Either of those, and the work starts within the hour, has begun ("shortly", "in progress"), or is an emergency | `warn` |
| It ends, if it was told before | `notice` |

Never `critical`. Each is told once: an update that only says the work goes on is not told, and neither is anything that was over before Hermes first saw it.
There is no reminder when the start comes near.

The message has the provider, the servers, the notice's title, start and end in `time_zone` when they can be read from the text, the first lines of the text or its latest update, and
the link. The notice is also on the status page for signed-in people until it ends.

A notice is text from outside. Hermes shows it as plain text and does nothing it says: it opens no maintenance window and moves no service.

## Which servers

1. The notice names machines (`node`), and the host's `provider.node` is in the manifest: it is for the host only if its machine is named.
2. Otherwise, the notice names a data centre (`locations`): it is for the hosts there. If it also names machines, the message says that ours is not known.
3. It names neither: it is for every host at that provider, and the message says so.

A notice too many costs a glance, one too few an outage nobody expected, so what is unclear is told.

## When it counts as over

When the feed says so: Contabo files it under "Finished Maintenances", RackNerd adds an update such as "This is now resolved". "It will not be completed today" and "all
machines are online except one" do not count. A notice nobody closes stops being current 48 hours after its end, its start or its last update, whichever is last; nothing is sent then.

## Two watchers

Every host in `hosts` reads the feeds. The first tells the owner. Another tells only while the ones before it do not answer, have their task off or in `dry-run`, or have not
read that feed for an hour. Each run they take over from each other what was told (`GET /v1/provider-notices`, [api.md](api.md)), so a notice told by a stand-in is not told
again. Two watchers at different providers keep the watch going when one provider is the one in trouble.

If two watchers cannot reach each other and both have the internet, both tell.

## When a feed cannot be read

An error, a page that is not a whole feed, and a feed with no entries are all "unreadable", never "no maintenance". The run notes it; after 24 hours without one good read
the watcher's `/problems` has a line for it, which goes when the feed is read again.

Contabo's feed has titles with a bare `&`, which is not valid XML; that one mistake is repaired. It also publishes some notices twice under two numbers: entries with the
same title and text are one notice.

## Looking at it

```sh
hermes tasks plan provider-notices             # what would be told now
hermes tasks run provider-notices              # a dry run, recorded
hermes tasks history provider-notices          # what was told, and what each run read
```

## Not covered

Notices the provider sends by email alone. RackNerd emails its customers ahead of planned work, and its feed often has it only when the work starts "shortly" (#415).
