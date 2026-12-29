#!/bin/sh
# cp3 installer — curl -fsSL https://raw.githubusercontent.com/WillyV3/cp3/main/install.sh | sh
# Fetches the latest GitHub release binary for this OS/arch into ~/.local/bin.
set -eu

REPO="WillyV3/cp3"
BIN_DIR="${CP3_BIN_DIR:-$HOME/.local/bin}"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
esac
case "$os" in linux|darwin) ;; *) echo "unsupported OS: $os" >&2; exit 1 ;; esac

tag=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | grep -o '"tag_name": *"[^"]*"' | cut -d'"' -f4)
[ -n "$tag" ] || { echo "could not resolve latest release" >&2; exit 1; }
version=${tag#v}

url="https://github.com/$REPO/releases/download/$tag/cp3_${version}_${os}_${arch}.tar.gz"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "$url" | tar -xz -C "$tmp"
mkdir -p "$BIN_DIR"
# By rename, never by writing over the file: a running `cp3 mcp` replaces itself
# when the binary at its path changes, and must not see half of one. The old
# binary stays beside it, so undoing an upgrade is: mv cp3.prev cp3
install -m 0755 "$tmp/cp3" "$BIN_DIR/cp3.new"
if [ -f "$BIN_DIR/cp3" ]; then cp -p "$BIN_DIR/cp3" "$BIN_DIR/cp3.prev"; fi
mv "$BIN_DIR/cp3.new" "$BIN_DIR/cp3"

SHARE_DIR="${CP3_SHARE_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/cp3}"
if [ -f "$tmp/adapters/pi/peer.ts" ]; then
  mkdir -p "$SHARE_DIR/adapters/pi"
  install -m 0644 "$tmp/adapters/pi/peer.ts" "$SHARE_DIR/adapters/pi/peer.ts.new"
  mv "$SHARE_DIR/adapters/pi/peer.ts.new" "$SHARE_DIR/adapters/pi/peer.ts"
fi

echo "cp3 $version installed to $BIN_DIR/cp3"
case ":$PATH:" in *":$BIN_DIR:"*) ;; *) echo "note: add $BIN_DIR to your PATH" ;; esac
echo "next: cp3 setup   (wires Claude Code MCP + statusline; a local network auto-starts on first use)"
echo "tip:  cp3 statusline prints a live peers segment — if you already have a custom"
echo "      statusline, append its output to yours to see the network at a glance"
