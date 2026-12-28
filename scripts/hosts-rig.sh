#!/usr/bin/env bash
# A controller and the agents of two hosts from the built image, each host
# with a disposable Docker daemon of its own.
#
#   hosts-rig.sh up <scratch>                 start the daemons, build the image, start the rig
#   hosts-rig.sh scenario <scratch> [REGEXP]  run the scenarios whose tests match, by default all
#   hosts-rig.sh show <scratch>               leave workspaces on both hosts and say how to look
#   hosts-rig.sh sign-in <scratch>            print a new one-time link that signs a manager in
#   hosts-rig.sh logs <scratch>               save the logs of the three Menageries in <scratch>/logs
#   hosts-rig.sh down <scratch>               remove everything up made
#
# Up starts three scripts/isolated-docker.sh daemons: one for each host, and
# one for the controller with what both hosts need. TestHostsRig
# (backend/cmd/menagerie/hosts_rig_test.go) says what runs where, and keeps
# the services open in the third daemon's runner. It ends with the two agents
# waiting for an approval. A scenario is a test in hosts_test.go, a process of
# its own that reads what the rig says of itself. To add one, add a test
# named TestHosts...; it finds the hosts approved or approves them itself.
#
# The site and Pocket ID are published on this machine's 127.0.0.1, at
# MENAGERIE_HOSTS_PORT and MENAGERIE_HOSTS_POCKETID_PORT. A browser elsewhere
# needs both ports forwarded at the same numbers, because the sign-in uses
# these addresses. WYRWOOD_VERSION, OPENBAO_VERSION and
# MENAGERIE_XOLOTL_IMAGE name the releases that run. Nothing here reads a
# credential: every key, token and password is generated.
set -euo pipefail
cmd=${1:-} scratch=$(realpath -m "${2:?usage: hosts-rig.sh up|scenario|show|sign-in|logs|down <scratch>}")
repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
isolated=$repo/scripts/isolated-docker.sh
port=${MENAGERIE_HOSTS_PORT:-18650}
pocket=${MENAGERIE_HOSTS_POCKETID_PORT:-18652}
hosts="host-a host-b"
controller=$scratch/controller
info=/menagerie-work/rig.json
log=/menagerie-work/rig.log
image=menagerie:test
# Test-only bound on the services' start, a second apart. It took under two
# minutes on the shared host.
ready_attempts=${MENAGERIE_HOSTS_READY_ATTEMPTS:-600}

# value <member>: a member of what the rig says of itself.
value() { "$isolated" shell "$controller" "cat $info" | node -e 'let s = ""; process.stdin.on("data", (d) => (s += d)).on("end", () => console.log(JSON.parse(s)[process.argv[1]]))' "$1"; }

run_tests() { # run_tests <regexp>
  "$isolated" run "$controller" -e "MENAGERIE_RIG_INFO=$info" "$scratch/hosts.test" \
    -test.run "$1" -test.v -test.count=1 -test.timeout 20m
}

case "$cmd" in
  up)
    # The owner is there from the first daemon on, so also after an up that failed.
    [ ! -s "$scratch/owner" ] || { echo "$scratch holds a rig, or what is left of one that did not start; run down first" >&2; exit 2; }
    mkdir -p "$scratch/logs"
    od -An -N8 -tx1 /dev/urandom | tr -d ' \n' >"$scratch/owner"
    owner=$(cat "$scratch/owner")
    # What needs no daemon is made while they start and the image builds.
    "$repo/scripts/fetch-services.sh" "$scratch/bin" >"$scratch/logs/binaries.txt" & fetched=$!
    (cd "$repo" && CGO_ENABLED=0 go test -c -tags 'pocketid browser image acceptance' -o "$scratch/hosts.test" ./backend/cmd/menagerie/) & compiled=$!
    peers=()
    for host in $hosts; do
      DIND_HOSTNAME=$host "$isolated" up "$scratch/$host" "$owner"
      peers+=("$scratch/$host")
    done
    DIND_PEERS="${peers[*]}" DIND_PUBLISH="$port $pocket" "$isolated" up "$controller" "$owner"
    "$isolated" build "$controller" -t "$image" --build-arg VERSION=0.0.0-rig >"$scratch/logs/image-build.log" 2>&1 ||
      { tail -30 "$scratch/logs/image-build.log"; exit 1; }
    wait "$fetched"
    wait "$compiled"
    "$isolated" run "$controller" -d "$log" -c "$scratch/bin/wyrwood" -c "$scratch/bin/bao" \
      -e "MENAGERIE_IMAGE=$image" -e MENAGERIE_WYRWOOD=/menagerie-work/bin/wyrwood -e MENAGERIE_BAO=/menagerie-work/bin/bao \
      -e "MENAGERIE_XOLOTL_IMAGE=${MENAGERIE_XOLOTL_IMAGE:?set MENAGERIE_XOLOTL_IMAGE}" -e "MENAGERIE_RIG_INFO=$info" \
      -e "MENAGERIE_RIG_PORT=$port" -e "MENAGERIE_RIG_POCKETID_PORT=$pocket" -e "MENAGERIE_RIG_HOSTS=$hosts" \
      "$scratch/hosts.test" -test.run '^TestHostsRig$' -test.v -test.count=1 -test.timeout 0
    for ((i = 0; i < ready_attempts; i++)); do
      if "$isolated" shell "$controller" "test -e $info"; then
        "$isolated" shell "$controller" "cat $log" | grep -E '^ +hosts_rig_test.go.*(the|Pocket ID)' || true
        exit 0
      fi
      if "$isolated" shell "$controller" "grep -qE '^(FAIL|panic)' $log"; then break; fi
      sleep 1
    done
    echo "the rig does not stand after $i s:" >&2
    "$isolated" shell "$controller" "tail -60 $log" >&2
    exit 1
    ;;
  scenario)
    if [ -n "${3:-}" ]; then
      run_tests "$3"
    else
      # The takeover comes first: only while nobody has changed the policy settings of the
      # controller are those of an install taken, and the other scenarios change them.
      run_tests '^TestHostsTakeOver$'
      run_tests '^TestHosts(Approve|Work|Return|Settings)$'
    fi
    ;;
  show)
    run_tests '^TestHostsShow$'
    echo
    echo "The interface is at $(value Site)."
    "$0" sign-in "$scratch"
    ;;
  sign-in)
    echo "Open this link once, which signs you in to Pocket ID as a manager, and then the interface:"
    "$isolated" shell "$controller" "true" # it stands
    docker exec "$(cat "$controller/run")-dind" docker exec "$(value PocketContainer)" /app/pocket-id one-time-access-token sample-manager 2>/dev/null | grep -o 'http[^ ]*/lc/[^ ]*'
    ;;
  logs)
    mkdir -p "$scratch/logs"
    "$isolated" shell "$controller" "cat $log" >"$scratch/logs/rig.log" 2>&1 || true
    docker exec "$(cat "$controller/run")-dind" docker logs menagerie-controller >"$scratch/logs/controller.log" 2>&1 || true
    for host in $hosts; do
      docker exec "$(cat "$scratch/$host/run")-dind" docker logs "menagerie-$host" >"$scratch/logs/$host.log" 2>&1 || true
    done
    echo "$scratch/logs"
    ;;
  down)
    [ -s "$scratch/owner" ] || exit 0
    # The runner of the controller's daemon has the volumes of the hosts.
    for state in "$controller" $(for host in $hosts; do echo "$scratch/$host"; done); do
      "$isolated" down "$state" "$(cat "$scratch/owner")"
    done
    # Only now nothing is left: a down that failed is to be repeated.
    rm -f "$scratch/owner"
    ;;
  *) sed -n '5,10p' "$0" >&2; exit 2 ;;
esac
