#!/usr/bin/env bash
# Tests prepare-release.sh against temporary repositories and a stand-in for gh.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/prepare-release.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
export GITHUB_REPOSITORY=example/paperflow GITHUB_RUN_ID=1 GITHUB_OUTPUT="$tmp/output"

mkdir "$tmp/bin"
cat >"$tmp/bin/gh" <<'GH'
#!/usr/bin/env bash
[ "$EARLIER_RELEASE" != error ] || exit 1
[ "$EARLIER_RELEASE" != success ] || echo 42
GH
chmod +x "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH"

failed=0
# check NAME TAG ATTEMPT EARLIER_RELEASE WANT
# TAG is none, light, annotated, old (names the previous commit), superseded
# (light, with a newer version tagged as well) or newer (only that version).
# WANT is the value of "publish", or "error" if the script should fail.
check() {
  local name=$1 tag=$2 attempt=$3 earlier=$4 want=$5 got
  rm -rf "$tmp/origin" "$tmp/work"
  git init -q --bare "$tmp/origin"
  git init -q "$tmp/work"
  cd "$tmp/work"
  git remote add origin "$tmp/origin"
  echo 1.2.3 >VERSION
  git add VERSION
  git commit -q -m one
  [ "$tag" != old ] || git tag v1.2.3
  git commit -q --allow-empty -m two
  [[ "$tag" != light && "$tag" != superseded ]] || git tag v1.2.3
  [[ "$tag" != superseded && "$tag" != newer ]] || git tag v1.2.10
  # These must not count as newer versions.
  git tag v1.2.2
  git tag v1.3.0-rc1
  [ "$tag" != annotated ] || git tag -a -m release v1.2.3
  git push -q origin HEAD --tags

  : >"$GITHUB_OUTPUT"
  if GITHUB_SHA=$(git rev-parse HEAD) GITHUB_RUN_ATTEMPT=$attempt EARLIER_RELEASE=$earlier \
    bash "$script" >"$tmp/log" 2>&1; then
    got=$(sed -n 's/^publish=//p' "$GITHUB_OUTPUT")
  else
    got=error
  fi
  if [ "$got" = true ]; then
    # GoReleaser needs the tag on this commit, locally and on the remote.
    [ "$(git rev-parse 'v1.2.3^{commit}')" = "$(git rev-parse HEAD)" ] || got="publish without a local tag"
    [ "$(git --git-dir="$tmp/origin" rev-parse 'v1.2.3^{commit}')" = "$(git rev-parse HEAD)" ] || got="publish without a remote tag"
    grep -qx 'version=v1.2.3' "$GITHUB_OUTPUT" || got="publish without a version"
  fi
  if [ "$got" = "$want" ]; then
    echo "ok    $name"
  else
    echo "FAIL  $name: got $got, want $want"
    cat "$tmp/log"
    failed=1
  fi
}

check "new version" none 1 none true
check "new version after an attempt that failed before tagging" none 2 none true
check "new version older than a tagged one" newer 1 none false
check "re-run before tagging with a newer version" newer 2 none false
check "version released from another commit" old 1 none false
check "re-run with a tag on another commit" old 2 none false
check "tag exists on the first attempt" light 1 none false
check "re-run after a failed release" light 2 none true
check "re-run after a failed release, annotated tag" annotated 2 none true
check "re-run after a failed release with a newer version" superseded 2 none false
check "re-run after a finished release" light 3 success false
check "re-run without access to earlier attempts" light 2 error error
exit "$failed"
