#!/bin/bash
# Install nvm, node.js, standalone pnpm, and global Node packages (as user).
set -euo pipefail
echo "- $0"

cd "$HOME"

# 1. Setup Node.js via NVM
if ! which nvm &>/dev/null; then
  # TODO: Update from time to time.
  # PROFILE=/dev/null prevents nvm from appending to .bashrc; PATH setup is in bash.d/30-nvm.sh.
  PROFILE=/dev/null curl -sSL -o- https://raw.githubusercontent.com/nvm-sh/nvm/v0.40.3/install.sh | bash
  # shellcheck disable=SC1090
  . ~/.nvm/nvm.sh
fi

if ! which node &>/dev/null; then
  nvm install --no-progress v26
fi

export PNPM_HOME="$HOME/.local/share/pnpm"
mkdir -p "$PNPM_HOME/bin"
export PATH="$PNPM_HOME/bin:$PATH"
# The shared Bash environment owns PATH; redirect the installer's shell configuration.
(
  config=$(mktemp)
  trap 'unlink "$config"' EXIT
  curl -fsSL https://get.pnpm.io/install.sh | ENV="$config" SHELL=/bin/sh sh -
)

# 2. Install Global Node Packages
# OpenCode's postinstall selects the executable from its platform-specific npm package.
# TODO: OpenCode 2 ships as @opencode/cli with the same `opencode` executable; move to it once
# caic and genai drive the OpenCode 2 CLI, and update both md install sites together.
pnpm add -g --allow-build=opencode-ai \
  agent-browser \
  @kilocode/cli \
  @earendil-works/pi-coding-agent \
  @openai/codex \
  @qwen-code/qwen-code \
  opencode-ai@1 \
  chrome-devtools-mcp \
  eslint \
  prettier \
  tsx \
  typescript \
  typescript-eslint \
  vscode-langservers-extracted
