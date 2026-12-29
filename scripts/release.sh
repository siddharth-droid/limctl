#!/bin/sh
# Builds a release into dist/: one archive and its checksum. It downloads nothing and publishes nothing.
#   scripts/release.sh [--personal] 0.5.0
set -eu
personal=0
if [ "${1:-}" = "--personal" ]; then
	personal=1
	shift
fi
version=${1:?usage: scripts/release.sh [--personal] VERSION}
root=$(cd "$(dirname "$0")/.." && pwd)
if [ "$personal" -eq 1 ]; then
	build_version=$version-personal
	name=limctl-$build_version-linux-amd64
else
	build_version=$version
	name=limctl-$version-linux-amd64
fi
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
out=$work/$name
mkdir -p "$out" "$root/dist"
# Neither the commit nor its time goes into the archive, because the history is private. They are printed here.
commit=$(git -C "$root" rev-parse --short HEAD 2>/dev/null || echo unknown)
[ -z "$(git -C "$root" status --porcelain 2>/dev/null)" ] || commit=$commit-modified
if [ "$personal" -eq 1 ]; then
	echo "Building PERSONAL (not for sharing) $version from $commit" >&2
else
	echo "Building $version from $commit" >&2
fi
cd "$root/supervisor"
export CGO_ENABLED=0 GOARCH=amd64 GOFLAGS="-mod=readonly -buildvcs=false" GOPROXY=off
flags="-s -w -X agent-supervisor/internal/build.Version=$build_version"
GOOS=linux go build -trimpath -ldflags "$flags" -o "$out/limctl" ./cmd/limctl
GOOS=windows go build -trimpath -ldflags "$flags" -o "$out/limctl-winobserve.exe" ./cmd/limctl-winobserve

# The licences of everything that is inside the two programs.
{
	echo "limctl contains the software below, under these licences."
	printf '\n==== The Go standard library ====\n\n'
	cat "$(go env GOROOT)/LICENSE"
	for p in "$out/limctl" "$out/limctl-winobserve.exe"; do go version -m "$p" | awk '$1 == "dep" { print $2 "@" $3 }'; done | sort -u | while read -r m; do
		dir=$(go list -m -f '{{.Dir}}' "${m%@*}")
		printf '\n==== %s ====\n\n' "$m"
		found=
		for f in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE*; do [ -f "$f" ] && cat "$f" && found=1; done
		[ "$found" ] || { echo "no licence found for $m" >&2; exit 1; }
	done
	printf '\n==== Typefaces in the dashboard ====\n\n'
	cat "$root/supervisor/internal/api/web/fonts/LICENSES.txt"
} >"$out/THIRD_PARTY_LICENSES"
cp "$root/scripts/install.sh" "$root/LICENSE" "$root/README.md" "$out/"
if [ "$personal" -eq 1 ]; then
	echo "Personal build of limctl $version, for the author's own use. Please get a release instead." >"$out/PERSONAL_BUILD_DO_NOT_SHARE.txt"
	chmod 644 "$out/PERSONAL_BUILD_DO_NOT_SHARE.txt"
fi
chmod 644 "$out/README.md" "$out/LICENSE" "$out/THIRD_PARTY_LICENSES"
chmod 755 "$out/limctl" "$out/install.sh"
tar -C "$work" --sort=name --owner=0 --group=0 --numeric-owner --mtime="@0" -czf "$root/dist/$name.tar.gz" "$name"
cd "$root/dist"
sha256sum "$name.tar.gz" >"$name.tar.gz.sha256"
cat "$name.tar.gz.sha256"
