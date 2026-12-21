#!/usr/bin/env bash
# Rehearse the next Intentional release and validate the chain's inputs in
# a scratch clone of HEAD.
set -euo pipefail

repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
head=$(git -C "$repo" rev-parse HEAD)
git clone -q --no-local "$repo" "$scratch/clone"
cd "$scratch/clone"
git checkout -q --detach "$head"
export GIT_AUTHOR_NAME="Release rehearsal" GIT_AUTHOR_EMAIL="rehearsal@example.invalid"
export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME" GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"

chain=.github/actions/intentional-release
bash "$chain/cut/hooks.sh" . direct

if [ -z "$(git tag --list '[0-9]*.[0-9]*.[0-9]*')" ]; then
  intentional tag --baseline --version menagerie=0.0.0 >/dev/null
fi
intentional check
if [ -z "$(git ls-files '.intentional/intents/*.md')" ]; then
  echo "nothing to release at $head: no pending intents"
  exit 0
fi

echo "rehearsing the release of $head in $scratch/clone"
plan=$scratch/release-plan.json
intentional plan >"$plan"
release=$(jq -er '[.tags[] | select(.role == "primary")] | sort_by(.release_unit) | .[0].name' "$plan")
intentional apply
git add --all
git commit -q -m "chore(release): $release"
intentional tag --plan "$plan"
git diff --stat HEAD~1 HEAD
GITHUB_OUTPUT=/dev/null bash "$chain/describe/describe.sh" "$release" "$scratch/describe"
