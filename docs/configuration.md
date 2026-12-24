# Configuration

Environment variables are listed in the [README](../README.md#environment).

## The rooms file

`deploy/planningbee.yaml` maps Planning Center rooms to thermostats and comfort
settings. [`planningbee.yaml.example`](../deploy/planningbee.yaml.example) shows
every option. Unknown keys are errors. Quote times (`"19:00"`); they must be on
the half hour.

- **`sleep`**: nightly `start` and `end`; may pass midnight.
- **`thermostats`** (optional): settings by ecobee thermostat name.
  - `sleep`: comfort setting overnight. Default `Sleep`; `null` for Away.
- **`rooms`**: keyed by the exact Planning Center room name.
  - `thermostats`: ecobee thermostat names, each in only one room.
  - `warmup` (optional): `minutes` before each booking, and a comfort setting.
  - `event` (optional): comfort setting during bookings. Default `Home`.
  - `tags` (optional): Planning Center event tags that override `event` and/or
    `warmup` in this room. Case is ignored; if several match, the first
    alphabetically wins.
- **`weekly_defaults`** (optional): see [Weekly defaults](#weekly-defaults).
- **`heat_cool_cutoff`** (optional): see
  [Heat or cool in auto mode](#heat-or-cool-in-auto-mode). Default 60.
- **`passcode_enable_tag`** (optional): see [Passcode locking](#passcode-locking).

### Comfort settings

`warmup` and `event` take either `mode`, or both `mode_heat` and `mode_cool`,
chosen by the thermostat's current HVAC mode:

| HVAC mode | Uses |
|---|---|
| heat | `mode_heat` |
| cool | `mode_cool` |
| auto | either, [by outside temperature](#heat-or-cool-in-auto-mode) |
| off | neither; the next [rule](#how-each-half-hour-block-is-chosen) applies |

Every setting used must exist on the thermostat, as must `Away` and its sleep
setting. Otherwise the thermostat is skipped and the sync reports an error.

`optional: true` allows a setting to be missing. The fallback is then:

| Optional setting | Falls back to |
|---|---|
| a tag's `event` | the room's `event`, or `Home` |
| a tag's `warmup` | the room's `warmup`, or none |
| the room's `event` | `Home` |
| the room's `warmup` | none |

### Heat or cool in auto mode

`mode_cool` is used if the outside temperature at the event's start, setup
included, is expected to be above `heat_cool_cutoff` (°F); otherwise `mode_heat`.

The temperature comes from [ecobee's weather](https://docs.sb.ecobee.com/reference/getthermostatweatherforecast)
for the thermostat: six-hourly forecasts for about a day, then daily highs and
lows for about three more. Later events use the current outside temperature
until the forecast reaches them.

Values below -50°F or above 130°F count as missing. If the current reading is
missing or over 6 hours old, the inside temperature decides instead: `mode_cool`
above 68°F, otherwise `mode_heat`.

ecobee doesn't document the response format; the client relies on what it
returns in practice.

### Weekly defaults

Comfort settings for regular times that aren't on the calendar:

```yaml
weekly_defaults:
  - day: Sunday
    start: "8:00"
    end: "13:00"
    setting: Home
    rooms: [Gym, Library]
    passcode_lock: true
```

- `day`: full day name.
- `start`, `end`: on the same day; `end` may be `"24:00"`. Split a block that
  passes midnight in two.
- `setting`: must exist on every thermostat in the rooms.
- `rooms`: names from `rooms`. A room's defaults can't overlap.
- `passcode_lock` (optional): [lock](#passcode-locking) the thermostats for the
  whole block. Default `false`.

Events and their warmups take priority; the default fills in around them.
Defaults have no warmup, so start them early enough.

## How each half-hour block is chosen

The first that applies:

1. **Event**: any part of the block is in a booking.
2. **Warmup**: any part is in a warmup.
3. **Weekly default**: the block is in one of the room's defaults.
4. **Sleep**: the block starts in the sleep window.
5. **Away**.

Bookings count from setup to teardown, whatever their approval status; canceled
events are ignored. All-day bookings count as 08:00-20:00. Those spanning days
run from their start to 20:00, 08:00-20:00 on days between, and 08:00 to their
end.

If a booking is in progress during a sync, its remaining blocks that day are
left as they are.

Each sync plans whole days: the rest of today and the next six days. On a
Thursday that is through Wednesday; on Friday, through Thursday. An ecobee
schedule repeats weekly, so next week's Thursday isn't written until this one is
over. Blocks earlier today are left as they are.

## Checking that changes stick

ecobee can accept a schedule change and then lose it. Five minutes after a sync
that wrote changes, another sync checks them and resends any that are missing, up
to 3 times in a row. Close to the hour, the next hourly sync does this instead.
If a thermostat loses changes in two checks in a row, the sync counts as failed.

Each sync logs whether each thermostat is online. Offline ones are still sent
changes, but may not apply them.

## Passcode locking

This needs `THERMOSTAT_PASSCODE`, and `passcode_enable_tag` or a weekly default
with `passcode_lock`. Otherwise passcodes are left alone.

Thermostats are locked, with every function protected:

- **during events tagged `passcode_enable_tag`** (ignoring case) in their room,
  from setup to the event's end. Teardown, an event time named `Teardown` or
  `Tear down`, is excluded. All-day and multi-day events use the
  [hours above](#how-each-half-hour-block-is-chosen);
- **during weekly defaults with `passcode_lock`**, whatever events are on.

**At all other times every managed thermostat is unlocked**, even if it was
locked by hand.

Locks change at the exact times, using bookings from the last sync, and each sync
corrects any that are wrong. Failures that may clear up (network errors, 429,
5xx) are retried after 1, 4 and 16 minutes. If a change still fails, Pushover
sends an alert, the next sync tries again, and a second message says when it is
fixed.

## Rollout

1. Deploy without `--not-dry` and check the `would change` log lines. A `--once
   --print-plan` run logs whole weeks.
2. Go live with one thermostat: `--not-dry=Gym`.
3. Add more, or use `--not-dry=all`.

## Monitoring

- **`HEALTHCHECK`**: pinged after each sync, at `<url>/fail` with the error if it
  failed. Set the check's schedule to `0 8-20 * * *` in your time zone, with 15
  minutes' grace.
- **Pushover**: one alert when a sync error starts or changes, and one on
  recovery.
- **`PUSHOVER_VERBOSE=true`**: also a quiet message after each successful sync
  with changes, listing them by day, time, setting and room, e.g.
  `Su 8-13 - Home (Gym)`. Dry-run changes are listed separately. Syncs without
  changes send nothing.
