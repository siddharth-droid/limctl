#!/bin/sh
# Runs a command that can start Windows programs even if WSL has lost its entry for them, as happens when a container
# with a systemd of its own starts. It needs no root and changes nothing for others: the entry is made in a namespace
# that only the command sees, as the user it was. Needs Linux 6.7.
[ -e /proc/sys/fs/binfmt_misc/WSLInterop ] || [ -e /proc/sys/fs/binfmt_misc/WSLInterop-late ] && exec "$@"
exec unshare --user --map-root-user --mount sh -c '
	mount -t binfmt_misc none /proc/sys/fs/binfmt_misc && echo ":WSLInterop:M::MZ::/init:PF" >/proc/sys/fs/binfmt_misc/register || exit 1
	ids="--map-user=$1 --map-group=$2"; shift 2
	exec unshare --user $ids "$@"' sh "$(id -u)" "$(id -g)" "$@"
