#!/usr/bin/env bash
# canitrace-snapshot.sh — fill the embedded canitrace snapshot
# (internal/instrument/canitrace/snapshot/api/v1) from the data release
# pinned in internal/instrument/canitrace/snapshot.pin.
#
# The archive is verified against the pinned sha256 (not the release's own
# .sha256 asset), its entries are checked before anything is extracted
# (regular files under api/v1/ only: no absolute paths, no "..", no links),
# and snapshot/api is then swapped for the new copy. snapshot/README.md is
# left alone. Running it again with the same pin gives the same files.
#
# Usage: canitrace-snapshot.sh   (make canitrace-snapshot)
set -euo pipefail
cd "$(dirname "$0")/.."

pkg=internal/instrument/canitrace
pin=$pkg/snapshot.pin
dest=$pkg/snapshot
repo=bronto-community/canitrace
asset=canitrace-api-v1.tar.gz

tag=$(sed -n 's/^tag=//p' "$pin")
want=$(sed -n 's/^sha256=//p' "$pin")
if [[ ! $tag =~ ^data-[A-Za-z0-9.-]+$ ]]; then
	echo "canitrace-snapshot: $pin: bad or missing tag: '$tag'" >&2
	exit 1
fi
if [[ ! $want =~ ^[0-9a-f]{64}$ ]]; then
	echo "canitrace-snapshot: $pin: bad or missing sha256: '$want'" >&2
	exit 1
fi

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	else
		shasum -a 256 "$1" | cut -d' ' -f1
	fi
}

tmp=$(mktemp -d)
stage=""
old=""
cleanup() {
	rm -rf "$tmp"
	[[ -n $stage ]] && rm -rf "$stage"
	[[ -n $old ]] && rm -rf "$old"
	return 0
}
trap cleanup EXIT

url="https://github.com/$repo/releases/download/$tag/$asset"
echo "canitrace-snapshot: downloading $tag"
curl -fsSL --retry 3 --proto '=https' -o "$tmp/$asset" "$url"

got=$(sha256 "$tmp/$asset")
if [[ $got != "$want" ]]; then
	echo "canitrace-snapshot: $asset from $tag has sha256 $got, $pin pins $want" >&2
	exit 1
fi

# Check every entry before extracting: a path under api/v1/ made of plain
# name characters with no "." or ".." component, and a regular file (the
# first column of a verbose listing is "-" for those in both GNU tar and
# bsdtar).
tar -tzf "$tmp/$asset" >"$tmp/names"
tar -tvzf "$tmp/$asset" | cut -c1 >"$tmp/types"
if [[ ! -s $tmp/names ]]; then
	echo "canitrace-snapshot: $asset is empty" >&2
	exit 1
fi
while IFS= read -r name; do
	if [[ ! $name =~ ^api/v1/[A-Za-z0-9._/-]+$ || /$name/ == */../* || /$name/ == */./* || $name == *//* ]]; then
		echo "canitrace-snapshot: $asset: refusing entry '$name'" >&2
		exit 1
	fi
done <"$tmp/names"
if grep -qv '^-$' "$tmp/types"; then
	echo "canitrace-snapshot: $asset: holds something other than regular files" >&2
	exit 1
fi
if ! grep -qx 'api/v1/index.json' "$tmp/names"; then
	echo "canitrace-snapshot: $asset has no api/v1/index.json" >&2
	exit 1
fi

mkdir "$tmp/x"
tar -xzf "$tmp/$asset" -C "$tmp/x" --no-same-owner
# Fixed modes, so the result doesn't depend on the archive's or the umask.
find "$tmp/x/api" -type d -exec chmod 0755 {} +
find "$tmp/x/api" -type f -exec chmod 0644 {} +

# Swap snapshot/api through siblings of snapshot/ (on the same file
# system, and outside the go:embed pattern so a crash leaves nothing
# embedded by accident).
stage=$(mktemp -d "$pkg/.snapshot-new.XXXXXX")
cp -R "$tmp/x/api" "$stage/api"
if [[ -e $dest/api ]]; then
	old=$(mktemp -d "$pkg/.snapshot-old.XXXXXX")
	mv "$dest/api" "$old/api"
fi
mv "$stage/api" "$dest/api"

echo "canitrace-snapshot: $dest/api/v1 now holds $tag ($(wc -l <"$tmp/names" | tr -d ' ') files)"
