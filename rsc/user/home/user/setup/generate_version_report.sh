#!/bin/bash
# Generate version report for installed tools
# Should be run as 'user' to access user-installed tools (go, node, rust, etc.)

{
  echo "# Image Tool Versions"
  echo "Generated on $(date)"
  echo ""
  echo "| Tool | Version |"
  echo "| :--- | :--- |"

  check_version() {
    local name=$1
    local cmd=$2
    local version_flag=${3:---version}
    local filter=${4:-}

    if command -v "$cmd" >/dev/null 2>&1; then
      local version output
      # specific handling for some tools that output to stderr or have weird formats
      # shellcheck disable=SC2086 # intentional word splitting for multi-flag args
      output=$("$cmd" $version_flag 2>&1)
      if [ -n "$filter" ]; then
        version=$(echo "$output" | grep "$filter" | head -n 1 | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
      else
        version=$(echo "$output" | head -n 1 | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
      fi
      # Escape pipe symbols for markdown table
      version=${version//|/\\|}
      echo "| $name | $version |"
    else
      echo "| $name | Not found |"
    fi
  }

  # OS Info
  if [ -f /etc/os-release ]; then
    OS=$(grep PRETTY_NAME /etc/os-release | cut -d= -f2 | tr -d '"')
    echo "| OS | $OS |"
  fi

  # Languages
  check_version "Go" "go" "version"
  check_version "Python" "python3" "--version"
  check_version "Node.js" "node" "--version"
  check_version "Rust" "rustc" "--version"
  check_version "Java" "java" "-version"
  check_version "R" "Rscript" "--version"

  # Build Tools
  check_version "awk" "awk" "--version"
  check_version "Git" "git" "--version"
  check_version "Make" "make" "--version"
  check_version "Ninja" "ninja" "--version"
  check_version "CMake" "cmake" "--version"
  check_version "ccache" "ccache" "--version"
  check_version "Protocol Buffers Compiler" "protoc" "--version"
  check_version "Clang" "clang" "--version"
  check_version "LLVM" "llvm-config" "--version"
  check_version "GCC" "gcc" "--version"
  check_version "G++" "g++" "--version"
  check_version "ARM GCC (EABI)" "arm-linux-gnueabi-gcc" "--version"
  check_version "msgfmt" "msgfmt" "--version"

  # Utilities
  check_version "bc" "bc" "--version"
  check_version "GNU time" "/usr/bin/time" "--version"
  check_version "shellcheck" "shellcheck" "--version" "^version:"
  check_version "tokei" "tokei" "--version"
  check_version "shfmt" "shfmt" "--version"
  check_version "golangci-lint" "golangci-lint" "--version"
  check_version "delve" "dlv" "version" "^Version:"
  check_version "lldb" "lldb" "--version"
  check_version "llvm-lipo" "llvm-lipo" "--version" "LLVM version"
  check_version "objdump" "objdump" "--version"
  check_version "AArch64 objdump" "aarch64-linux-gnu-objdump" "--version"
  check_version "ARM EABI objdump" "arm-linux-gnueabi-objdump" "--version"
  check_version "radare2" "r2" "-v"
  check_version "strace" "strace" "-V"
  check_version "col" "col" "--version"
  check_version "yq" "yq" "--version"
  check_version "bubblewrap" "bwrap" "--version"
  check_version "Podman" "podman" "--version"
  check_version "Pasta" "pasta" "--version"
  check_version "jq" "jq" "--version"
  check_version "actionlint" "actionlint" "--version"
  check_version "curl" "curl" "--version"
  check_version "xxd" "xxd" "-v"
  check_version "SQLite" "sqlite3" "--version"
  check_version "sshpass" "sshpass" "-V"
  check_version "sudo" "sudo" "--version"
  check_version "asciinema" "asciinema" "--version"
  check_version "binwalk" "binwalk" "--version"
  check_version "pahole" "pahole" "--version"
  check_version "FFmpeg" "ffmpeg" "-hide_banner -version"
  check_version "ImageMagick" "magick" "--version"
  check_version "man" "man" "--version"
  check_version "tmux" "tmux" "-V"
  check_version "virt-inspector" "virt-inspector" "--version"

  # Editors / Tools
  check_version "Neovim" "nvim" "--version"
  check_version "Google Chrome" "google-chrome" "--version"
  check_version "Chromium" "chromium" "--version"
  check_version "Chrome DevTools MCP" "chrome-devtools-mcp" "--version"

  # Python Tools
  check_version "uv" "uv" "--version"
  check_version "black" "black" "--version"
  check_version "Pylint" "pylint" "--version"
  check_version "Ruff" "ruff" "--version"

  # Node.js Tools
  check_version "TypeScript" "tsc" "--version"
  check_version "Bun" "bun" "--version"
  check_version "pnpm" "pnpm" "--version"
  check_version "prettier" "prettier" "--version"
  check_version "agent-browser" "agent-browser" "--version"
  check_version "ESLint" "eslint" "--version"
  check_version "tsx" "tsx" "--version"

  # Android
  check_version "ADB" "adb" "version"
  check_version "Android CLI" "android" "--version"
  ANDROID_SDK_ROOT="$HOME/.local/share/android-sdk"
  if [ -d "$ANDROID_SDK_ROOT/build-tools" ]; then
    # shellcheck disable=SC2012
    VERSION=$(ls -1 "$ANDROID_SDK_ROOT/build-tools" 2>/dev/null | sort -V | tail -n 1)
    if [ -n "$VERSION" ]; then
      echo "| Android Build-Tools | $VERSION |"
    fi
  fi
  if [ -d "$ANDROID_SDK_ROOT/platforms" ]; then
    # shellcheck disable=SC2012
    VERSION=$(ls -1 "$ANDROID_SDK_ROOT/platforms" 2>/dev/null | sort -V | tail -n 1)
    if [ -n "$VERSION" ]; then
      echo "| Android Platform | $VERSION |"
    fi
  fi

  # Network Tools
  check_version "fping" "fping" "--version"
  check_version "iputils-ping" "ping" "-V"
  check_version "nmap" "nmap" "--version"
  check_version "tcptraceroute" "tcptraceroute" "--version"
  check_version "traceroute" "traceroute" "--version"
  check_version "tcpdump" "tcpdump" "--version"
  check_version "Tailscale" "tailscale" "version"

  # GitHub
  check_version "GitHub CLI" "gh" "--version"

  # AI Tools
  check_version "Claude CLI" "claude" "--version"
  check_version "Codex" "codex" "--version"
  check_version "DeepSeek Harness" "dsh" "--version"
  check_version "Kilo CLI" "kilo" "--version"
  check_version "Qwen Code" "qwen" "--version"
  check_version "Kimi CLI" "kimi" "--version"
  check_version "OpenCode" "opencode" "--version"
  check_version "Amp" "amp" "--version"
  check_version "pi" "pi" "--version"

}
