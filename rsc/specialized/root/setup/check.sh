#!/bin/bash
# Copyright 2026 Marc-Antoine Ruel. All rights reserved.
# Use of this source code is governed under the Apache License, Version 2.0
# that can be found in the LICENSE file.

# Check the md startup contract; the specialized build runs it and start.sh sources it.
#
# Run directly, it checks that the base image can carry md, so an image that
# cannot fails its own build naming what is missing, before any container
# exists. start.sh sources it for the helpers and runs the start scope.

# shellcheck disable=SC2034 # start.sh and identity.sh source this file for it.
MD_USER=user
MD_HOME=/home/user
readonly MD_USER MD_HOME

log() {
  echo "[${0##*/}] $*"
}

fail() {
  echo "[${0##*/}] ERROR: $*" >&2
  exit 1
}

# require_capability CAPABILITY OPTION SPEC...
#
# SPEC is one of cmd:NAME, file:PATH or group:NAME. Every missing requirement is
# reported at once, naming the capability and the md option that wanted it.
require_capability() {
  local capability="$1" option="$2"
  shift 2
  local spec missing=()
  for spec in "$@"; do
    case "$spec" in
    cmd:*)
      command -v "${spec#cmd:}" >/dev/null 2>&1 || missing+=("${spec#cmd:} command")
      ;;
    file:*)
      [ -e "${spec#file:}" ] || missing+=("${spec#file:}")
      ;;
    group:*)
      getent group "${spec#group:}" >/dev/null 2>&1 || missing+=("group ${spec#group:}")
      ;;
    *)
      fail "internal error: unknown requirement '$spec'"
      ;;
    esac
  done
  if [ "${#missing[@]}" -ne 0 ]; then
    local joined
    printf -v joined ', %s' "${missing[@]}"
    fail "$capability is missing ${joined#, }, requested by $option"
  fi
}

# preflight image|start resolves SSHD_BIN and reports every missing
# requirement of the requested capabilities before any side effect. It is the
# single definition of the md image contract: the specialized image build runs
# this script, which checks the image scope, and start.sh runs the start scope
# before preparing the container. The image scope omits the md SSH keys: the
# build copies them after installing coding agents, so the agent layer does not
# depend on them, and a missing key fails its own COPY instruction.
preflight() {
  local scope="$1"
  SSHD_BIN=""
  if command -v sshd >/dev/null 2>&1; then
    SSHD_BIN="$(command -v sshd)"
  elif [ -x /usr/sbin/sshd ]; then
    SSHD_BIN=/usr/sbin/sshd
  fi
  [ -n "$SSHD_BIN" ] || fail "md startup is missing sshd, requested by md start"

  local -a startup=(
    cmd:useradd cmd:groupadd cmd:usermod cmd:getent cmd:id
    cmd:chown cmd:chmod cmd:install cmd:awk cmd:mktemp cmd:find
    cmd:curl cmd:git cmd:grep cmd:groupmod cmd:head cmd:hostname cmd:passwd cmd:sleep cmd:stat cmd:su cmd:tr
    file:/etc/ssh/sshd_config
  )
  if [ "$scope" = start ]; then
    startup+=(file:/etc/ssh/ssh_host_ed25519_key "file:$MD_HOME/.ssh/authorized_keys")
  fi
  require_capability "md startup" "md start" "${startup[@]}"

  if [ -n "${MD_DISPLAY:-}" ]; then
    require_capability "the desktop capability" "md start -display (MD_DISPLAY)" \
      cmd:Xvnc cmd:startxfce4 cmd:pgrep cmd:seq cmd:tail cmd:tee \
      file:/root/vnc-start.sh file:/root/xvnc-monitor.sh file:/root/xfce-monitor.sh
  fi

  if [ -n "${MD_TAILSCALE:-}" ]; then
    require_capability "the Tailscale capability" "md start -tailscale (MD_TAILSCALE)" \
      cmd:tailscaled cmd:tailscale cmd:jq cmd:seq file:/dev/net/tun
  fi

  if [ -n "${MD_SUDO_PASSWORD:-}" ]; then
    require_capability "the sudo capability" "md start -sudo (MD_SUDO_PASSWORD)" \
      cmd:sudo cmd:chpasswd cmd:findmnt cmd:mount cmd:sort cmd:umount group:sudo
  fi
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -euo pipefail
  if [ $# -ne 0 ]; then
    fail "unexpected argument '$1'"
  fi
  preflight image
  log "image satisfies the md startup contract"
fi
