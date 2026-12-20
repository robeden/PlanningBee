# Configuration

## The rooms file

`deploy/planningbee.yaml` is built into the image. It's YAML, so it can have
`#` comments (JSON also works, being valid YAML). Unknown keys are errors, so
typos are caught at startup. Quote times (`"19:00"`) so they stay text.

```yaml
sleep: { start: "19:00", end: "07:00" }

thermostats:
  Gym: { sleep: Sleep }
  Sanctuary Foyer: { sleep: null }   # Away overnight

rooms:
  Sanctuary:
    thermostats: [Sanctuary Front North, Sanctuary Front South]
    warmup: { minutes: 60, mode_heat: Heat Pre, mode_cool: Cool Pre }
  Gym:
    thermostats: [Gym]
    warmup: { minutes: 30, mode: Heat Pre }
    event: { mode: Home }
    tags:
      Homeschool: { event: { mode: Homeschool } }
      hvac_quiet: { event: { mode: Quiet, optional: true } }
```

[`deploy/planningbee.example.yaml`](../deploy/planningbee.example.yaml) shows
every option with comments.

- **`sleep`**: nightly window (`HH:MM`, on the half hour, wrapping midnight)
  when managed thermostats use their sleep setting.
- **`thermostats`** (optional): per-thermostat settings, by ecobee name.
  - `sleep`: comfort setting for the sleep window. Omitted: `"Sleep"`.
    `null`: no sleep setting (Away overnight).
- **`rooms`**: keyed by the Planning Center room (resource of kind Room)
  name, exactly as in Calendar.
  - `thermostats`: ecobee thermostat names (the SmartBuildings name). A
    thermostat can be in only one room. Thermostats in no room are never
    touched.
  - `warmup` (optional): `minutes` before each booking, and the comfort
    setting to use.
  - `event` (optional): comfort setting during bookings. Default `Home`.
  - `tags` (optional): Planning Center event tag name → overrides of `event`
    and/or `warmup` for events with that tag. Tags are matched ignoring case;
    if several match, the first alphabetically wins. Tags only matter in the
    rooms that list them.

Without `event` or a tag that sets one, bookings use `Home`.

A comfort setting is given either as `mode` (any HVAC mode) or as both
`mode_heat` and `mode_cool`, plus optionally `optional: true`:

| Thermostat HVAC mode | Uses |
|---|---|
| heat | `mode_heat` |
| cool | `mode_cool` |
| auto | `mode_cool` above 68°F, otherwise `mode_heat` |
| off | `mode` only; with heat/cool settings the rule is skipped |

The HVAC mode and temperature are read at each sync, so plans for the coming
days use today's readings and are refreshed hourly as the day approaches.

Every comfort setting the file names for a thermostat (plus `Away` and its
sleep setting) must exist on that thermostat, by name; otherwise that
thermostat is skipped and the sync reports an error.

Except **optional** ones (`optional: true`), which may be missing from
some of the room's thermostats. Where one is missing, the setting it
overrides is used instead:

| Optional setting | Falls back to |
|---|---|
| a tag's `event` | the room's `event`, or `Home` |
| a tag's `warmup` | the room's `warmup`, or none |
| the room's `event` | `Home` |
| the room's `warmup` | no warmup |

So `hvac_quiet: { event: { mode: Quiet, optional: true } }` uses
Quiet on thermostats that have it and Home on the rest. The log reason shows
the fallback, e.g. `Prayer [hvac_quiet: no Quiet]`.

## How each half-hour block is chosen

1. **Event**: any part of the block is inside a booking → the event setting.
2. **Warmup**: any part is inside the `minutes` before a booking → warmup.
3. **Sleep**: the block starts in the sleep window → the thermostat's sleep setting.
4. **Away**.

So partial blocks are always covered (a 28-minute warmup before 09:00 starts
at 08:30; an event ending 09:45 keeps its setting until 10:00), and
back-to-back events stay in the event setting through short gaps.

Booking times:

- **Timed, within a day**: from the earliest of the booking and the event's
  times (setup) to the latest (teardown).
- **All-day**: 08:00-20:00 on each day.
- **Timed, across days**: real start to 20:00 on the first day, 08:00-20:00 in
  between, 08:00 to real end on the last day.

Every booking on the calendar counts, whatever its approval status (pending,
approved or even declined). Only canceled event instances are ignored, as if
there were no event.

### Events in progress are left alone

If a booking is under way when a sync runs (in its setup, the event itself or
its teardown, as above), the blocks it covers from now to its end are not
changed, whatever the plan says. Blocks after it, and its warmup, are planned
as usual. Differences found in those blocks are logged as `keeping (event in
progress)` and not written. For all-day and multi-day bookings this is the
08:00-20:00 span the room is in use that day.

## The week wraps

An ecobee schedule is one repeating week. Each sync plans the next 168 hours:
blocks later today are for today, and blocks earlier today are for the same
weekday next week. The 20:00 sync therefore already sets up next week's
early-morning events on today's weekday.

## Rollout

1. Deploy without `--not-dry` and watch the logs (`would change ...`). Add
   `--print-plan` to a one-off run to see whole weeks.
2. `--not-dry=Gym` to let one thermostat change.
3. Add more, or `--not-dry=all`.

Only the thermostats named are ever written; the check is in the ecobee
client itself, not just the planner.

## Monitoring

- `HEALTHCHECK`: create a healthchecks.io check with schedule `0 8-20 * * *`,
  time zone America/Chicago, and a grace time of ~15 minutes. Successful
  syncs ping the URL; failed syncs ping `<url>/fail` with the error.
- `PUSHOVER_TOKEN` / `PUSHOVER_USER`: one alert when a sync error starts or
  changes, and one when syncs recover.
- `PUSHOVER_VERBOSE=true`: also a message after every successful sync.
  With no changes written it says "Sync complete, no changes" at priority
  -2 (no notification); otherwise "Sync complete, with changes: Mo 13-14,
  Tu 15-17,19-20" at priority -1 (quiet). Dry-run thermostats are reported
  as "Dry run sync complete, would have changed: …"; when some thermostats
  are live and others dry, one message lists both. Ranges are merged across
  thermostats, by date, in 24-hour time. Any value other than `true` leaves
  it off.
