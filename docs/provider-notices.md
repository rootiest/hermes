# The hosting providers' maintenance notices

A provider announces maintenance on its status page, where nobody looks until a server has already gone down, and by email. Hermes reads those pages' feeds and a mailbox that gets the emails, works out which of
the servers a notice can touch, and tells the owner.

The settings are in the manifest: [`provider_notices`](manifest.md#provider_notices) (the feeds, the mailbox, and the hosts that watch them), each host's `provider`, and the task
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
2. Otherwise, the notice names a data centre (`locations`): it is for the hosts there. One named in the title counts alone, since the text may offer the others to move to. If it also names machines, the message says that ours is not known.
3. It names neither: it is for every host at that provider, and the message says so.

A notice too many costs a glance, one too few an outage nobody expected, so what is unclear is told.

## When it counts as over

When the feed says so: Contabo files it under "Finished Maintenances", RackNerd adds an update such as "This is now resolved". "It will not be completed today" and "all
machines are online except one" do not count. A notice nobody closes stops being current 48 hours after its end, its start or its last update, whichever is last; nothing is sent then.

An email never changes, so only its subject can say that the work is over ("Maintenance Completed"): the text of one often says that everything is back and that more work
is to come.

## Emails

RackNerd announces planned work by email days ahead, and its feed often has it only when the work starts "shortly". The emails go to a mailbox of their own, which every
watcher reads at each run, over JMAP and without changing anything: the last 30 days, in every folder.

**Who sent it.** A message counts only when its one `From` address is at a domain in the provider's `mail_from` **and** that domain signed it (DKIM). Hermes takes that from the
`Authentication-Results` header our own mail server put on top when the message came in, never from one further down, which the sender may have written. A message sent from an account
of the same mail server has none and is left out. A run notes how many messages claimed to be from a provider and were left out.

**One piece of work, two sources.** An email and an entry of the feed are the same work when they touch a server in common and put the start within 12 hours of each other (an email that names
only a day: noon UTC of it). The second is then not told, unless it gives a start more than an hour off, names another of our servers or says that the work is over. Two emails are two notices.

**Setting it up**

1. An account on the mail server for Hermes alone, unencrypted at rest, with an address for the providers.
2. A password of its own for each watcher, which may only sign in and read mail, from that host's address. It goes in the host's notify secrets file under the name in `mailbox.secret`.
3. At the provider, an extra contact with that address, for announcements only. Where there is none, a forwarding rule in the mailbox the emails reach now, limited to the provider's
   address. The forwarder must leave the message as it was, or the provider's signature no longer holds: Proton Mail's automatic forwarding does. An alias service that signs with
   its own name (Proton Pass, SimpleLogin) does not.
4. `provider_notices.mailbox`, and `mail_from` for each provider, in the manifest.

## Two watchers

Every host in `hosts` reads the feeds and the mailbox. The first tells the owner. Another tells only while the ones before it do not answer, have their task off or in `dry-run`, or have not
read that feed (for an email: the mailbox) for an hour. Each run they take over from each other what was told (`GET /v1/provider-notices`, [api.md](api.md)), so a notice told by a stand-in is not told
again. Two watchers at different providers keep the watch going when one provider is the one in trouble.

If two watchers cannot reach each other and both have the internet, both tell.

## When a feed or the mailbox cannot be read

An error, a page that is not a whole feed, and a feed with no entries are all "unreadable", never "no maintenance". The run notes it; after 24 hours without one good read
the watcher's `/problems` has a line for it, which goes when the feed is read again. The mailbox has the same, whether the mail server does not answer or the password is missing or refused; the feeds are read all the same.

Contabo's feed has titles with a bare `&`, which is not valid XML; that one mistake is repaired. It also publishes some notices twice under two numbers: entries with the
same title and text are one notice.

## Looking at it

```sh
hermes tasks plan provider-notices             # what would be told now
hermes tasks run provider-notices              # a dry run, recorded
hermes tasks history provider-notices          # what was told, and what each run read
```

## Not covered

- An email the provider sends only to the main address of its account, or one worded so that `match` does not find its subject.
- Security advisories and incidents that announce no work on a server.
