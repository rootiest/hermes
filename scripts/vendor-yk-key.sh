#!/usr/bin/env bash
# vendor-yk-key.sh: pin third_party/yk-key/yk-key to a yk-key release.
#
#   scripts/vendor-yk-key.sh TAG          e.g. v1.0.0 (make vendor-yk-key YK_KEY_TAG=v1.0.0)
#   scripts/vendor-yk-key.sh --check      the pinned copy still matches its recorded checksum (tests/run-tests.sh runs this)
#
# Fetches yk-key at TAG from its repository ($YK_KEY_REPO, default https://git.rootiest.dev/rootiest/yk-key), checks that it parses
# and reports the version TAG names, and writes it with third_party/yk-key/VERSION (the tag, the source URL and the sha256).
# The copy is never edited here: a change goes to the yk-key repository, gets a release, and is pinned again with this script.
set -euo pipefail
unset CDPATH
cd -- "$(dirname -- "$0")/.." || exit 1

DIR=third_party/yk-key
REPO=${YK_KEY_REPO:-https://git.rootiest.dev/rootiest/yk-key}

die() { echo "vendor-yk-key: $*" >&2; exit 1; }
field() { sed -n "s/^$1=//p" "$DIR/VERSION"; }

if [ "${1-}" = --check ]; then
  [ -f "$DIR/VERSION" ] && [ -f "$DIR/yk-key" ] || die "no pinned copy in $DIR"
  want=$(field sha256)
  have=$(sha256sum "$DIR/yk-key" | cut -d' ' -f1)
  [ "$want" = "$have" ] || die "$DIR/yk-key does not match the sha256 in $DIR/VERSION (edited by hand? pin a release instead)"
  exit 0
fi

tag=${1-}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "usage: vendor-yk-key.sh vX.Y.Z | --check"
url="$REPO/raw/tag/$tag/yk-key"

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
curl -fsSL --proto '=https' -o "$tmp" "$url" || die "could not fetch $url"
sh -n "$tmp" || die "$url does not parse"
version=$(sh "$tmp" --version) || die "$url --version failed"
[ "$version" = "yk-key ${tag#v}" ] || die "$url says '$version', not yk-key ${tag#v}"

install -m 755 "$tmp" "$DIR/yk-key"
{
  echo "tag=$tag"
  echo "source=$url"
  echo "sha256=$(sha256sum "$DIR/yk-key" | cut -d' ' -f1)"
} >"$DIR/VERSION"
echo "vendor-yk-key: pinned $DIR/yk-key to $tag"
