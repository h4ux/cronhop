#!/bin/sh
# Install cronhop and start it as a service (systemd on Linux, launchd on macOS).
#
#   curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh -s -- --web 127.0.0.1:8787
#
# Options:
#   --web ADDR       also serve the web UI on ADDR (e.g. 127.0.0.1:8787)
#   --no-service     only install the binary
#   --version vX.Y.Z install that release instead of the latest
#   --join           join the fleet of the cronhop controller on your Tailscale network (lets it in)
#
# As root: installs to /usr/local/bin and a system service. Otherwise: ~/.local/bin and a user service.
set -eu

REPO="h4ux/cronhop"
WEB=""
SERVICE=1
VERSION="latest"
JOIN=0
while [ $# -gt 0 ]; do
  case "$1" in
    --web) WEB="${2:?--web needs an address}"; shift 2 ;;
    --no-service) SERVICE=0; shift ;;
    --version) VERSION="${2:?--version needs a tag}"; shift 2 ;;
    --join) JOIN=1; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in linux|darwin) ;; *) echo "unsupported OS: $os" >&2; exit 1 ;; esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;;
esac

if [ "$VERSION" = latest ]; then
  base="https://github.com/$REPO/releases/latest/download"
else
  base="https://github.com/$REPO/releases/download/$VERSION"
fi
file="cronhop_${os}_${arch}.tar.gz"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading $file ($VERSION)..."
curl -fsSL "$base/$file" -o "$tmp/$file"
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"
want=$(grep " $file\$" "$tmp/checksums.txt" | cut -d' ' -f1)
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$tmp/$file" | cut -d' ' -f1)
else
  got=$(shasum -a 256 "$tmp/$file" | cut -d' ' -f1)
fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "checksum mismatch for $file, not installing" >&2
  exit 1
fi
tar -xzf "$tmp/$file" -C "$tmp" cronhop

if [ "$(id -u)" = 0 ]; then dir=/usr/local/bin; else dir="$HOME/.local/bin"; fi
mkdir -p "$dir"
cp "$tmp/cronhop" "$dir/cronhop.new"
chmod 755 "$dir/cronhop.new"
mv "$dir/cronhop.new" "$dir/cronhop"
echo "Installed $dir/cronhop ($("$dir/cronhop" version))"
case ":$PATH:" in *":$dir:"*) ;; *) echo "note: $dir is not in your PATH; add it to use the cronhop command" ;; esac

if [ "$SERVICE" = 1 ]; then
  if [ -n "$WEB" ]; then
    "$dir/cronhop" install --web "$WEB"
    echo "Web UI: http://$WEB  (token: $("$dir/cronhop" web-token))"
  else
    "$dir/cronhop" install
  fi
fi
if [ "$JOIN" = 1 ]; then
  "$dir/cronhop" fleet join --yes
  exit 0
fi
echo "Next: cronhop edit   (add jobs)   or   cronhop import ssh://user@host   (copy a server's crontab)"
