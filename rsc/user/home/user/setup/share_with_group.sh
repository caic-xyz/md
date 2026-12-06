#!/bin/bash
# Share new home files with the md-share group at the owner's access, run at the end of each md-user build step.
#
# md's specialized build moves the account to the host UID/GID and leaves
# entries that md-share can use as their owner can in place (see
# rsc/specialized/root/setup/identity.sh). Entries already shared, from earlier
# steps, do not match, so a step's layer only gains the files it created.
#
# Entries the group cannot read stay private; the specialized build re-owns
# them. The home and ~/.ssh stay unshared, as sshd StrictModes requires.
# Symlinks are skipped: their owner and group grant nothing.
set -euo pipefail

find "$HOME" -xdev -mindepth 1 -path "$HOME/.ssh" -prune -o ! -type l -perm -g=r \
  \( ! -group md-share -o \( -perm -u=w ! -perm -g=w \) -o \( -perm -u=x ! -perm -g=x \) \) \
  -exec chgrp md-share {} + -exec chmod g=u {} +
