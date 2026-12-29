#!/bin/sh
# Installs or upgrades agctl for the current user. Needs no root and changes no settings.
#   ./install.sh [directory]     (default: ~/.local/bin)
set -eu
from=$(cd "$(dirname "$0")" && pwd)
to=${1:-$HOME/.local/bin}
[ "$(uname -s)-$(uname -m)" = Linux-x86_64 ] || { echo "This build is for Linux or WSL2 on a 64-bit Intel or AMD computer." >&2; exit 1; }
mkdir -p "$to"
to=$(cd "$to" && pwd)
files=agctl
case $(uname -r) in *[Mm]icrosoft*) files="agctl agctl-winobserve.exe" ;; esac
for f in $files; do
	cp "$from/$f" "$to/.$f.new" # beside the old one, then in one step, so that a running agctl is not disturbed
	chmod 755 "$to/.$f.new"
	mv -f "$to/.$f.new" "$to/$f"
done
echo "Installed $("$to/agctl" version) in $to"
case ":$PATH:" in
*":$to:"*) run=agctl ;;
*) run=$to/agctl
	echo "That directory is not in your PATH, so use the full name, or open a new terminal after adding it." ;;
esac
echo "Start with:   $run observe"
echo "Remove with:  $run uninstall"
