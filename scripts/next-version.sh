#!/bin/sh
# Prints the next release version, or nothing when there is nothing to release.
#
# Base: the highest vMAJOR.MINOR.PATCH tag (none yet: v0.1.0).
# Bump, from the commit messages since that tag:
#   #major anywhere -> MAJOR+1.0.0
#   #minor anywhere -> MAJOR.MINOR+1.0
#   otherwise       -> MAJOR.MINOR.PATCH+1
# No commits since the tag, or "[skip release]" in the newest commit: prints nothing.
set -eu

last=$(git tag --list 'v[0-9]*' --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n1 || true)
if [ -z "$last" ]; then
  echo v0.1.0
  exit 0
fi
[ "$(git rev-list --count "$last"..HEAD)" -gt 0 ] || exit 0
if git log -1 --format=%B | grep -qiF '[skip release]'; then
  exit 0
fi

v=${last#v}
major=${v%%.*}
rest=${v#*.}
minor=${rest%%.*}
patch=${rest#*.}

msgs=$(git log "$last"..HEAD --format=%B)
tag() { printf '%s\n' "$msgs" | grep -qiE "(^|[^[:alnum:]_])#$1([^[:alnum:]_]|\$)"; }

if tag major; then
  echo "v$((major + 1)).0.0"
elif tag minor; then
  echo "v$major.$((minor + 1)).0"
else
  echo "v$major.$minor.$((patch + 1))"
fi
