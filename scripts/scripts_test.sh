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

# Rehearse from real commits and validate the release the chain sees.
r=$scratch/release
clone_at_head "$r"
expect "a code release selects GHCR" 0 '0[.]1[.]0 carries menagerie 0[.]1[.]0, and the publish targets ghcr' \
  "$r/scripts/release.sh"
expect "a rehearsal leaves its source untagged" 0 '^$' git -C "$r" tag --list
expect "a rehearsal leaves its source clean" 0 '^$' git -C "$r" status --porcelain

(cd "$r" && intentional add --release-unit menagerie-docs:patch --message "A docs fixture change." >/dev/null)
git -C "$r" add .intentional/intents
git_test -C "$r" commit -q -m "test: add a docs fixture intent"
expect "a combined release uses the code tag and selects GHCR" 0 \
  '0[.]1[.]0 carries menagerie 0[.]1[.]0, menagerie-docs 0[.]0[.]1, and the publish targets ghcr' "$r/scripts/release.sh"

git -C "$r" ls-files -z '.intentional/intents/*.md' | xargs -r -0 git -C "$r" rm -q
(cd "$r" && intentional add --release-unit menagerie-docs:patch --message "A docs fixture change." >/dev/null)
git -C "$r" add .intentional/intents
git_test -C "$r" commit -q -m "test: keep only a docs fixture intent"
expect "a docs-only release selects no GHCR target" 0 \
  'menagerie-docs@0[.]0[.]1 carries menagerie-docs 0[.]0[.]1, and the publish targets none' "$r/scripts/release.sh"

git -C "$r" ls-files -z '.intentional/intents/*.md' | xargs -r -0 git -C "$r" rm -q
git_test -C "$r" commit -q -m "test: clear the fixture intents"
expect "a rehearsal without intents finds nothing to release" 0 'nothing to release' "$r/scripts/release.sh"

# github-release.sh: the real script on real tags, with a gh that records its
# calls and answers as the real gh does for a Release's state.
g=$scratch/github-release
git init -q "$g"
printf '# Changelog\n\n## 0.2.0\n\n### Features\n\n- A second fixture change.\n\n## 0.1.0\n\n### Fixes\n\n- A first fixture change.\n' >"$g/CHANGELOG.md"
git -C "$g" add CHANGELOG.md
git_test -C "$g" commit -q -m "test: changelog"
git_test -C "$g" tag -a 0.2.0 -m "An older release"
git_test -C "$g" tag -a 0.3.0 -m "A release with missing notes"
printf '# Changelog\n\n## 0.9.0\n\n### Fixes\n\n- A later fixture change.\n' >"$g/CHANGELOG.md"
git -C "$g" add CHANGELOG.md
git_test -C "$g" commit -q -m "test: the highest release"
git_test -C "$g" tag -a 0.9.0 -m "The highest release"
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
gh_release() { (cd "$g" && PATH="$stub:$PATH" RELEASE_TAG=$1 "$repo/scripts/github-release.sh"); }
gh_calls() { grep -- "$1" "$stub/calls"; }

gh_state
expect "a missing Release is published" 0 'published the GitHub Release of 0\.2\.0' gh_release 0.2.0
expect "an older tag's Release is created for that existing tag and does not take Latest" 0 '^gh release create 0\.2\.0 --verify-tag --title 0\.2\.0 --latest=false --notes-file -$' gh_calls 'release create'
expect "the notes are that version's changelog section" 0 '^notes: ### Features$' gh_calls '^notes: ### Features'
expect "the notes hold that version's change" 0 'A second fixture change' cat "$stub/calls"
expect "the notes leave out the older version" 1 '^0$' grep -c 'A first fixture change' "$stub/calls"
expect "the notes leave out the heading the title repeats" 1 '^0$' grep -c 'notes: ## ' "$stub/calls"
gh_state
expect "the highest release is published" 0 'published the GitHub Release of 0\.9\.0' gh_release 0.9.0
expect "the highest release takes Latest" 0 '^gh release create 0\.9\.0 --verify-tag --title 0\.9\.0 --latest=true --notes-file -$' gh_calls 'release create'
gh_state 0.2.0 published
expect "a published Release stays as it is" 0 'already published' gh_release 0.2.0
expect "a published Release gets no write" 1 '^0$' grep -c -E 'release (create|edit)' "$stub/calls"
gh_state 0.2.0 draft
expect "a draft Release is published" 0 'published the GitHub Release of 0\.2\.0' gh_release 0.2.0
expect "a draft keeps its notes" 0 '^gh release edit 0\.2\.0 --draft=false --latest=false$' gh_calls 'release edit'
expect "a draft takes no new Release" 1 '^0$' grep -c 'release create' "$stub/calls"
gh_state 0.2.0 denied
expect "a failed read fails, and is not a missing Release" 1 'cannot read the GitHub Release of 0\.2\.0: HTTP 403' gh_release 0.2.0
expect "a failed read creates nothing" 1 '^0$' grep -c 'release create' "$stub/calls"
gh_state
expect "a release tag with no changelog section is refused" 1 'has no notes for 0\.3\.0' gh_release 0.3.0
expect "a release tag with no changelog section creates nothing" 1 '^0$' grep -c 'release create' "$stub/calls"

# The code release hook runs after GHCR promotion and calls the publisher
# only after the GitHub Release job succeeds. The docs-only hook gets its
# own tag and skips a combined release, where the code hook publishes.
chain_job() { yq -r "$1" "$repo/.github/workflows/release.yml"; }
code_job() { yq -r "$1" "$repo/.github/workflows/publish-code-release.yml"; }
docs_job() { yq -r "$1" "$repo/.github/workflows/publish-docs.yml"; }
expect "the code hook needs GHCR promotion" 0 '^publish-ghcr$' chain_job '.jobs.hook-code-docs.needs[]'
expect "the code hook calls Publish the Menagerie release and docs" 0 '^./.github/workflows/publish-code-release.yml$' \
  chain_job '.jobs.hook-code-docs.uses'
expect "the code Release needs write access" 0 '^write$' code_job '.jobs.release.permissions.contents'
expect "the code hook publishes docs after the GitHub Release" 0 '^release$' code_job '.jobs.docs.needs'
expect "the code hook passes the same tag to the Release and docs jobs" 0 '^true$' \
  code_job '(.jobs.release.steps[] | select(.run == "scripts/github-release.sh") | .env.RELEASE_TAG) == .jobs.docs.with.ref'
expect "the docs-only hook calls Publish docs" 0 '^./.github/workflows/publish-docs.yml$' chain_job '.jobs.hook-docs-only.uses'
expect "the docs-only hook passes its unit tag" 0 "tags.*menagerie-docs" chain_job '.jobs.hook-docs-only.with.docs-tag'
expect "the docs-only hook publishes only when its tag started the release" 0 'inputs.docs-tag == github.ref_name' \
  docs_job '.jobs.publish.if'
expect "Publish docs accepts a manual ref" 0 '^true$' docs_job '.on.workflow_dispatch.inputs.ref.required'
expect "Publish docs forwards the manual, code or docs-only ref" 0 'inputs.ref [|][|] inputs.docs-tag' docs_job '.jobs.publish.with.ref'
expect "release hooks have no tag or release triggers" 0 '^$' bash "$repo/.github/actions/intentional-release/cut/hooks.sh" "$repo" direct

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
  git -C "$d" show :template-service/src/lib.rs | grep -x 'fn sample_staged() {}' >/dev/null && echo "rust-staged=formatted" || echo "rust-staged=unformatted"
  git -C "$d" show :template-service/src/numbers.rs | grep -x 'fn sample_staged_child() {}' >/dev/null && echo "rust-staged-child=formatted" || echo "rust-staged-child=unformatted"
  grep -qx 'fn   sample_unstaged() {}' "$d/template-service/src/lib.rs" && echo "rust-unstaged-hunk=kept" || echo "rust-unstaged-hunk=lost"
  git -C "$d" show :template-service/src/lib.rs | grep sample_unstaged >/dev/null && echo "rust-unstaged-hunk-staged=yes" || echo "rust-unstaged-hunk-staged=no"
  cmp -s "$scratch/unrelated.before" "$d/backend/internal/jobs/run.go" && echo "unrelated=unchanged" || echo "unrelated=changed"
  git -C "$d" diff --cached --quiet -- backend/internal/jobs/run.go && echo "unrelated-index=unchanged" || echo "unrelated-index=changed"
  git -C "$d" show ":$staged_file" | grep -x 'func sampleStaged() {}' >/dev/null && echo "staged=formatted" || echo "staged=unformatted"
  grep -qx 'func   sampleUnstaged() {}' "$d/$staged_file" && echo "unstaged-hunk=kept" || echo "unstaged-hunk=lost"
  git -C "$d" show ":$staged_file" | grep sampleUnstaged >/dev/null && echo "unstaged-hunk-staged=yes" || echo "unstaged-hunk-staged=no"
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
yq '.jobs.release-rehearsal.steps |= ([.[] | select(.uses == null or (.uses | test("^actions/checkout") | not))])' \
  "$repo/.github/workflows/ci.yml" >"$wfs/no-checkout.yml"
yq '.jobs.test.steps |= ([.[] | select(.run != "task tools:install:linters")])' "$repo/.github/workflows/ci.yml" >"$wfs/ci.yml"
expect "the workflow check passes this repository's workflows" 0 'checked [0-9]+ task steps in [0-9]+ workflows' \
  sh -c "cd '$repo' && node scripts/check-workflows.mjs"
expect "the workflow check refuses a task before checkout" 1 'release-rehearsal step [0-9]+ runs task release:rehearse before a step checks out' \
  sh -c "cd '$repo' && node scripts/check-workflows.mjs '$wfs/no-checkout.yml'"
expect "the workflow check refuses a job missing a tool its task needs" 1 'ci.yml test runs task test without an earlier task:tools:install:linters' \
  sh -c "cd '$repo' && node scripts/check-workflows.mjs '$wfs/ci.yml'"

# A disposable daemon's record outlives a down that could not ask Docker, and a rig of
# several refuses to start on what is left of one: its owner token is the only way to that.
rig=$scratch/rig
mkdir -p "$rig/host-a" "$rig/docker"
echo sample-owner | tee "$rig/owner" >"$rig/host-a/owner"
echo menagerie-test-sample >"$rig/host-a/run"
# docker_says <exit status>: a docker that lists nothing and ends so.
docker_says() { printf '#!/bin/sh\nexit %s\n' "$1" >"$rig/docker/docker" && chmod +x "$rig/docker/docker"; }
hosts_rig() { PATH="$rig/docker:$PATH" "$repo/scripts/hosts-rig.sh" "$1" "$rig"; }
docker_says 1
expect "a rig does not start on what is left of one" 2 'run down first$' hosts_rig up
expect "down fails while Docker does not answer" 1 'keeps its record, so run down again$' hosts_rig down
expect "and keeps the record of the run and of its owner" 0 '^sample-owner menagerie-test-sample sample-owner$' \
  sh -c "cat '$rig/host-a/owner' '$rig/host-a/run' '$rig/owner' | xargs"
docker_says 0
expect "down removes the run once Docker answers" 0 '^removed run menagerie-test-sample$' hosts_rig down
expect "and leaves no record" 0 '^$' sh -c "test ! -e '$rig/owner' && test ! -e '$rig/host-a/owner' && test ! -e '$rig/host-a/run'"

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
