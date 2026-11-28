#!/bin/sh
# Installs the firehose binary from the latest GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/kjulin/firehose/main/install.sh | sh
#
# FIREHOSE_VERSION=v0.1.0   install that release instead of the latest
# FIREHOSE_INSTALL_DIR=...  where to put the binary (default ~/.local/bin)
set -eu

repo="kjulin/firehose"
dir="${FIREHOSE_INSTALL_DIR:-$HOME/.local/bin}"
version="${FIREHOSE_VERSION:-}"

fail() { echo "install.sh: $*" >&2; exit 1; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) fail "unsupported system $(uname -s); firehose runs on Linux and macOS" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) fail "unsupported machine type $(uname -m)" ;;
esac

command -v curl >/dev/null || fail "curl is required"
command -v tar >/dev/null || fail "tar is required"

if [ -n "$version" ]; then
  base="https://github.com/$repo/releases/download/$version"
else
  base="https://github.com/$repo/releases/latest/download"
fi
archive="firehose_${os}_${arch}.tar.gz"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "downloading $base/$archive"
curl -fsSL -o "$tmp/$archive" "$base/$archive" || fail "download failed; is there a release for ${os}/${arch}?"
curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt" || fail "could not download checksums.txt"

want="$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")"
[ -n "$want" ] || fail "$archive is not listed in checksums.txt"
if command -v sha256sum >/dev/null; then
  got="$(sha256sum "$tmp/$archive" | awk '{ print $1 }')"
elif command -v shasum >/dev/null; then
  got="$(shasum -a 256 "$tmp/$archive" | awk '{ print $1 }')"
else
  fail "sha256sum or shasum is required to verify the download"
fi
[ "$want" = "$got" ] || fail "checksum mismatch for $archive"

tar -xzf "$tmp/$archive" -C "$tmp" firehose
mkdir -p "$dir"
install -m 0755 "$tmp/firehose" "$dir/firehose"

echo "installed $("$dir/firehose" --version) to $dir/firehose"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) echo "note: $dir is not on your PATH. Add this to your shell profile:"
     echo "  export PATH=\"\$PATH:$dir\"" ;;
esac
echo "next: firehose doctor"
