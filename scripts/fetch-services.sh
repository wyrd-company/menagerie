#!/usr/bin/env bash
# Download the released executables that the acceptance runs start, Wyrwood
# (WYRWOOD_VERSION) and OpenBao's bao (OPENBAO_VERSION), into <folder>, each
# checked against its release's checksums (Linux amd64).
#
#   fetch-services.sh <folder>
set -euo pipefail
: "${1:?usage: fetch-services.sh <folder>}" "${WYRWOOD_VERSION:?set WYRWOOD_VERSION}" "${OPENBAO_VERSION:?set OPENBAO_VERSION}"
mkdir -p "$1"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

# fetch <url base> <archive> <checksums> <member>
fetch() {
  curl -fsSL -o "$dir/$2" "$1/$2"
  curl -fsSL -o "$dir/$3" "$1/$3"
  (cd "$dir" && grep " $2\$" "$3" | sha256sum -c -)
  tar -xzf "$dir/$2" -C "$folder" "$4"
}
folder=$(realpath "$1")
fetch "https://github.com/wyrd-company/wyrwood/releases/download/$WYRWOOD_VERSION" \
  "wyrwood_${WYRWOOD_VERSION}_linux_x86_64.tar.gz" SHA256SUMS wyrwood
fetch "https://github.com/openbao/openbao/releases/download/v$OPENBAO_VERSION" \
  "openbao_${OPENBAO_VERSION}_linux_amd64.tar.gz" checksums.txt bao
