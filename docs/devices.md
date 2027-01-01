# Smart home devices

The other checks watch what a smart home runs on. The `devices` check watches the devices behind it, through Home Assistant: which are offline, silent or low on
battery, which have woken up, and which report a temperature that is impossible, too low or too high. Issue #418.

```yaml
hosts:
  hestia:
    checks:
      ma-devices: {kind: devices, target: "http://127.0.0.1:8123"}   # Home Assistant's base URL; "supervisor" on a haos host
```

It signs in as the `bluetooth` check does ([manifest.md](manifest.md)): with the token in `~/.config/hermes/ha-token`, or the add-on's own on a `haos` host. It only
reads. It runs every minute.

## Choosing the devices

Only devices with a label are watched. Create the labels in Home Assistant (Settings, Areas, labels & zones) with exactly these names, and put them on the **device**, not
on its entities; only the [labels for temperatures](#temperatures) go on a sensor. The manifest does not change when a device is added.

| Label | Meaning |
|---|---|
| `fleet-watch` | it should be online; a problem is a notice |
| `fleet-critical` | it should be online; when it is offline the check is `down`, so the status page alerts |
| `fleet-wake` | it is normally off; that it comes online is the event |
| `fleet-silent-6h`, `fleet-silent-2d`, ... | beside one of the first two: it is also a problem when it reports nothing for that long (1 to 999 `h` or `d`) |

Hermes goes by the label's id, which Home Assistant makes from the first name (`fleet_watch`) and keeps when the label is renamed.

Phones, watches and trackers should have no label: this check is about devices, not about where people are.

### Temperatures

These go on the temperature **sensor** (the entity), of a device that has `fleet-watch` or `fleet-critical`:

| Label | Meaning |
|---|---|
| `fleet-indoor` | it measures a room: under 10 °C (50 °F) is too cold |
| `fleet-low-33f`, `fleet-low-5c`, `fleet-low-minus-10f`, ... | under this is too cold. On a `fleet-indoor` sensor it replaces the 10 °C |
| `fleet-high-40f`, `fleet-high-5c`, ... | over this is too warm |

A limit is a whole number of up to three digits with its unit, `c` or `f`, whatever unit the sensor has. Below zero it is written `minus-10`, because Home Assistant drops a minus
sign from a label's id. A refrigerator takes `fleet-low-33f` and `fleet-high-40f` on the fridge's sensor and `fleet-high-10f` on the freezer's. Of two limits on the same side
the stricter counts.

Which sensors need a limit cannot be guessed, hence the labels: a device in a room may also report its chip, the air outside or a thermostat's range as a temperature.

## What is reported

| What | When |
|---|---|
| **Offline** | none of the device's entities has a state and at least one is `unavailable`, for 30 minutes. A `connectivity` binary sensor that is off counts as `unavailable`: it keeps its state while the device is disconnected. Buttons, events, scenes, updates and the like do not count, unless the device has nothing else |
| **Silent** | it is online but has reported nothing for longer than its `fleet-silent-...` label says. Give that label only to devices that report on their own schedule, such as a thermometer: a button or a door contact can be quiet for days |
| **Low battery** | a battery level under 20%, or a `battery` binary sensor that is on |
| **Impossible temperature** | a temperature sensor of the device reads -40 °C (-40 °F) or less, or more than 300 °C (572 °F): that is a fault, whatever it measures. For a `fleet-indoor` sensor the limits are -20 °C (-4 °F) and 60 °C (140 °F) |
| **Too cold**, **too warm** | a temperature sensor is past its limit for 10 minutes, so a door that is opened for a moment is not reported. It ends 0.5 °C (0.9 °F) inside the limit |
| **Woke up** | a `fleet-wake` device came online |

When a device is offline because its whole integration is not loaded, the integration is reported once, with the names of its devices.

**On `/checks`** there is one line. The second number is always every device watched; `fleet-wake` devices are not counted:

```
ma-devices up 12ms 25 of 25 devices online
ma-devices up 12ms 2 of 25 devices offline
ct-devices up 12ms 1 of 8 devices offline (planned)
ct-devices down 1 of 8 devices offline (critical)
ct-devices down 3 of 8 devices offline (1 critical, 1 planned)
ct-devices unknown Home Assistant is not answering
```

When sensors have [limits](#temperatures), what they say follows, parted by semicolons. This is the one place that names a sensor outside `/notices`, and only while its temperature
is wrong:

```
ma-devices up 12ms 25 of 25 devices online; 6 of 6 temperatures in range
ma-devices up 12ms 25 of 25 devices online; 1 of 6 temperatures out of range; Refrigerator Freezer temperature too high: 12 °F
ct-devices up 12ms 1 of 8 devices offline (planned); 1 of 2 temperatures in range (1 unknown)
```

The second number is every sensor with a limit. One is `unknown` while it cannot be judged: it is offline, has no reading or an impossible one, or a window covers it. It is out of range once it has
been past its limit for the 10 minutes. An impossible temperature of any sensor is named too (`Hall temperature impossible: -196.6 °F`).

A word in brackets without a number speaks for all that are offline. A device counts as offline at once, and as critical only after the 30 minutes. One that is offline under a
[window](#device-windows) is planned, never critical. The status page colours the numbers: green when all are online, yellow when every offline device is planned, red otherwise.

**On `/notices`** each problem has a line with the device's name:

```
device Porch plug offline since 2026-12-01 06:05 UTC
device Hall sensor silent since 2026-12-01 00:00 UTC
device Desk button has a low battery (it says so itself, at 57%)
device Hall sensor reports an impossible temperature (sensor.hall_temperature: -196.6 °F)
Hall sensor temperature too cold since 2026-12-01 03:10 UTC (48.2 °F)
device Old TV awake since 2026-12-03 02:10 UTC
integration smartthings is not loaded (setup_retry), offline with it: Dryer, Fridge
label fleet_wach is not one Hermes knows
```

A wake-up is also **sent as a message** (severity `notice`), once. The notice stays while the device is on and for a day after. A dropout shorter than 30 minutes, such as
a restart for an update, does not make it a second wake-up. A device that is on when it is first seen has not woken up.

A temperature past its limit is **sent as a message** too, once, with severity `warn`; a `fleet-indoor` room that is too cold is `critical`, because pipes can freeze. A `notice`
follows when it is right again. The check stays `up`: its line is about which devices are online. An impossible temperature is a notice only, and is not compared with the limits.

Mistakes in the labels are notices too: a label on no device, one Hermes does not know, two of the first three on one device. When no device has any of the first three,
the check is `down`: an empty list must not look like a healthy one.

## Device windows

A device window says that something about **one device** is known, so that it is not reported. It is separate from the [maintenance window](maintenance.md), which holds a
whole host's messages. The commands run on the host that runs the check:

```sh
hermes devices open "Hall sensor" --covers offline --reason relocation --until-back --notes "moving to the attic"
hermes devices open "Porch plug" --covers offline,bad-data --reason power --from 22:00 --for 3h
hermes devices windows            # the open ones, with their numbers; --all: the closed ones too; --json
hermes devices close "Hall sensor"   # or the number
```

`hermes devices windows --fleet` lists the windows of every host, from any machine on the tailnet, each line starting with the host's name. It takes `--all` and `--json` too, and
only reads: a window is opened and closed on its own host, and the numbers are each host's own. The hosts come from this machine's manifest (or `--manifest FILE`); a note says
when a host runs another one, since hosts may then be missing from the list. A host that does not answer is named, the others are still listed, and the command exits 1. It reads
`/devices/windows.json` of the [heartbeat pages](heartbeat.md), so a host without a `heartbeat_port` is left out.

On a `haos` host, run them from the SSH add-on, where `hermes` is [a command too](haos.md#the-hermes-command).

A window is **timed** when it has an end (`--for 3h`, `--until 22:00`, `--until "2026-12-31 22:00"`), and can then also start later (`--from`). Without an end it is
**open-ended**: it stays until it is closed, and a reminder is sent every week. Times are in the host's time zone and are shown in UTC.

`--until-back` closes the window once the device has been away and then online for 30 minutes without a break, and says so in a message. It suits a device that is taken off
and put back later. Leave it out for a device with a bad connection, which comes back many times.

| `--covers` (one or more) | What is not reported |
|---|---|
| `offline` | the device is unavailable or silent |
| `bad-data` | its readings are wrong: battery, temperature and silence are not judged, and its last report is not recorded |
| `false-online` | it seems available when it is not: it does not count as online, and is no wake-up |
| `low-battery` | its battery warnings |
| `temperature` | its temperatures are too low or too high, such as in a room that is not heated for a while |

| `--reason` (one) | For |
|---|---|
| `maintenance` | work on the device or on something around it, changing batteries |
| `malfunction` | the device does not work properly |
| `relocation` | it is being moved to another place |
| `battery` | a low or wrongly measured battery |
| `power` | its mains power |
| `signal` | its connection to the host or a relay |
| `other` | anything else; needs `--notes` |

Only what is covered is ignored: a device covered for `low-battery` still reports going offline. While a window is in force:

- `/checks` counts the device as offline and planned while it is away, or while it only seems to be there (`false-online`): `ct-devices up 12ms 1 of 8 devices offline (planned)`.
  One that is there with `bad-data` counts as online.
- `/notices` has a line for it, with its notes: `device Hall sensor planned: offline (relocation), until it is back: moving to the attic`. A critical device's line says that it
  protects nothing meanwhile.
- The history still records when the device went offline and came back.

What is still wrong when a window ends is reported from then on. Closed windows are kept, so a gap in a device's history can be explained later.

A new value for either table is one entry in `WindowCovers` or `WindowReasons` (`internal/probe/devicewindows.go`) and its line here. A value Hermes does not know holds
nothing.

## What Hermes remembers

Home Assistant writes every entity anew when it starts, so its own times then say that everything has just reported or has just gone. Hermes keeps its own record of each
device in its state database: online or offline since when, and when it last reported.

- For 5 minutes after Home Assistant has started nothing is judged: the check is `unknown` and the status page keeps the last state. A report from that time does not end a
  silence.
- Reloading one integration also writes its entities anew. Hermes cannot tell that from a real report, so a silent device then counts as heard.
- "Offline since" can be no older than the first time Hermes looked.
- A device that loses its label is forgotten. Its events stay.

Every time a device went offline (for longer than the 30 minutes) or came back, and every time a temperature passed its limit (`too-low`, `too-high`) or was right again (`right`), is kept, with no time
limit. On the host that runs the check:

```sh
hermes devices            # each device and since when, and the 20 latest events
hermes devices -n 0       # every event
hermes devices --json
```

## Limits

- A device that wakes up is noticed only if it joins the network and Home Assistant connects to it. Home Assistant retries an integration that failed to load at growing
  intervals, so that can take some minutes.
- A refrigerator may report the temperature on its display, which stays at the one that was set until it is well off. Its limits are then best close to that.
- A sensor that is offline, or whose reading is stuck, says nothing about the temperature. Give a battery thermometer a `fleet-silent-...` label too.
- A wrong temperature that is possible, such as a room at 30 °C that is at 20 °C, is not noticed.
- Zigbee2MQTT says that a device is unavailable only when its availability feature is on.
- An automation in Home Assistant that sends an alert of its own knows nothing of a device window.
- Hermes does not record a reading a window calls bad; Home Assistant still does.
