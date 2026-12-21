#!/usr/bin/env bash
# Tests for the release and CI scripts. Each case runs the real script: the
# release cases in scratch clones of HEAD with the working tree's scripts
# committed into them. Nothing leaves the scratch folder.
set -uo pipefail

repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
passed=0 failed=0

pass() { passed=$((passed + 1)); echo "ok   $1"; }
failure() { failed=$((failed + 1)); echo "FAIL $1"; }
# expect <name> <status> <pattern> <command...>: the exit status and an output line.
expect() {
  local name=$1 status=$2 pattern=$3 out code
  shift 3
  out=$("$@" 2>&1)
  code=$?
  if [ "$code" -ne "$status" ]; then
    failure "$name: exit $code"
    printf '%s\n' "$out" | sed 's/^/     /'
  elif ! grep -Eq -- "$pattern" <<<"$out"; then
    failure "$name: no line matches /$pattern/"
    printf '%s\n' "$out" | sed 's/^/     /'
  else
    pass "$name"
  fi
}

# The tools these cases run; a missing one fails here by name, not later
# inside a hook.
for tool in git intentional jq yq node python3 task lefthook gofmt rustfmt rumdl; do
  command -v "$tool" >/dev/null || { echo "FAIL $tool is not installed; scripts_test.sh needs it"; exit 1; }
done

git_test() { git -c user.name="Example User" -c user.email=user@example.invalid "$@"; }

# clone_at_head <dir>: a clone of HEAD carrying the working tree's scripts,
# with no release tags or changelogs, docs.yml versions at the baseline and
# one fixture intent in place of the repository's own, so every case starts
# from the same first-release state whatever the repository's pending
# intents, tags and changelog are.
clone_at_head() {
  git clone -q --no-local "$repo" "$1"
  git -C "$1" checkout -q --detach "$(git -C "$repo" rev-parse HEAD)"
  git -C "$1" tag --list | xargs -r git -C "$1" tag -d >/dev/null
  git -C "$1" for-each-ref --format='%(refname:short)' refs/heads | xargs -r git -C "$1" branch -q -D
  cp "$repo"/scripts/*.sh "$1/scripts/"
  # The published versions in docs.yml are projection evidence for the
  # baseline, so a first-release state starts them at the baseline.
  yq -i '.products.menagerie.version = "0.0.0" | .products.menagerie.docs-version = "0.0.0"' "$1/docs/user/docs.yml"
  git -C "$1" add scripts docs/user/docs.yml
  git -C "$1" ls-files -z '.intentional/intents/*.md' | xargs -r -0 git -C "$1" rm -q
  git -C "$1" rm -q --ignore-unmatch CHANGELOG.md docs/user/CHANGELOG.md
  (cd "$1" && intentional add --release-unit menagerie:major --message "A fixture change." >/dev/null)
  git -C "$1" add .intentional/intents
  git_test -C "$1" commit -q -m "test: scripts and a fixture intent"
}

# The release commit takes the checkout's Git identity; a runner has none.
export GIT_AUTHOR_NAME="Example User" GIT_AUTHOR_EMAIL=user@example.invalid
export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME" GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"

# A first release from main.
r=$scratch/release
clone_at_head "$r"
base=$(git -C "$r" rev-parse HEAD)
expect "the rehearsal releases and checks CD's view of the tag" 0 'tag 0\.1\.0 is a release of commit' "$r/scripts/release.sh" rehearse
expect "the rehearsal leaves its clone's source untagged" 0 '^$' git -C "$r" tag --list
expect "release refuses a checkout off main" 1 'release from main, not' "$r/scripts/release.sh" release
git -C "$r" switch -q -c main
echo "a local edit" >>"$r/README.md"
expect "release refuses a checkout with changes" 1 'has changes' "$r/scripts/release.sh" release
git -C "$r" checkout -q -- README.md
expect "release on main tags the release and its baseline" 0 'released 0\.1\.0 at [0-9a-f]{40}; tags: 0\.0\.0 0\.1\.0$' \
  bash -o pipefail -c "RELEASE_PLAN='$scratch/first.json' '$r/scripts/release.sh' release 2>&1 | tee '$scratch/release.log'"
expect "release names the push that delivers it" 0 '^push it: git push --atomic --follow-tags origin main$' cat "$scratch/release.log"
release=$(git -C "$r" rev-parse HEAD)
expect "the release commit writes the changelog and the docs.yml version, and deletes the fixture intent, nothing else" 0 '^D:\.intentional/intents/[a-z0-9-]+\.md A:CHANGELOG\.md M:docs/user/docs\.yml $' \
  sh -c "git -C '$r' diff --name-status HEAD~1 HEAD | sort -k2 | awk '{ printf \"%s:%s \", \$1, \$2 }'; echo"
expect "the release commit's subject names its version" 0 '^chore\(release\): 0\.1\.0$' git -C "$r" log -1 --format=%s
expect "the release tag is on the release commit" 0 "^$release$" git -C "$r" rev-parse '0.1.0^{commit}'
expect "the baseline is on the release commit's parent" 0 "^$base$" git -C "$r" rev-parse '0.0.0^{commit}'
cd_check() { (cd "$r" && GITHUB_OUTPUT="$scratch/cd-output" RELEASE_TAG=$1 "$r/scripts/release-tag.sh" && cat "$scratch/cd-output"); }
: >"$scratch/cd-output"
expect "CD delivers the release tag" 0 '^release=true$' cd_check 0.1.0
: >"$scratch/cd-output"
expect "CD delivers nothing for the baseline tag" 0 '^release=false$' cd_check 0.0.0
expect "the rehearsal after the release finds nothing to release" 0 'nothing to release' "$r/scripts/release.sh" rehearse
expect "release refuses when no intent is pending" 1 'no pending intents' \
  env RELEASE_PLAN="$scratch/none.json" "$r/scripts/release.sh" release
if [ -z "${SCRIPTS_TEST_NESTED:-}" ]; then
  expect "these script tests pass at a release commit" 0 'scripts: [0-9]+ passed, 0 failed' \
    env SCRIPTS_TEST_NESTED=1 "$r/scripts/scripts_test.sh"
fi
git_test -C "$r" commit -q --allow-empty -m "test: an ordinary commit after the release"
expect "the rehearsal at a later commit without intents finds nothing to release" 0 'nothing to release' "$r/scripts/release.sh" rehearse

# A second release has no new baseline.
(cd "$r" && intentional add --release-unit menagerie:major --message "A second fixture change." >/dev/null)
git -C "$r" add .intentional/intents
git_test -C "$r" commit -q -m "test: a second fixture intent"
expect "a second release tags only its own version" 0 'released 0\.2\.0 at [0-9a-f]{40}; tags: 0\.2\.0$' \
  env RELEASE_PLAN="$scratch/second.json" "$r/scripts/release.sh" release

# A release whose only intent is for the docs unit tags the docs unit and no
# image version: CD has nothing to deliver.
d=$scratch/docsonly
clone_at_head "$d"
git -C "$d" ls-files -z '.intentional/intents/*.md' | xargs -r -0 git -C "$d" rm -q
(cd "$d" && intentional add --release-unit menagerie-docs:patch --message "A docs fixture change." >/dev/null)
git -C "$d" add .intentional/intents
git_test -C "$d" commit -q -m "test: a docs-only fixture intent"
expect "the rehearsal of a docs-only release finds no tag for CD" 0 'a docs-only release: CD has no tag to deliver' "$d/scripts/release.sh" rehearse
git -C "$d" switch -q -c main
expect "a docs-only release tags the docs unit and its baseline" 0 'released menagerie-docs 0\.0\.1 at [0-9a-f]{40}; tags: 0\.0\.0 menagerie-docs@0\.0\.1$' \
  env RELEASE_PLAN="$scratch/docsonly.json" "$d/scripts/release.sh" release
docs_release=$(git -C "$d" rev-parse HEAD)
expect "the docs tag is on the docs-only release commit" 0 "^$docs_release$" git -C "$d" rev-parse 'menagerie-docs@0.0.1^{commit}'
expect "a docs-only release makes no image tag" 0 '^0\.0\.0$' git -C "$d" tag --list '[0-9]*.[0-9]*.[0-9]*'
expect "the rehearsal after a docs-only release finds nothing to release" 0 'nothing to release' "$d/scripts/release.sh" rehearse

# release-tag.sh: which tags cd.yml delivers.
t=$scratch/tags
git init -q "$t"
git_test -C "$t" commit -q --allow-empty -m "test: tagged"
record() { printf 'intentional release record\n\ncontract: contract-1\nversion: %s\n%s' "$1" "${2:-}"; }
git_test -C "$t" tag -a 0.0.0 -m "$(record 0.0.0 'baseline: true')"
git_test -C "$t" tag -a 0.1.0 -m "$(record 0.1.0 'baseline: false')"
git_test -C "$t" tag -a 0.2.0 -m "a hand-made tag"
git_test -C "$t" tag -a 0.3.0 -m "$(record 0.4.0)"
git_test -C "$t" tag -a v0.5.0 -m "$(record v0.5.0)"
git -C "$t" tag 0.6.0
tag_check() { (cd "$t" && GITHUB_OUTPUT="$scratch/output" RELEASE_TAG=$1 "$repo/scripts/release-tag.sh" && cat "$scratch/output"); }
: >"$scratch/output"
expect "a release record is delivered" 0 '^release=true$' tag_check 0.1.0
: >"$scratch/output"
expect "the baseline record is not delivered" 0 '^release=false$' tag_check 0.0.0
expect "a tag Intentional did not write is refused" 1 'not an Intentional release record' tag_check 0.2.0
expect "a record of another version is refused" 1 'records another version' tag_check 0.3.0
expect "a v-prefixed tag is refused" 1 'not a bare X\.Y\.Z' tag_check v0.5.0
expect "a lightweight tag is refused" 1 'not an annotated tag' tag_check 0.6.0

# github-release.sh: the real script on real tags, with a gh that records its
# calls and answers as the real gh does for a Release's state.
g=$scratch/github-release
git init -q "$g"
printf '# Changelog\n\n## 0.2.0\n\n### Features\n\n- A second fixture change.\n\n## 0.1.0\n\n### Fixes\n\n- A first fixture change.\n' >"$g/CHANGELOG.md"
git -C "$g" add CHANGELOG.md
git_test -C "$g" commit -q -m "test: changelog"
git_test -C "$g" tag -a 0.1.0 -m "$(record 0.1.0 'baseline: false')"
git_test -C "$g" tag -a 0.2.0 -m "$(record 0.2.0 'baseline: false')"
git_test -C "$g" tag -a 0.3.0 -m "$(record 0.3.0 'baseline: false')"
git_test -C "$g" tag -a menagerie-docs@0.0.1 -m "a docs record"
git_test -C "$g" commit -q --allow-empty -m "test: docs alone"
git_test -C "$g" tag -a menagerie-docs@0.0.2 -m "a docs record"
git_test -C "$g" commit -q --allow-empty -m "test: a hand-made tag"
git_test -C "$g" tag -a 0.8.0 -m "a hand-made tag"
git_test -C "$g" tag -a menagerie-docs@0.0.3 -m "a docs record"
git_test -C "$g" commit -q --allow-empty -m "test: a baseline"
git_test -C "$g" tag -a 0.0.0 -m "$(record 0.0.0 'baseline: true')"
git_test -C "$g" tag -a menagerie-docs@0.0.4 -m "a docs record"
printf '# Changelog\n\n## 0.9.0\n\n### Fixes\n\n- A later fixture change.\n' >"$g/CHANGELOG.md"
git -C "$g" add CHANGELOG.md
git_test -C "$g" commit -q -m "test: the highest release"
git_test -C "$g" tag -a 0.9.0 -m "$(record 0.9.0 'baseline: false')"
stub=$scratch/gh-stub
mkdir -p "$stub/state"
cat >"$stub/gh" <<'STUB'
#!/bin/sh
stub_dir=$(dirname "$0")
echo "gh $*" >>"$stub_dir/calls"
case "$1 $2" in
  "release view")
    case $(cat "$stub_dir/state/$3" 2>/dev/null || echo absent) in
      absent) echo "release not found" >&2; exit 1 ;;
      draft) echo true ;;
      published) echo false ;;
      denied) echo "HTTP 403: Resource not accessible by integration" >&2; exit 1 ;;
    esac
    ;;
  "release create") sed 's/^/notes: /' >>"$stub_dir/calls" ;;
esac
STUB
chmod +x "$stub/gh"
gh_state() {
  rm -f "$stub/state/"* "$stub/calls"
  touch "$stub/calls"
  while [ $# -gt 0 ]; do
    echo "$2" >"$stub/state/$1"
    shift 2
  done
}
gh_release() { (cd "$g" && PATH="$stub:$PATH" GITHUB_OUTPUT='' RELEASE_TAG=$1 "$repo/scripts/github-release.sh" "$2"); }
gh_calls() { grep -- "$1" "$stub/calls"; }

gh_state
expect "a missing Release is published" 0 'published the GitHub Release of 0\.2\.0' gh_release 0.2.0 publish
expect "an older tag's Release is created for that existing tag and does not take Latest" 0 '^gh release create 0\.2\.0 --verify-tag --title 0\.2\.0 --latest=false --notes-file -$' gh_calls 'release create'
expect "the notes are that version's changelog section" 0 '^notes: ### Features$' gh_calls '^notes: ### Features'
expect "the notes hold that version's change" 0 'A second fixture change' cat "$stub/calls"
expect "the notes leave out the older version" 1 '^0$' grep -c 'A first fixture change' "$stub/calls"
expect "the notes leave out the heading the title repeats" 1 '^0$' grep -c 'notes: ## ' "$stub/calls"
gh_state
expect "the highest release is published" 0 'published the GitHub Release of 0\.9\.0' gh_release 0.9.0 publish
expect "the highest release takes Latest" 0 '^gh release create 0\.9\.0 --verify-tag --title 0\.9\.0 --latest=true --notes-file -$' gh_calls 'release create'
expect "the fixture tag's tree has no release tooling, as a tag from before this job has none" 128 'does not exist' git -C "$g" cat-file -e 0.2.0:scripts/github-release.sh
gh_state 0.2.0 published
expect "a published Release stays as it is" 0 'already published' gh_release 0.2.0 publish
expect "a published Release gets no write" 1 '^0$' grep -c -E 'release (create|edit)' "$stub/calls"
gh_state 0.2.0 draft
expect "a draft Release is published" 0 'published the GitHub Release of 0\.2\.0' gh_release 0.2.0 publish
expect "a draft keeps its notes" 0 '^gh release edit 0\.2\.0 --draft=false --latest=false$' gh_calls 'release edit'
expect "a draft takes no new Release" 1 '^0$' grep -c 'release create' "$stub/calls"
gh_state 0.2.0 denied
expect "a failed read fails, and is not a missing Release" 1 'cannot read the GitHub Release of 0\.2\.0: HTTP 403' gh_release 0.2.0 publish
expect "a failed read creates nothing" 1 '^0$' grep -c 'release create' "$stub/calls"
gh_state
expect "a release tag with no changelog section is refused" 1 'has no notes for 0\.3\.0' gh_release 0.3.0 publish
expect "a release tag with no changelog section creates nothing" 1 '^0$' grep -c 'release create' "$stub/calls"

gh_state
expect "a docs tag waits for the code Release on its commit" 0 '^publish=false$' gh_release menagerie-docs@0.0.1 docs-tag
gh_state 0.1.0 draft 0.2.0 draft 0.3.0 draft
expect "a docs tag waits for a draft code Release" 0 '^publish=false$' gh_release menagerie-docs@0.0.1 docs-tag
gh_state 0.1.0 absent 0.2.0 published 0.3.0 published
expect "a docs tag waits while any code Release on its commit is missing" 0 '^publish=false$' gh_release menagerie-docs@0.0.1 docs-tag
gh_state 0.1.0 published 0.2.0 published 0.3.0 published
expect "a docs tag publishes once the code Release is published" 0 '^publish=true$' gh_release menagerie-docs@0.0.1 docs-tag
gh_state
expect "a docs tag alone on its commit publishes, with no code Release" 0 '^publish=true$' gh_release menagerie-docs@0.0.2 docs-tag
expect "a docs tag alone on its commit reads no Release" 1 '^0$' grep -c 'release view' "$stub/calls"
expect "a hand-made bare tag does not hold a docs tag back" 0 '^publish=true$' gh_release menagerie-docs@0.0.3 docs-tag
expect "the baseline does not hold a docs tag back" 0 '^publish=true$' gh_release menagerie-docs@0.0.4 docs-tag
gh_state 0.1.0 denied
expect "a failed read fails the docs tag check" 1 'cannot read the GitHub Release of 0\.1\.0' gh_release menagerie-docs@0.0.1 docs-tag
gh_output() {
  : >"$scratch/docs-output"
  (cd "$g" && PATH="$stub:$PATH" GITHUB_OUTPUT="$scratch/docs-output" RELEASE_TAG=$1 "$repo/scripts/github-release.sh" docs-tag >/dev/null)
  cat "$scratch/docs-output"
}
gh_state
expect "the docs tag check writes its decision for the workflow" 0 '^publish=false$' gh_output menagerie-docs@0.0.1

# The workflows wire those scripts as the contract says.
cd_job() { yq -r "$1" "$repo/.github/workflows/cd.yml"; }
docs_job() { yq -r "$1" "$repo/.github/workflows/publish-docs.yml"; }
expect "the Release job needs the image job" 0 '^image$' cd_job '.jobs.release.needs[]'
expect "the Release job keeps the default condition, so a failed or skipped image stops it" 0 '^null$' cd_job '.jobs.release.if'
expect "only the Release job can write contents" 0 '^release$' cd_job '[.jobs | to_entries[] | select(.value.permissions.contents == "write") | .key] | join(",")'
expect "the Release job names the tag the image job delivered" 0 '^true$' cd_job '(.jobs.release.steps[] | select(.run == "task release:publish") | .env.RELEASE_TAG) == (.jobs.image.steps[] | select(.run == "task release:image") | .env.RELEASE_TAG)'
expect "the Release job runs this workflow's revision, not the tag's" 0 '^null$' cd_job '.jobs.release.steps[0].with.ref'
expect "the Release job fetches the tag it reads" 0 '^true$' cd_job '.jobs.release.steps[0].with.fetch-tags'
expect "only a successful Release job starts Publish docs" 0 '^release$' cd_job '.jobs.docs.needs'
expect "only a dispatch starts Publish docs, since a tag push's completion does" 0 "^github.event_name == 'workflow_dispatch'$" cd_job '.jobs.docs.if'
expect "Publish docs follows only a tag push's completion, so a dispatch publishes once" 0 "github.event.workflow_run.event == 'push'" docs_job '.jobs.tag.if'
expect "starting Publish docs needs only that permission" 0 '^actions=write$' cd_job '.jobs.docs.permissions | to_entries | map(.key + "=" + .value) | join(",")'
expect "CD names the dispatch input Publish docs reads" 0 '^true$' docs_job '.on.workflow_dispatch.inputs.ref.required'
# shellcheck disable=SC2016
expect "CD starts the Publish docs workflow with that tag" 0 '^gh workflow run publish-docs\.yml --ref "\$WORKFLOW_REF" -f ref="\$RELEASE_TAG"$' cd_job '.jobs.docs.steps[0].run'
expect "the workflow CD starts exists" 0 '^Publish docs$' docs_job '.name'
expect "only a docs tag push runs the docs tag check" 0 "^github.event_name == 'push'$" docs_job '.jobs.docs-tag.if'
expect "the docs tag is the only tag push Publish docs takes" 0 '^menagerie-docs@\*$' docs_job '.on.push.tags[]'
publish_if="\${{ !cancelled() && needs.tag.result != 'failure' && needs.docs-tag.result != 'failure' && (github.event_name == 'workflow_dispatch' || needs.tag.outputs.release == 'true' || needs.docs-tag.outputs.publish == 'true') }}"
expect "publication follows only a dispatch, a CD release or the docs tag check, and no failed check" 0 '^true$' docs_job ".jobs.publish.if == \"$publish_if\""

# require-env.sh and check-commit-subject.sh.
expect "set variables pass" 0 '^$' env SAMPLE_ONE=1 SAMPLE_TWO=2 sh "$repo/scripts/require-env.sh" SAMPLE_ONE SAMPLE_TWO
expect "an empty variable is named, not shown" 1 'Not configured for this workflow: SAMPLE_TWO$' \
  env SAMPLE_ONE=1 SAMPLE_TWO= sh "$repo/scripts/require-env.sh" SAMPLE_ONE SAMPLE_TWO
expect "a name that is not a variable is refused" 2 'not a variable name' sh "$repo/scripts/require-env.sh" 'SAMPLE;true'
expect "a conventional subject passes" 0 '^$' sh "$repo/scripts/check-commit-subject.sh" "feat(image): add a sample"
expect "another subject fails" 1 'not a conventional commit subject' sh "$repo/scripts/check-commit-subject.sh" "Add a sample"
printf 'fix: a sample\n\nBody text.\n' >"$scratch/message"
expect "a message file's first line is the subject" 0 '^$' sh "$repo/scripts/check-commit-subject.sh" "$scratch/message"
printf 'Sample\n\nfix: not the first line\n' >"$scratch/message"
expect "a message file with another first line fails" 1 'not a conventional commit subject: Sample' \
  sh "$repo/scripts/check-commit-subject.sh" "$scratch/message"

# Every Task suite on the disposable daemon passes one per-invocation owner
# token to up and to its deferred down, so a refused up cannot clean up
# another invocation's run.
wrappers=$(yq -r '.tasks | to_entries[] | select([.value.cmds[]? | select(type == "!!str" and test("isolated-docker.sh up"))] | length > 0) | .key' "$repo/taskfile.yml")
expect "the disposable-daemon suites are found" 0 '^test:docker$' echo "$wrappers"
# owner_wired <task>: OWNER comes from urandom, the first command is the
# deferred down with it, and the first up passes it.
owner_wired() {
  local down up
  down="scripts/isolated-docker.sh down '{{.STATE}}' '{{.OWNER}}'"
  up="scripts/isolated-docker.sh up '{{.STATE}}' '{{.OWNER}}'"
  TASK=$1 DOWN=$down UP=$up yq -e '.tasks[strenv(TASK)] | (
    (.vars.OWNER.sh | test("urandom")) and (.cmds[0].defer == strenv(DOWN)) and
    ([.cmds[] | select(type == "!!str" and test("isolated-docker.sh up"))][0] == strenv(UP)))' "$repo/taskfile.yml"
}
for name in $wrappers; do
  expect "$name passes its owner token to up and to the deferred down" 0 '^true$' owner_wired "$name"
done

# The pre-commit hook handles a staged filename with spaces and quotes.
# An unrelated unstaged edit keeps its bytes, and a partially staged file
# keeps its unstaged hunk unformatted.
hook_case() { # hook_case <dir>: prints the outcome lines the expectations read
  local d=$1
  local staged_file="backend/internal/jobs/sample 'single' and \"double\".go"
  cp "$repo/.config/lefthook.yml" "$d/.config/lefthook.yml"
  cp "$repo/taskfile.yml" "$d/taskfile.yml"
  git -C "$d" add .config/lefthook.yml taskfile.yml
  git_test -C "$d" commit -q --allow-empty -m "test: hooks under test"
  printf 'func   unrelated() {}\n' >>"$d/backend/internal/jobs/run.go"
  cp "$d/backend/internal/jobs/run.go" "$scratch/unrelated.before"
  printf 'package jobs\n\nfunc sampleStaged() {  }\n' >"$d/$staged_file"
  printf '\nA staged sentence.\n' >>"$d/README.md"
  git -C "$d" add -- "$staged_file" README.md
  printf '\nfunc   sampleUnstaged() {}\n' >>"$d/$staged_file"
  # Rust: a parent module partially staged, one of its child modules with
  # only an unstaged edit, and another child module staged.
  printf '\nfn   sample_staged() {}\n' >>"$d/template-service/src/lib.rs"
  printf 'fn   sample_staged_child() {}\n' >>"$d/template-service/src/numbers.rs"
  git -C "$d" add template-service/src/lib.rs template-service/src/numbers.rs
  printf '\nfn   sample_unstaged() {}\n' >>"$d/template-service/src/lib.rs"
  printf '\nfn   sample_unstaged_child() {}\n' >>"$d/template-service/src/config.rs"
  cp "$d/template-service/src/config.rs" "$scratch/child.before"
  if (cd "$d" && lefthook run pre-commit --no-auto-install >"$scratch/hook.log" 2>&1); then
    echo "hook=passed"
  else
    echo "hook=failed"
    sed "s/^/hook: /" "$scratch/hook.log"
  fi
  cmp -s "$scratch/child.before" "$d/template-service/src/config.rs" && echo "rust-child=unchanged" || echo "rust-child=changed"
  git -C "$d" diff --cached --quiet -- template-service/src/config.rs && echo "rust-child-index=unchanged" || echo "rust-child-index=changed"
  git -C "$d" show :template-service/src/lib.rs | grep -qx 'fn sample_staged() {}' && echo "rust-staged=formatted" || echo "rust-staged=unformatted"
  git -C "$d" show :template-service/src/numbers.rs | grep -qx 'fn sample_staged_child() {}' && echo "rust-staged-child=formatted" || echo "rust-staged-child=unformatted"
  grep -qx 'fn   sample_unstaged() {}' "$d/template-service/src/lib.rs" && echo "rust-unstaged-hunk=kept" || echo "rust-unstaged-hunk=lost"
  git -C "$d" show :template-service/src/lib.rs | grep -q sample_unstaged && echo "rust-unstaged-hunk-staged=yes" || echo "rust-unstaged-hunk-staged=no"
  cmp -s "$scratch/unrelated.before" "$d/backend/internal/jobs/run.go" && echo "unrelated=unchanged" || echo "unrelated=changed"
  git -C "$d" diff --cached --quiet -- backend/internal/jobs/run.go && echo "unrelated-index=unchanged" || echo "unrelated-index=changed"
  git -C "$d" show ":$staged_file" | grep -qx 'func sampleStaged() {}' && echo "staged=formatted" || echo "staged=unformatted"
  grep -qx 'func   sampleUnstaged() {}' "$d/$staged_file" && echo "unstaged-hunk=kept" || echo "unstaged-hunk=lost"
  git -C "$d" show ":$staged_file" | grep -q sampleUnstaged && echo "unstaged-hunk-staged=yes" || echo "unstaged-hunk-staged=no"
}
h=$scratch/hooks
clone_at_head "$h"
hook_out=$(hook_case "$h")
expect "the pre-commit hook passes on staged files" 0 '^hook=passed$' echo "$hook_out"
expect "the hook leaves an unrelated unstaged file's bytes" 0 '^unrelated=unchanged$' echo "$hook_out"
expect "the hook leaves an unrelated file unstaged" 0 '^unrelated-index=unchanged$' echo "$hook_out"
expect "the hook formats and stages a file with spaces and quotes" 0 '^staged=formatted$' echo "$hook_out"
expect "the hook keeps the unstaged hunk as it was" 0 '^unstaged-hunk=kept$' echo "$hook_out"
expect "the hook does not stage the unstaged hunk" 0 '^unstaged-hunk-staged=no$' echo "$hook_out"
expect "the hook leaves an unstaged Rust child module's bytes" 0 '^rust-child=unchanged$' echo "$hook_out"
expect "the hook leaves that child module unstaged" 0 '^rust-child-index=unchanged$' echo "$hook_out"
expect "the hook formats a staged Rust parent module's staged hunk" 0 '^rust-staged=formatted$' echo "$hook_out"
expect "the hook formats a staged Rust child module" 0 '^rust-staged-child=formatted$' echo "$hook_out"
expect "the hook keeps the Rust parent's unstaged hunk as it was" 0 '^rust-unstaged-hunk=kept$' echo "$hook_out"
expect "the hook does not stage the Rust parent's unstaged hunk" 0 '^rust-unstaged-hunk-staged=no$' echo "$hook_out"
printf 'fn   sample_lint() {}\n' >>"$h/template-service/src/numbers.rs"
expect "lint:staged refuses an unformatted Rust file" 1 'not rustfmt-formatted: template-service/src/numbers.rs' "$h/scripts/staged.sh" lint template-service/src/numbers.rs
expect "lint:staged passes a formatted Rust file" 0 '^$' "$h/scripts/staged.sh" lint template-service/src/create.rs

# Lefthook passes the commit-message file to Task as one argument.
commit_msg_hook() (
  cd "$h" || exit 1
  local message_file=".git/message 'single' and \"double\""
  printf '%s\n' "$1" >"$message_file" &&
    lefthook run commit-msg --no-auto-install -- "$message_file"
)
expect "commit-msg accepts a valid subject from a path with spaces and quotes" 0 'conventional-commit' \
  commit_msg_hook "test: a valid subject"
expect "commit-msg reports the invalid subject read from that path" 1 'not a conventional commit subject: Invalid subject$' \
  commit_msg_hook "Invalid subject"

# check-workflows.mjs refuses a job that runs a task before its checkout,
# and a job that lacks a tool its task needs.
wfs=$scratch/workflows
mkdir -p "$wfs"
yq '.jobs.tag.steps |= ([.[] | select(.uses == null or (.uses | test("^actions/checkout") | not))])' \
  "$repo/.github/workflows/cd.yml" >"$wfs/cd.yml"
yq '.jobs.test.steps |= ([.[] | select(.run != "task tools:install:linters")])' "$repo/.github/workflows/ci.yml" >"$wfs/ci.yml"
expect "the workflow check passes this repository's workflows" 0 'checked [0-9]+ task steps in 4 workflows' \
  sh -c "cd '$repo' && node scripts/check-workflows.mjs"
expect "the workflow check refuses a task before checkout" 1 'tag step [0-9]+ runs task release:tag before a step checks out' \
  sh -c "cd '$repo' && node scripts/check-workflows.mjs '$wfs/cd.yml'"
expect "the workflow check refuses a job missing a tool its task needs" 1 'ci.yml test runs task test without an earlier task:tools:install:linters' \
  sh -c "cd '$repo' && node scripts/check-workflows.mjs '$wfs/ci.yml'"

# Toolchain versions named in several places agree, so a bump moves them all.
go_version=$(sed -n 's/^go //p' "$repo/go.mod")
node_version=$(cat "$repo/.node-version")
rust_versions=$(grep -ho 'toolchain: [0-9.]*' "$repo"/.github/workflows/*.yml | sort -u)
expect "the image builds with go.mod's Go" 0 "golang:$go_version-" grep -o "golang:[^@]*" "$repo/Dockerfile"
expect "the image builds with .node-version's Node.js" 0 "node:$node_version-" grep -o "node:[^@ ]*" "$repo/Dockerfile"
expect "every workflow names one Rust toolchain" 0 '^toolchain: [0-9.]+$' echo "$rust_versions"
rust_version=${rust_versions#toolchain: }
expect "the image builds with the workflows' Rust" 0 "rust:$rust_version-" grep -o "rust:[^@]*" "$repo/Dockerfile"
expect "the devcontainer has the same Go, Node.js and Rust" 0 '^3$' sh -c "grep -Ec '\"version\": \"($go_version|$node_version|$rust_version)\"' '$repo/.devcontainer/devcontainer.json'"

# The version guard proof counts a kill only by the failing test's own
# assertion, never by another test's line, a log or a panic.
expect "the version guard proof reads a Go test's own failing assertion" 0 '^SELF_TEST_PASSED$' \
  python3 -I "$repo/scripts/prove-template-version-guards.py" --self-test

echo "scripts: $passed passed, $failed failed"
[ "$failed" -eq 0 ] && [ "$passed" -gt 0 ]
