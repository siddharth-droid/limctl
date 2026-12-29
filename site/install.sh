#!/bin/sh
# Installs limctl for the current user:  curl -fsSL https://siddharth-droid.github.io/limctl/install.sh | sh
# It downloads one release, compares its checksum and copies the program to ~/.local/bin. No root, no settings changed.
set -eu
version=${LIMCTL_VERSION:-0.5.0-alpha.1}
from=${LIMCTL_FROM:-https://github.com/siddharth-droid/limctl/releases/download/v$version}
main() {
	[ "$(uname -s)-$(uname -m)" = Linux-x86_64 ] || { echo "limctl needs Linux, or Windows with WSL2, on a 64-bit Intel or AMD computer." >&2; exit 1; }
	for need in curl tar sha256sum; do command -v $need >/dev/null || { echo "$need is missing." >&2; exit 1; }; done
	name=limctl-$version-linux-amd64
	work=$(mktemp -d); trap 'rm -rf "$work"' EXIT; cd "$work"
	echo "Downloading limctl $version"
	curl -fsSLO "$from/$name.tar.gz"; curl -fsSLO "$from/$name.tar.gz.sha256"
	sha256sum -c "$name.tar.gz.sha256" >/dev/null || { echo "The checksum is wrong. Nothing was installed." >&2; exit 1; }
	tar xzf "$name.tar.gz"
	"./$name/install.sh"
}
main # last, so that a download that breaks off runs nothing
