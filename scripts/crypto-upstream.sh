#!/usr/bin/env bash
# Checks that third_party/crypto is upstream at go.mod's version plus shard.patch, or makes it so with "update".
set -euo pipefail

cd "$(dirname "$0")/.."
copy=third_party/crypto
version=$(go mod edit -json | python3 -c 'import json, sys; print(next(r["Version"] for r in json.load(sys.stdin)["Require"] if r["Path"] == "golang.org/x/crypto"))')
work=$(mktemp -d)
trap 'chmod -R u+w "$work"; rm -rf "$work"' EXIT

grep -q "^golang.org/x/crypto $version," "$copy/UPSTREAM" || {
	echo "$copy/UPSTREAM does not name $version, the version go.mod requires" >&2
	exit 1
}
# Outside this module, so its replace line does not apply and the checksum database vouches for the download.
upstream=$(cd "$work" && go mod download -json "golang.org/x/crypto@$version" | python3 -c 'import json, sys; print(json.load(sys.stdin)["Dir"])')

mkdir "$work/want"
for dir in $(cd "$copy" && find . -name '*.go' -exec dirname {} \; | sort -u); do
	mkdir -p "$work/want/$dir"
	find "$upstream/$dir" -maxdepth 1 -type f ! -name '*_test.go' -exec cp {} "$work/want/$dir/" \;
done
cp "$upstream"/{LICENSE,PATENTS,go.mod,go.sum} "$work/want/"
chmod -R u+w "$work/want"
patch -s -p1 -d "$work/want" < "$copy/shard.patch"
cp "$copy"/{UPSTREAM,shard.patch} "$work/want/"

if [ "${1:-}" = update ]; then
	rm -rf "$copy"
	cp -R "$work/want" "$copy"
	exit
fi
diff -r "$work/want" "$copy"
echo "third_party/crypto is $version plus shard.patch"
