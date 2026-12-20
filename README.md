<img src="assets/icon.svg" width="64" height="64" alt="">

# PlanningBee

Keeps ecobee SmartBuildings thermostat schedules in step with room bookings
in Planning Center Calendar: warm-up before an event, comfort during it,
Sleep overnight, and Away the rest of the time.

- [Configuration](docs/configuration.md): the rooms file, how blocks are chosen, rollout
- [`deploy/planningbee.yaml`](deploy/planningbee.yaml): the live rooms file

## How it works

Every hour on the hour from 08:00 to 20:00 (church time, every day), and once
at startup during those hours, PlanningBee:

1. reads Planning Center room bookings for the next 8 days, including their
   setup and teardown times and event tags (approval status doesn't matter;
   canceled events are ignored);
2. reads each managed thermostat's HVAC mode, temperature, comfort settings
   and weekly schedule from ecobee;
3. plans the next 168 hours as 336 half-hour blocks, and
4. writes the blocks that differ, or, for thermostats not enabled with
   `--not-dry`, only logs them. Blocks of an event already in progress
   (setup, event or teardown) are never changed.

Thermostats not listed in the rooms file are never touched. After each sync
it pings `HEALTHCHECK` (healthchecks.io; `/fail` on errors) and, on errors,
sends a Pushover alert (once per distinct error, plus a recovery message).

## Rolling out

```sh
./build_and_deploy.sh                          # dry run: log only
./build_and_deploy.sh --not-dry=Gym            # change only the Gym
./build_and_deploy.sh --not-dry="Gym,Sanctuary Front North"
./build_and_deploy.sh --not-dry=all            # every thermostat in the rooms file
```

## Layout

```
cmd/planningbee/    main: flags, hourly loop
deploy/             rooms file, env file template
internal/config/    environment variables
internal/rooms/     rooms file: parsing and validation
internal/pco/       Planning Center Calendar client (read-only)
internal/ecobee/    ecobee SmartBuildings client (token reuse, write guard)
internal/plan/      bookings -> desired week (pure, heavily tested)
internal/syncer/    one sync: read, plan, diff, write or log
internal/notify/    healthchecks.io pings and Pushover alerts
```

## Develop

Go 1.26. Without a local Go, use the container:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.26-alpine go test ./...
```

Run one dry-run sync with the credentials in `deploy/planningbee.env`
(`*.env` is git-ignored), with alerts and health pings turned off:

```sh
docker run --rm -v "$PWD":/src -w /src --env-file deploy/planningbee.env \
  -e PUSHOVER_TOKEN= -e PUSHOVER_USER= -e HEALTHCHECK= \
  -e PLANNINGBEE_ROOMS=deploy/planningbee.yaml -e PLANNINGBEE_TOKEN_FILE=.token-cache.json \
  golang:1.26-alpine go run ./cmd/planningbee --once --print-plan
```

| Variable | Notes |
|---|---|
| `PCO_APP_ID`, `PCO_SECRET` | Planning Center Personal Access Token (Calendar access) |
| `ECOBEE_CLIENT_ID`, `ECOBEE_CLIENT_SECRET` | SmartBuildings API credentials |
| `PLANNINGBEE_TIMEZONE` | e.g. `America/Chicago` |
| `PLANNINGBEE_ROOMS` | rooms file (YAML); default `planningbee.yaml` (image: `/config/planningbee.yaml`) |
| `PLANNINGBEE_TOKEN_FILE` | keeps the ecobee token across restarts (image: `/data/ecobee-token.json`) |
| `HEALTHCHECK` | healthchecks.io ping URL, optional |
| `PUSHOVER_TOKEN`, `PUSHOVER_USER` | Pushover alerts, optional |
| `PUSHOVER_VERBOSE` | `true` to also send a message after every successful sync |

The PCO, ecobee and Pushover values may instead be given as a file path in
`NAME_FILE` (e.g. `PCO_SECRET_FILE`).

Flags: `--not-dry=<names|all>`, `--once`, `--print-plan`, `--debug`.

## ecobee API care

ecobee allows 120 tokens per 2 hours, calls more than one a minute improper,
and may suspend clients that fetch one per call. The client:

- reuses one token for every call and saves it, so restarts reuse it too;
- requests a new one only when it has none, or after exactly
  `401 {"exp": "token expired"}`, never proactively;
- never retries `/token`, and never retries other 401s;
- requests at most one token per 10 minutes, even across restarts.

Requests are sequential (one connection), syncs are hourly, and the only
write (`PATCH .../schedule`) is refused in code for any thermostat not named
with `--not-dry`.
