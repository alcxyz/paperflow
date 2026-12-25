#!/usr/bin/env bash
# Decides whether this run publishes the release named in VERSION, and creates
# its tag when it is new. Writes "publish" and "version" to GITHUB_OUTPUT.
#
# An existing tag normally means that the version is released. The exception is
# a re-run of the workflow run that created the tag but did not finish
# publishing: it resumes the release if the tag still names this commit.
# Nothing is published once a newer version is tagged, because that would
# downgrade the packages.
set -euo pipefail

version="v$(cat VERSION)"

skip() {
  echo "$1"
  echo "publish=false" >>"$GITHUB_OUTPUT"
  exit 0
}

publish() {
  echo "$1"
  {
    echo "publish=true"
    echo "version=$version"
  } >>"$GITHUB_OUTPUT"
}

# For an annotated tag, the peeled entry (^{}) comes last and names the commit.
tag_commit=$(git ls-remote origin "refs/tags/$version" "refs/tags/$version^{}" | awk 'END { print $1 }')

newest=$(git ls-remote --refs origin 'refs/tags/v*' | sed -nE 's|.*refs/tags/(v[0-9]+\.[0-9]+\.[0-9]+)$|\1|p' | sort -V | tail -n 1)
if [ "$(printf '%s\n' "$newest" "$version" | sort -V | tail -n 1)" != "$version" ]; then
  skip "Not releasing $version, because $newest is newer."
fi

if [ -z "$tag_commit" ]; then
  git tag "$version" "$GITHUB_SHA"
  git push origin "refs/tags/$version"
  publish "Created tag $version."
  exit 0
fi

if [ "$tag_commit" != "$GITHUB_SHA" ]; then
  skip "Tag $version names $tag_commit, not this commit. Nothing to release."
fi
if [ "$GITHUB_RUN_ATTEMPT" -le 1 ]; then
  skip "Tag $version already exists. Re-run the workflow run that created it to resume a failed release."
fi

released=$(gh api --paginate "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/jobs?filter=all&per_page=100" \
  --jq '.jobs[] | select(.name == "Release" and .conclusion == "success") | .id')
if [ -n "$released" ]; then
  skip "An earlier attempt of this run already released $version."
fi
publish "Resuming the release of $version."
