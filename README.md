<img src="assets/icon.svg" width="64" height="64" alt="">

# PlanningBee

Keeps ecobee SmartBuildings thermostat schedules in step with room bookings in
Planning Center Calendar: warmup before an event, comfort during it, Sleep
overnight and Away otherwise. Weekly defaults cover regular times that aren't on
the calendar.

See [Configuration](docs/configuration.md) for the rooms file, scheduling rules,
passcode locking and monitoring.

## How it works

At startup, and hourly from 08:00 to 20:00 local time, PlanningBee:

1. reads the next 8 days of room bookings from Planning Center, with setup,
   teardown and event tags;
2. reads each managed thermostat's state, comfort settings and schedule from
   ecobee;
3. plans today and the next six days in half-hour blocks (on a Thursday,
   through Wednesday);
4. writes the blocks that differ, leaving events in progress alone. Thermostats
   not named with `--not-dry` are dry runs: changes are only logged.

Five minutes after writing, it [checks that the changes stuck](docs/configuration.md#checking-that-changes-stick).
Thermostats not in the rooms file are never touched.

## Deploy

1. Copy `deploy/planningbee.env.example` to `deploy/planningbee.env` and
   `deploy/planningbee.yaml.example` to `deploy/planningbee.yaml`, and edit
   both. Git ignores the copies.
2. Build and start the container:

```sh
./build_and_deploy.sh                          # dry run
./build_and_deploy.sh --not-dry=Gym            # change only the Gym
./build_and_deploy.sh --not-dry="Gym,Sanctuary Front North"
./build_and_deploy.sh --not-dry=all            # every thermostat in the rooms file
./build_and_deploy.sh --engine docker my-host  # choose the engine; deploy over SSH
```

The default engine is the first working one of Apple container, podman and
docker. The rooms file is built into the image, so redeploy after changing it.

## Environment

| Variable | Notes |
|---|---|
| `PCO_APP_ID`, `PCO_SECRET` | Planning Center Personal Access Token with Calendar access. Required |
| `ECOBEE_CLIENT_ID`, `ECOBEE_CLIENT_SECRET` | SmartBuildings API credentials. Required |
| `PLANNINGBEE_TIMEZONE` | e.g. `America/Chicago`. Required |
| `PLANNINGBEE_ROOMS` | Rooms file. Default `planningbee.yaml`; image: `/config/planningbee.yaml` |
| `PLANNINGBEE_TOKEN_FILE` | Keeps the ecobee token across restarts. Image: `/data/ecobee-token.json` |
| `THERMOSTAT_PASSCODE` | 4 digits, for [passcode locking](docs/configuration.md#passcode-locking) |
| `HEALTHCHECK` | healthchecks.io ping URL |
| `PUSHOVER_TOKEN`, `PUSHOVER_USER` | Pushover alerts; set both or neither |
| `PUSHOVER_VERBOSE` | `true` also sends a message after every successful sync with changes |

The PCO, ecobee, Pushover and passcode values can instead be read from a file
named in `NAME_FILE`, e.g. `PCO_SECRET_FILE`.

Flags: `--not-dry=<names|all>`, `--once`, `--print-plan`, `--debug`.

## Develop

Go 1.26, or use the container:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.26-alpine go test ./...
```

One dry-run sync, without alerts or health pings:

```sh
docker run --rm -v "$PWD":/src -w /src --env-file deploy/planningbee.env \
  -e PUSHOVER_TOKEN= -e PUSHOVER_USER= -e HEALTHCHECK= \
  -e PLANNINGBEE_ROOMS=deploy/planningbee.yaml -e PLANNINGBEE_TOKEN_FILE=.token-cache.json \
  golang:1.26-alpine go run ./cmd/planningbee --once --print-plan
```

```
cmd/planningbee/    flags and sync loop
deploy/             example rooms and environment files
internal/config/    environment variables
internal/rooms/     rooms file
internal/pco/       Planning Center client (read-only)
internal/ecobee/    ecobee client: tokens, write guard and spacing, weather
internal/plan/      bookings -> desired week
internal/passcode/  passcode locking
internal/syncer/    one sync: read, plan, diff, write, verify
internal/notify/    healthchecks.io and Pushover
```

## ecobee API limits

[ecobee's guidance](https://docs.sb.ecobee.com/docs/api-best-practices), and how
the client follows it:

| Guidance | Client |
|---|---|
| Wait for each response; 2-3 connections at most | One request at a time |
| Poll at most every 5 minutes | Hourly syncs; follow-ups wait 5 minutes |
| Stay within the `x-ratelimit-*` response headers (75/s, 750/min, 15,000/h in December 2026) | Far below them |
| Back off exponentially when retrying | Network errors, 429 and 5xx only |
| Request a token only when the old one has expired; at most 120 per 2 hours | Token saved and reused; at most one request per 10 minutes, never retried |

ecobee accepts back-to-back writes to a thermostat but loses some, and documents
no safe interval. The client leaves 5 seconds between them (`WriteInterval`).

The client refuses writes to thermostats not named with `--not-dry`.
