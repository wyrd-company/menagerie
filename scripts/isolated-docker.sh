#!/usr/bin/env bash
# A disposable, test-owned Docker daemon for Menagerie's live suites.
#
#   isolated-docker.sh up <state> [owner]                 start the daemon and the runner
#   isolated-docker.sh build <state> [build args...]      docker build the repository on the daemon
#   isolated-docker.sh shell <state> <script>             run a shell script in the runner
#   isolated-docker.sh run <state> [-d LOG] [-c FILE]... [-e NAME=VALUE]... <binary> [args...]
#                                                         run a test binary in the runner, with -d
#                                                         on its own, its output in the runner's LOG
#   isolated-docker.sh down <state> [owner]               remove what up created
#
# The daemon is a docker:dind container with its own data root, BuildKit
# and network namespace; nothing here builds on or changes the ambient
# daemon's images. The runner shares the daemon's network namespace, so a
# port a test publishes on 127.0.0.1 is the daemon's loopback too. One named
# volume is mounted at /menagerie-work in both, and TMPDIR points into it, so
# the bind mounts a test asks the daemon for resolve to the same paths. The
# runner image carries glibc, libcurl and git for the template service
# binary, Toha's file transport and the test Git hosts.
#
# DIND_REGISTRY_MIRROR, when set, is a Docker Hub mirror for the daemon, so
# that Docker Hub's anonymous pull limit does not end a run; images pinned by
# digest are the same through a mirror.
#
# DIND_PUBLISH, when set, is a space-separated list of ports that up
# publishes from the daemon's network namespace on the caller's 127.0.0.1,
# each at the same number, so a browser here reaches a service that listens
# there on every address.
#
# DIND_HOSTNAME, when set, is what the daemon calls its host.
#
# DIND_PEERS, when set, is a space-separated list of the <state> folders of
# daemons that are up. The runner then has the work volume of each at
# /menagerie-peers/ and the folder's name, with the socket of its daemon in
# it, docker.sock, so one test drives several hosts. Take the peers down
# after this one.
#
# <state> is a folder that records the owned container and volume names.
# down removes only objects that carry this run's label, and it is safe to
# repeat. A caller that cleans up unconditionally passes the same [owner]
# token to up and down: down then acts only on the run that up started for
# that token, so a refused up never removes another invocation's run. Anonymous pulls only: DOCKER_CONFIG is an empty file for every
# docker command here.
set -euo pipefail

dind_image=${DIND_IMAGE:-docker:29.10.2-dind@sha256:2e5afaf0dca61bfd7da2939d4d446772b9fdcd2f9da0d18a4613d4a454dfb30c}
runner_image=${RUNNER_IMAGE:-ghcr.io/wyrd-company/devcontainers/base:noble@sha256:6fb227d8d6e2c454cb55e6875266be002621858b0b0de56fdae326467f48c7a9}
work=/menagerie-work
# Test-only bound on the daemon's start; it listened in under 5 s on the
# shared host and on CI.
ready_attempts=${DIND_READY_ATTEMPTS:-60}

usage() {
  sed -n '2,11p' "$0" >&2
  exit 2
}

[ $# -ge 2 ] || usage
cmd=$1 state=$2
shift 2

DOCKER_CONFIG=$(mktemp -d)
export DOCKER_CONFIG
printf '{}\n' >"$DOCKER_CONFIG/config.json"
trap 'rm -rf "$DOCKER_CONFIG"' EXIT

dind_exec() { docker exec "$(cat "$state/run")-dind" docker -H tcp://127.0.0.1:2375 "$@"; }

case "$cmd" in
  up)
    mkdir -p "$state"
    if [ -s "$state/run" ]; then
      echo "$state already records run $(cat "$state/run"); run down first" >&2
      exit 1
    fi
    run="menagerie-test-$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n')"
    if [ $# -ge 1 ]; then echo "$1" >"$state/owner"; else rm -f "$state/owner"; fi
    echo "$run" >"$state/run"
    labels=(--label menagerie-test=isolated-docker --label "menagerie-test-run=$run")
    docker volume create "${labels[@]}" "$run-work" >/dev/null
    publish=()
    for port in ${DIND_PUBLISH:-}; do
      case "$port" in '' | *[!0-9]*) echo "DIND_PUBLISH holds $port, not a port" >&2; exit 2 ;; esac
      publish+=(-p "127.0.0.1:$port:$port")
    done
    peers=()
    for peer in ${DIND_PEERS:-}; do
      peers+=(-v "$(cat "$peer/run")-work:/menagerie-peers/$(basename "$peer")")
    done
    docker run -d --privileged --name "$run-dind" "${labels[@]}" -e DOCKER_TLS_CERTDIR= \
      ${DIND_HOSTNAME:+--hostname "$DIND_HOSTNAME"} \
      "${publish[@]}" -v "$run-work:$work" "$dind_image" \
      dockerd --host tcp://127.0.0.1:2375 --host unix:///var/run/docker.sock --host "unix://$work/docker.sock" \
      ${DIND_REGISTRY_MIRROR:+--registry-mirror "$DIND_REGISTRY_MIRROR"} >/dev/null
    for ((i = 0; i < ready_attempts; i++)); do
      dind_exec version >/dev/null 2>&1 && break
      sleep 1
    done
    dind_exec version --format 'daemon {{.Server.Version}} api {{.Server.APIVersion}}' || {
      docker logs "$run-dind" 2>&1 | tail -20
      exit 1
    }
    dind_exec info --format 'driver {{.Driver}} {{json .DriverStatus}} mirrors {{json .RegistryConfig.Mirrors}}'
    # This runner starts sleep directly and has no s6 services to check.
    docker run -d --name "$run-runner" "${labels[@]}" --network "container:$run-dind" --no-healthcheck \
      -v "$run-work:$work" "${peers[@]}" --entrypoint sleep "$runner_image" infinity >/dev/null
    docker exec "$run-runner" mkdir -p "$work/tmp" "$work/bin"
    docker inspect "$run-dind" --format 'dind image {{.Config.Image}} {{.Image}}'
    docker inspect "$run-runner" --format 'runner image {{.Config.Image}} {{.Image}}'
    echo "run $run"
    ;;
  build)
    repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
    # The build context is the checkout's tracked and unignored files, as
    # .dockerignore then filters them; build output on disk never enters.
    # A local --output dest under /menagerie-work is visible to the runner.
    (cd "$repo" && git ls-files -z --cached --others --exclude-standard |
      tar --null --no-recursion -T - -cf -) |
      docker exec -i "$(cat "$state/run")-dind" docker build --progress plain "$@" -
    ;;
  shell)
    [ $# -eq 1 ] || usage
    docker exec -w / "$(cat "$state/run")-runner" sh -c "$1"
    ;;
  run)
    run=$(cat "$state/run")
    envs=(-e DOCKER_HOST=tcp://127.0.0.1:2375 -e HOME=/root -e "TMPDIR=$work/tmp")
    log=
    while [ $# -gt 0 ]; do
      case "$1" in
        -d) log=$2; shift 2 ;;
        -c) docker cp "$2" "$run-runner:$work/bin/$(basename "$2")" >/dev/null; shift 2 ;;
        -e) envs+=(-e "$2"); shift 2 ;;
        *) break ;;
      esac
    done
    [ $# -ge 1 ] || usage
    bin=$1
    shift
    docker cp "$bin" "$run-runner:$work/bin/$(basename "$bin")" >/dev/null
    if [ -n "$log" ]; then
      # shellcheck disable=SC2016 # the runner's shell expands these
      docker exec -d "${envs[@]}" -w / "$run-runner" sh -c 'log=$1; shift; exec "$@" >"$log" 2>&1' sh "$log" "$work/bin/$(basename "$bin")" "$@"
      exit 0
    fi
    docker exec "${envs[@]}" -w / "$run-runner" "$work/bin/$(basename "$bin")" "$@"
    ;;
  down)
    [ -s "$state/run" ] || exit 0
    run=$(cat "$state/run")
    if [ $# -ge 1 ] && [ "$(cat "$state/owner" 2>/dev/null)" != "$1" ]; then
      echo "$state holds run $run of another invocation; leaving it"
      exit 0
    fi
    # What carries this run's label is listed: a Docker that does not answer is an
    # error then, and does not say that nothing is there. The record stays.
    label="label=menagerie-test-run=$run"
    { containers=$(docker ps -aq --filter "$label") && volumes=$(docker volume ls -q --filter "$label"); } || {
      echo "Docker does not say what is left of run $run; $state keeps its record, so run down again" >&2
      exit 1
    }
    for id in $containers; do docker rm -fv "$id" >/dev/null; done
    for id in $volumes; do docker volume rm "$id" >/dev/null; done
    rm -f "$state/run" "$state/owner"
    echo "removed run $run"
    ;;
  *) usage ;;
esac
