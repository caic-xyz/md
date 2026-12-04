#!/bin/bash
# Install Android SDK tools, emulator, and system images on x64 (runs as user).
set -euo pipefail
echo "- $0"

# Create ~/.gradle and wrapper so bind-mounted subdirectories don't cause Docker to create it as root.
mkdir -p "$HOME/.gradle/wrapper"

# Detect architecture and set appropriate system image ABI.
ARCH=$(uname -m)
# linux/arm64 is still not supported; see https://issuetracker.google.com/issues/227219818
if [ "$ARCH" == "aarch64" ]; then
  echo "  Skipping Android SDK installation on $ARCH"
  exit 0
fi

ANDROID_SDK_ROOT="$HOME/.local/share/android-sdk"
mkdir -p "$ANDROID_SDK_ROOT"
cd "$ANDROID_SDK_ROOT"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

# The Studio download page links this unversioned URL to the latest commandlinetools.
curl -fsSL https://dl.google.com/android/repository/commandlinetools-linux_latest.zip -o "${TMPDIR}/cmdline-tools.zip"
unzip -q "${TMPDIR}/cmdline-tools.zip" -d "${TMPDIR}"

# The android CLI locates the SDK from cmdline-tools/latest.
mkdir -p "$ANDROID_SDK_ROOT/cmdline-tools"
mv "${TMPDIR}/cmdline-tools" "$ANDROID_SDK_ROOT/cmdline-tools/latest"
chmod 755 "$ANDROID_SDK_ROOT/cmdline-tools/latest/bin"/*
# sdkmanager is now a deprecated wrapper around the android CLI, which accepts the SDK license itself.
ANDROID=("$ANDROID_SDK_ROOT/cmdline-tools/latest/bin/android" --sdk="$ANDROID_SDK_ROOT")

echo "Determining latest SDK versions..."
AVAILABLE_PACKAGES=$("${ANDROID[@]}" sdk list --all | awk '/^[[:space:]]/ {print $1}')
LATEST_BUILD_TOOLS=$(awk '/^build-tools\/[0-9.]+$/' <<<"$AVAILABLE_PACKAGES" | sort -V | tail -n 1)
LATEST_PLATFORM=$(awk '/^platforms\/android-[0-9.]+$/' <<<"$AVAILABLE_PACKAGES" | sort -V | tail -n 1)
if [ -z "$LATEST_BUILD_TOOLS" ] || [ -z "$LATEST_PLATFORM" ]; then
  echo "Error: Could not determine latest Android SDK versions." >&2
  exit 1
fi

echo "Selected Build Tools: $LATEST_BUILD_TOOLS"
echo "Selected Platform: $LATEST_PLATFORM"

SDK_PACKAGES=(
  "$LATEST_BUILD_TOOLS"
  "platform-tools"
  "$LATEST_PLATFORM"
)
"${ANDROID[@]}" sdk install "${SDK_PACKAGES[@]}" </dev/null
# The android CLI exits 0 when a package is missing; each package path is its install directory.
for pkg in "${SDK_PACKAGES[@]}"; do
  if [ ! -d "$ANDROID_SDK_ROOT/$pkg" ]; then
    echo "Error: $pkg was not installed." >&2
    exit 1
  fi
done
