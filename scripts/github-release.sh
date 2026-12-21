#!/usr/bin/env bash
# Publish the GitHub Release for RELEASE_TAG after the release chain promotes
# the image. The chain stages its draft with CHANGELOG.md notes. Keep them
# when publishing, and keep an already published release on a retry.
set -euo pipefail

tag=${RELEASE_TAG:?}
release_tags='[0-9]*.[0-9]*.[0-9]*'

fail() {
  echo "::error::$1" >&2
  exit 1
}

# release_state <tag>: absent, draft or published. Any other answer from
# GitHub fails, so that a failed read does not count as a missing Release.
release_state() {
  local answer
  if answer=$(gh release view "$1" --json isDraft --jq .isDraft 2>&1); then
    case $answer in
      true) echo draft ;;
      false) echo published ;;
      *) fail "unexpected answer for the GitHub Release of $1: $answer" ;;
    esac
  elif [ "$answer" = "release not found" ]; then
    echo absent
  else
    fail "cannot read the GitHub Release of $1: $answer"
  fi
}

# notes <tag>: the body of the tag's section in the tag's own CHANGELOG.md.
notes() {
  local changelog text
  changelog=$(git show "refs/tags/$1:CHANGELOG.md") || fail "tag $1 has no CHANGELOG.md"
  text=$(awk -v heading="## $1" '$0 == heading { found = 1; next } /^## / { found = 0 } found' <<<"$changelog" | sed '/./,$!d')
  [ -n "$text" ] || fail "CHANGELOG.md at tag $1 has no notes for $1"
  printf '%s\n' "$text"
}

# is_latest <tag>: true unless a higher release tag exists, so that delivering
# an older tag again does not take Latest from a newer Release.
is_latest() {
  if [ "$(git tag --list "$release_tags" | sort -V | tail -n 1)" = "$1" ]; then echo true; else echo false; fi
}

publish() {
  local state text latest
  state=$(release_state "$tag")
  case $state in
    published)
      echo "the GitHub Release of $tag is already published"
      return
      ;;
    draft)
      latest=$(is_latest "$tag")
      gh release edit "$tag" --draft=false --latest="$latest"
      ;;
    absent)
      text=$(notes "$tag")
      latest=$(is_latest "$tag")
      gh release create "$tag" --verify-tag --title "$tag" --latest="$latest" --notes-file - <<<"$text"
      ;;
  esac
  echo "published the GitHub Release of $tag"
}

publish
