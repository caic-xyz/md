#!/bin/bash
# Copyright 2026 Marc-Antoine Ruel. All rights reserved.
# Use of this source code is governed under the Apache License, Version 2.0
# that can be found in the LICENSE file.

# Build md release archives on Linux, including a universal macOS executable.
set -euo pipefail

if [[ $# != 3 || ! $1 =~ ^v[0-9A-Za-z.-]+$ || ! $2 =~ ^[0-9a-f]{40}$ ]]; then
  echo 'Usage: scripts/package_release.sh VERSION FULL_COMMIT NEW_OUTPUT_DIR' >&2
  exit 1
fi
version=$1
commit=$2
for tool in go git jq llvm-lipo tar gzip zip; do
  command -v "$tool" >/dev/null || {
    echo "Missing release tool: $tool" >&2
    exit 1
  }
done

# Use the baseline CPU targets and archive formats on both local and hosted builds.
export GOENV=off GOFLAGS='' GOAMD64=v1 GOARM64=v8.0 GOEXPERIMENT='' CGO_ENABLED=0 GOWORK=off TZ=UTC
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
unset TAR_OPTIONS ZIPOPT GZIP
mkdir -- "$3"
output=$(realpath -- "$3")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

# Stamp the candidate with a private tag so md version identifies the release.
git clone --quiet --no-checkout --no-tags . "$work/src"
cd -- "$work/src"
git checkout --quiet --detach "$commit"
git tag -- "$version" HEAD
timestamp=$(git show -s --format=%ct HEAD)

mkdir "$work/archive"
for doc in LICENSE README.md; do
  if [[ -L $doc ]]; then
    echo "Archive member must come from the selected commit: $doc is a symlink" >&2
    exit 1
  fi
  install -m 644 "$doc" "$work/archive/"
done
for platform in linux_amd64 linux_arm64 windows_amd64 darwin_amd64 darwin_arm64; do
  binary="$work/$platform"
  GOOS=${platform%_*} GOARCH=${platform#*_} go build -mod=readonly -trimpath -buildvcs=true -ldflags='-s -w' -o "$binary" ./cmd/md
  go version -m -json "$binary" | jq -e --arg version "$version" --arg commit "$commit" '
    (.Settings | map({key: .Key, value: .Value}) | from_entries) as $settings |
    .Main.Version == $version and $settings["vcs.revision"] == $commit and $settings["vcs.modified"] == "false"
  ' >/dev/null
done
llvm-lipo -create "$work/darwin_amd64" "$work/darwin_arm64" -output "$work/darwin_all"

cd -- "$work/archive"
for platform in darwin_all linux_amd64 linux_arm64; do
  install -m 755 "$work/$platform" md
  tar --mtime="@$timestamp" --owner=0 --group=0 --numeric-owner -cf - LICENSE README.md md |
    gzip -n >"$output/md_${version#v}_$platform.tar.gz"
done
install -m 755 "$work/windows_amd64" md.exe
touch -d "@$timestamp" LICENSE README.md md.exe
zip -Xq "$output/md_${version#v}_windows_amd64.zip" LICENSE README.md md.exe
