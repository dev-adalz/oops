#!/bin/sh
# Installs oops for the current user. No root needed.
set -eu
repo=dev-adalz/oops
dir=${OOPS_BIN:-$HOME/.local/bin}
case $(uname -s) in Linux) os=linux ;; Darwin) os=darwin ;; *) echo "Unsupported system: $(uname -s)" >&2; exit 1 ;; esac
case $(uname -m) in x86_64 | amd64) arch=amd64 ;; arm64 | aarch64) arch=arm64 ;; *) echo "Unsupported processor: $(uname -m)" >&2; exit 1 ;; esac
file=oops-$os-$arch
url=${OOPS_URL:-https://github.com/$repo/releases/latest/download}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
curl -fsSL -o "$file" "$url/$file"
curl -fsSL -o SHA256SUMS "$url/SHA256SUMS"
grep " $file\$" SHA256SUMS > want
if command -v sha256sum >/dev/null; then sha256sum -c want >/dev/null; else shasum -a 256 -c want >/dev/null; fi
mkdir -p "$dir"
chmod 755 "$file"
mv "$file" "$dir/oops"
echo "Installed $("$dir/oops" version) in $dir/oops"
case ":$PATH:" in *":$dir:"*) ;; *) echo "Add it to your PATH:  export PATH=\"$dir:\$PATH\"" ;; esac
echo "Try it:  oops demo"
echo "Then:    oops setup claude"
