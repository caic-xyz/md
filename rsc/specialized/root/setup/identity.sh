#!/bin/bash
# Copyright 2026 Marc-Antoine Ruel. All rights reserved.
# Use of this source code is governed under the Apache License, Version 2.0
# that can be found in the LICENSE file.

# Place the development account at md's container UID/GID; the specialized build runs it once.
#
# The build runs it as root after the contract check and before installing
# coding agents, so agent files are written with the final owner. An account
# already at the identity is left unchanged. Startup then finds the account at
# the requested identity: rewriting ownership in a container would copy every
# changed file into its writable layer.
#
# Moving an account renumbers it and its primary group without re-owning
# content the md-share group can use as its owner can: md-user's build gives
# its home to md-share (rsc/user/home/user/setup/share_with_group.sh) and makes
# the account a member, so re-owning every file, which would duplicate the
# whole home in this layer, is unnecessary. Among the entries the account
# owned, the build re-owns:
# - the home and ~/.ssh, which sshd StrictModes requires the account to own;
# - Git repositories (each .git, its worktree, and the directories under .git):
#   Git refuses a worktree, .git or gitdir another user owns;
# - read-only directories, which their owner can make writable to remove
#   content, as `go clean -modcache` does;
# - every other entry except symlinks, unless md-share owns it and its group
#   bits include the owner's.
# On a base image without md-share, every entry the account owned except
# symlinks is re-owned. A re-owned entry in the old primary group moves to the
# new GID; one in another group keeps it. Entries another account owns in the
# primary group follow the group's new GID.
#
# Usage: identity.sh UID GID

set -euo pipefail

# shellcheck source=SCRIPTDIR/check.sh
source /root/setup/check.sh

if [ $# -ne 2 ]; then
  fail "usage: identity.sh UID GID"
fi
target_uid="$1"
target_gid="$2"
for id in "$target_uid" "$target_gid"; do
  case "$id" in
  "" | *[!0-9]* | 0)
    fail "invalid non-root UID/GID '$id'"
    ;;
  esac
done

# reject_collision FILE ID NAME KIND fails when an entry other than NAME in
# FILE holds ID: sharing it would give md's account another account's files.
reject_collision() {
  local file="$1" id="$2" name="$3" kind="$4" owner
  owner="$(awk -F: -v id="$id" -v name="$name" '$3 == id && $1 != name { print $1; exit }' "$file")"
  if [ -n "$owner" ]; then
    fail "md cannot map $name to host $kind $id: it is already used by '$owner'"
  fi
}

# set_id FILE NAME FIELD ID rewrites FIELD of entry NAME. usermod -u would also
# walk the home and re-own every file the account owns.
set_id() {
  local file="$1" name="$2" field="$3" id="$4" tmp
  tmp="$(mktemp)"
  if ! awk -F: -v OFS=: -v name="$name" -v field="$field" -v id="$id" '
    $1 == name { $field = id; found = 1 }
    { print }
    END { exit found != 1 }
  ' "$file" >"$tmp"; then
    rm -f "$tmp"
    fail "$name is missing from $file"
  fi
  cat "$tmp" >"$file"
  rm -f "$tmp"
}

if ! id -u "$MD_USER" >/dev/null 2>&1; then
  reject_collision /etc/passwd "$target_uid" "$MD_USER" UID
  reject_collision /etc/group "$target_gid" "$MD_USER" GID
  if getent group "$MD_USER" >/dev/null 2>&1; then
    groupmod --gid "$target_gid" "$MD_USER"
  else
    groupadd --gid "$target_gid" "$MD_USER"
  fi
  useradd --uid "$target_uid" --gid "$target_gid" --home-dir "$MD_HOME" --shell /bin/bash --create-home "$MD_USER"
  log "created the $MD_USER account (UID/GID $target_uid:$target_gid)"
  exit 0
fi

old_uid="$(id -u "$MD_USER")"
old_gid="$(id -g "$MD_USER")"
group="$(id -gn "$MD_USER")"
reject_collision /etc/passwd "$target_uid" "$MD_USER" UID
reject_collision /etc/group "$target_gid" "$group" GID
if [ "$old_uid:$old_gid" = "$target_uid:$target_gid" ]; then
  log "$MD_USER account already has UID/GID $target_uid:$target_gid"
  exit 0
fi
set_id /etc/passwd "$MD_USER" 3 "$target_uid"
set_id /etc/passwd "$MD_USER" 4 "$target_gid"
set_id /etc/group "$group" 3 "$target_gid"
owner="$target_uid:$target_gid"
reown=(-uid "$old_uid")
share_gid="$(getent group md-share | awk -F: '{ print $3 }')" || true
if [ -n "$share_gid" ]; then
  reown+=(\(
    -path "$MD_HOME" -o -path "$MD_HOME/.ssh" -o -path "$MD_HOME/.ssh/*"
    -o -name .git -o \( -type d \( -path '*/.git/*' -o ! -perm -u=w \) \)
    -o ! -gid "$share_gid"
    -o \( -perm -u=r ! -perm -g=r \) -o \( -perm -u=w ! -perm -g=w \) -o \( -perm -u=x ! -perm -g=x \)
    \))
fi
regroup=(-false)
if [ "$old_gid" != "$target_gid" ]; then
  regroup=(! -uid "$old_uid" -gid "$old_gid")
fi
# Each .git path is also printed so its worktree is re-owned below. -xdev keeps
# the walk inside the image filesystem; chown -h never follows a symlink.
keep_group=(\( -gid "$old_gid" -exec chown -h "$owner" {} + -o -exec chown -h "$target_uid" {} + \))
find "$MD_HOME" -xdev \( -name .git -print0 -o -true \) ! -type l \( \
  \( "${reown[@]}" \) "${keep_group[@]}" \
  -o "${regroup[@]}" -exec chown -h ":$target_gid" {} + \) |
  while IFS= read -r -d '' git; do
    find "${git%/.git}" -maxdepth 0 -uid "$old_uid" "${keep_group[@]}"
  done
log "moved the $MD_USER account from UID/GID $old_uid:$old_gid to $owner"
