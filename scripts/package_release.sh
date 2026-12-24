#!/bin/bash
# Copyright 2026 Marc-Antoine Ruel. All rights reserved.
# Use of this source code is governed under the Apache License, Version 2.0
# that can be found in the LICENSE file.

# Build md release archives and checksums.txt on Linux, including a universal macOS executable.
set -euo pipefail

if [[ $# != 3 || ! $1 =~ ^v[0-9A-Za-z.-]+$ || ! $2 =~ ^[0-9a-f]{40}$ ]]; then
  echo 'Usage: scripts/package_release.sh VERSION FULL_COMMIT NEW_OUTPUT_DIR' >&2
  exit 1
fi
version=$1
commit=$2
# Ubuntu's llvm-N packages install llvm-lipo only under their versioned
# directories. GitHub's Ubuntu runners preinstall several through clang-N, so
# use the newest one when none is on PATH; any version merges Mach-O files.
if ! command -v llvm-lipo >/dev/null; then
  lipo=$(printf '%s\n' /usr/lib/llvm-*/bin/llvm-lipo | sort -V | tail -n 1)
  if [[ -x $lipo ]]; then
    PATH=${lipo%/llvm-lipo}:$PATH
  fi
fi
for tool in go git jq llvm-lipo tar gzip zip sha256sum; do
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

# List each download explicitly so that a missing archive fails the build.
cd -- "$output"
sha256sum -- md_"${version#v}"_{darwin_all,linux_amd64,linux_arm64}.tar.gz \
  md_"${version#v}"_windows_amd64.zip >checksums.txt
