#!/bin/bash
# Install Standalone LLM Tools: Amp, Claude (as user)
set -euo pipefail
echo "- $0"

cd "$HOME"

# Amp
curl -fsSL https://ampcode.com/install.sh | bash

# Claude Code
# Handling configuration linking for the installer
mkdir -p "$HOME/.claude"
if [ ! -f "$HOME/.claude/claude.json" ]; then
  echo "{}" >"$HOME/.claude/claude.json"
fi
ln -sf "$HOME/.claude/claude.json" "$HOME/.claude.json"
curl -fsSL https://claude.ai/install.sh | bash
rm "$HOME/.claude.json"
ln -sf "$HOME/.claude/claude.json" "$HOME/.claude.json"
