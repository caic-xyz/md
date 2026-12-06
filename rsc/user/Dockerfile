# syntax=docker/dockerfile:1.6

# Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
# source code is governed by an Apache License, Version 2.0 that can be found
# in the LICENSE file.
#
# Dockerfile to create md-user: user-level tooling built on top of
# md-root. Rebuilt weekly; the root layer is inherited from md-root.

ARG BASE_ROOT_IMAGE=ghcr.io/caic-xyz/md-root:latest
FROM ${BASE_ROOT_IMAGE} AS final
LABEL org.opencontainers.image.source=https://github.com/caic-xyz/md \
      org.opencontainers.image.licenses=Apache-2.0

# md-share owns the home's shared content; share_with_group.sh assigns it.
# md's specialized build moves the account to the host UID/GID and leaves
# md-share-owned content in place, so the account uses it through this group.
# GID 65520 starts the 65520-65533 block that Debian Policy reserves and
# systemd documents as unused (docs/UIDS-GIDS.md), so it names no real host
# group on a bind mount; it is below 65536, which rootless Podman's default
# subordinate range maps.
RUN groupadd --gid 65520 md-share && usermod -aG md-share user

USER user
WORKDIR /home/user
SHELL ["/bin/bash", "-lc"]

# Copy all /home/user files.
COPY --chown=user:user home/user/ /home/user/

# Apply the setup-only curl policy without changing curl behavior in the final container.
ARG CURL_HOME=/home/user/setup

# Set GITHUB_TOKEN for setup scripts if the secret is available.
# Each RUN gets its own layer for better caching and smaller diffs. Each ends
# with share_with_group.sh so the files it created are shared in its own layer:
# a separate recursive step would copy every file into another.
RUN mkdir -p /home/user/.ssh /home/user/.cache/go-build /home/user/go/pkg && chmod 0700 /home/user/.ssh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=cache,target=/home/user/.cache/go-build,uid=1000 \
    --mount=type=cache,target=/home/user/go/pkg/mod,uid=1000 \
    --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'Go' /home/user/setup/1_go.sh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'Node.js' /home/user/setup/2_nodejs.sh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'Bun' /home/user/setup/3_bun.sh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'Android SDK' /home/user/setup/4_android.sh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'Rust' /home/user/setup/5_rust.sh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'Python' /home/user/setup/6_python.sh && \
    /home/user/setup/share_with_group.sh

RUN --mount=type=secret,id=github_token,uid=1000 \
    if [ -f /run/secrets/github_token ]; then export GITHUB_TOKEN=$(cat /run/secrets/github_token); fi && \
    measure_exec.sh 'LLM Tools' /home/user/setup/7_llm_tools.sh && \
    /home/user/setup/share_with_group.sh

# Remove lines that installers (nvm, bun, opencode) appended to .bashrc.
RUN measure_exec.sh 'Bashrc Cleanup' /home/user/setup/bashrc_cleanup.sh && \
    /home/user/setup/share_with_group.sh

# Generate tool version report
SHELL ["/bin/bash", "-ilc"]
RUN measure_exec.sh 'Version Report' /home/user/setup/generate_version_report.sh > /home/user/src/tool_versions.md && \
    /home/user/setup/share_with_group.sh

USER root
SHELL ["/bin/bash", "-c"]

# Stage to export reports
FROM scratch AS reports
COPY --from=final /home/user/src/tool_versions.md /
COPY --from=final /var/log/build_timings.md /

FROM final
