#!/usr/bin/env bash
# isolated-docker.sh down removes only what its own invocation created.
# 1. Foreign objects named exactly like a run's daemon, runner and volume,
#    but without the run's label, survive down.
# 2. A Task suite started while another run holds its state folder fails
#    without touching that run.
# The runner also needs to disable the image's s6 health check because it starts sleep.
# This test owns, and removes, every object it creates.
set -euo pipefail

script=$(dirname "$0")/isolated-docker.sh
state=$(mktemp -d)
run="menagerie-test-foreign$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
DOCKER_CONFIG=$(mktemp -d)
export DOCKER_CONFIG
printf '{}\n' >"$DOCKER_CONFIG/config.json"
cleanup() {
  docker rm -f "$run-dind" "$run-runner" >/dev/null 2>&1 || true
  docker volume rm "$run-work" >/dev/null 2>&1 || true
  rm -rf "$state" "$DOCKER_CONFIG"
}
trap cleanup EXIT

image=${FOREIGN_IMAGE:-busybox:1.38@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4}
docker volume create "$run-work" >/dev/null
docker create --name "$run-dind" --label menagerie-test=isolated-docker "$image" true >/dev/null
docker create --name "$run-runner" "$image" true >/dev/null
echo "$run" >"$state/run"

"$script" down "$state"
survivors=0
for kind in "container $run-dind" "container $run-runner" "volume $run-work"; do
  if docker "${kind%% *}" inspect "${kind#* }" >/dev/null 2>&1; then
    survivors=$((survivors + 1))
  else
    echo "FAIL down removed foreign ${kind}" >&2
  fi
done
[ "$survivors" -eq 3 ] || exit 1
[ ! -e "$state/run" ] || { echo "FAIL down kept the state" >&2; exit 1; }
echo "ok   down kept 3 foreign objects named like its run's"

repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
scratch=$(mktemp -d)
active=$scratch/docker
cleanup_active() {
  [ ! -s "$active/run" ] || "$script" down "$active" >/dev/null 2>&1 || true
  rm -rf "$scratch"
}
trap 'cleanup_active; cleanup' EXIT
"$script" up "$active" >/dev/null
held=$(cat "$active/run")
if [ "$(docker container inspect --format '{{json .Config.Healthcheck.Test}}' "$held-runner")" != '["NONE"]' ]; then
  echo "FAIL the runner inherited the image's health check" >&2
  exit 1
fi
if MENAGERIE_SCRATCH=$scratch task -d "$repo" test:docker >"$scratch/second.log" 2>&1; then
  echo "FAIL a second test:docker on a held state folder succeeded" >&2
  exit 1
fi
grep -q 'already records run' "$scratch/second.log" || { echo "FAIL the second invocation failed for another reason" >&2; cat "$scratch/second.log" >&2; exit 1; }
for name in "$held-dind" "$held-runner"; do
  [ "$(docker container inspect --format '{{.State.Running}}' "$name" 2>/dev/null)" = true ] || { echo "FAIL the second invocation stopped $name" >&2; exit 1; }
done
docker volume inspect "$held-work" >/dev/null 2>&1 || { echo "FAIL the second invocation removed $held-work" >&2; exit 1; }
[ "$(cat "$active/run")" = "$held" ] || { echo "FAIL the second invocation changed the held state" >&2; exit 1; }
echo "ok   a refused test:docker left the held run's daemon, runner and volume"
