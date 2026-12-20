#!/usr/bin/env bash
# Builds the PlanningBee image and (re)starts its container, on this Mac or
# on another one over SSH. Adapted from planning-center-kiosk.
#
#   ./build_and_deploy.sh [--engine <cmd>] [--not-dry=<thermostats>] [ssh-host]
#
# Without --not-dry the service only logs what it would change (dry run).
# --not-dry takes thermostat names, comma-separated, or "all"; quote names
# with spaces: --not-dry="Gym,Sanctuary Front North".
#
# The image is built on the target with the first working engine of:
# Apple container, podman, docker. --engine picks one instead.
# Runtime settings come from deploy/planningbee.env; rooms from
# deploy/planningbee.yaml (built into the image).
set -euo pipefail

# Non-interactive SSH sessions on macOS have a minimal PATH.
PATH=/usr/local/bin:/opt/homebrew/bin:/opt/podman/bin:$PATH

NAME=planningbee
IMAGE=planningbee:latest
VOLUME=planningbee-data
ENV_FILE=deploy/planningbee.env
ROOMS_FILE=deploy/planningbee.yaml
engine=""   # the engine command; set by --engine or pick_engine
not_dry=""  # value for the service's --not-dry flag

die() { echo "build_and_deploy: $*" >&2; exit 1; }
log() { echo "==> $*"; }

usage() { echo "usage: $0 [--engine <cmd>] [--not-dry=<thermostats>] [ssh-host]" >&2; exit 2; }

engine_kind() { basename "$1"; }

engine_works() {
  command -v "$1" >/dev/null 2>&1 || return 1
  case $(engine_kind "$1") in
    container) "$1" system status ;;
    podman | docker) "$1" info ;;
    *) return 1 ;;
  esac >/dev/null 2>&1
}

pick_engine() {
  if [[ -n $engine ]]; then
    case $(engine_kind "$engine") in
      container | podman | docker) ;;
      *) die "--engine $engine: must be container, podman or docker (or a path to one)" ;;
    esac
    engine_works "$engine" || die "$engine is not installed or not running"
    return
  fi
  local e
  for e in container podman docker; do
    engine_works "$e" && { engine=$e; return; }
  done
  die "no working container engine (tried container, podman, docker); is one installed and started?"
}

deploy_remote() {
  local host=$1 dir rc=0
  dir=$(ssh "$host" mktemp -d) || die "can't reach $host"
  log "Copying source to $host:$dir"
  COPYFILE_DISABLE=1 tar -c --exclude-vcs --exclude ./bin --exclude ./creds.env --exclude ./.token-cache.json -f - . |
    ssh "$host" tar -x -C "$dir" -f -
  # shellcheck disable=SC2029 # values are quoted here, on purpose
  ssh "$host" "cd $(printf %q "$dir") &&
    PLANNINGBEE_VERSION=$(printf %q "$VERSION") \
    bash build_and_deploy.sh ${engine:+--engine $(printf %q "$engine")} \
      --not-dry=$(printf %q "$not_dry")" || rc=$?
  ssh "$host" rm -rf "$dir"
  return "$rc"
}

deploy_local() {
  local kind i
  pick_engine
  kind=$(engine_kind "$engine")

  log "Building $IMAGE ($VERSION) with $engine"
  local build=(build -t "$IMAGE" --build-arg "VERSION=$VERSION")
  [[ $kind == podman ]] && build+=(--format docker)
  "$engine" "${build[@]}" .

  log "Replacing the $NAME container"
  "$engine" rm -f "$NAME" >/dev/null 2>&1 || true
  if ! "$engine" volume inspect "$VOLUME" >/dev/null 2>&1; then
    "$engine" volume create "$VOLUME" >/dev/null
    # Apple container's volumes start out root-owned; the service runs as nonroot.
    if [[ $kind == container ]]; then
      "$engine" run --rm -v "$VOLUME:/data" docker.io/library/busybox:1.37 \
        chown 65532:65532 /data >/dev/null
    fi
  fi
  local run=(run -d --name "$NAME" --env-file "$ENV_FILE" -v "$VOLUME:/data" --read-only)
  [[ $kind != container ]] && run+=(--restart unless-stopped --security-opt no-new-privileges)
  local args=()
  [[ -n $not_dry ]] && args+=("--not-dry=$not_dry")
  # ${args[@]+...}: bash 3.2 (macOS) treats an empty array as unset under set -u.
  "$engine" "${run[@]}" "$IMAGE" ${args[@]+"${args[@]}"} >/dev/null

  # The service exits at once on bad configuration, so check it's still up.
  sleep 5
  if "$engine" logs "$NAME" 2>&1 | grep -q '"msg":"exiting"'; then
    "$engine" logs "$NAME" 2>&1 | tail -20 >&2
    die "the service stopped; logs are above"
  fi
  "$engine" image prune -f >/dev/null 2>&1 || "$engine" image prune >/dev/null 2>&1 || true
  log "Running ($([[ -n $not_dry ]] && echo "live: $not_dry" || echo "dry run")); follow with: $engine logs -f $NAME"
}

main() {
  local host=localhost
  while (($#)); do
    case $1 in
      --engine) (($# >= 2)) || usage; engine=$2; shift 2 ;;
      --engine=*) engine=${1#--engine=}; shift ;;
      --not-dry=*) not_dry=${1#--not-dry=}; shift ;;
      -h | --help) usage ;;
      -*) echo "build_and_deploy: unknown option $1" >&2; usage ;;
      *) host=$1; shift ;;
    esac
  done
  cd "$(dirname "$0")"
  [[ -f $ENV_FILE ]] || die "$ENV_FILE is missing; copy it from $ENV_FILE.example"
  [[ -f $ROOMS_FILE ]] || die "$ROOMS_FILE is missing; see deploy/planningbee.yaml.example"
  VERSION=${PLANNINGBEE_VERSION:-$(git describe --always --dirty 2>/dev/null || echo dev)}
  if [[ $host == localhost ]]; then
    deploy_local
  else
    deploy_remote "$host"
  fi
}

main "$@"
