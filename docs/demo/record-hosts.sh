#!/usr/bin/env bash
# Record the published host screenshots and takeover animation on a fresh rig.
# task demo:hosts starts the rig and calls this script with its scratch path.
set -euo pipefail
scratch=$(realpath "$1")
repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
out=$(mktemp -d "$scratch/hosts-docs.XXXXXX")
MENAGERIE_HOSTS_DOC_OUTPUT="$out" "$repo/scripts/hosts-rig.sh" browser "$scratch"
video=$(find "$out/video" -name '*.webm' -print -quit)
[ -n "$video" ] || { echo "the hosts run recorded no video" >&2; exit 1; }
ffmpeg -loglevel error -y -i "$video" \
  -vf "fps=5,scale=720:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=64:stats_mode=diff[p];[b][p]paletteuse=dither=bayer:bayer_scale=5:diff_mode=rectangle" \
  "$out/hosts-demo.gif"
gifsicle -O3 --lossy=100 "$out/hosts-demo.gif" -o "$repo/docs/user/assets/hosts-demo.gif"
for shot in hosts-add hosts-add-existing hosts-approval hosts-takeover hosts-followup hosts-remove-copy workspaces-by-host workspace-choose-host move-plan move-running; do
  magick "$out/frames/$shot.png" -strip -colors 256 "PNG8:$repo/docs/user/assets/$shot.png"
done
