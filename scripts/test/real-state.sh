#!/bin/sh
# Prints digests of the installed limctl and of the provider settings, here and on Windows, never their contents. Run it
# before and after tests and compare. Readings and logins are left out: running sessions change them all the time.
home=$(getent passwd "$(id -u)" | cut -d: -f6)
win=$(wslpath "$(cd /mnt/c && /mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe -NoProfile -Command "[Environment]::GetFolderPath('UserProfile')" 2>/dev/null | tr -d '\r')")
[ -d "$home/.claude" ] && [ -d "$win/AppData/Local" ] || { echo "real-state.sh: cannot find the real folders" >&2; exit 1; }
for f in "$home/.local/bin/limctl" "$home/.local/bin/limctl-winobserve.exe" "$home/.local/bin/agctl" "$home/.local/bin/agctl-winobserve.exe" "$home/.claude/settings.json" "$home/.claude/settings.local.json" "$home/.codex/config.toml" \
	"$home/.config/agent-supervisor/claude-status-line.json" "$home/.config/agent-supervisor/config.json" \
	"$win/AppData/Local/limctl/limctl-winobserve.exe" "$win/AppData/Local/limctl/claude-status-line.json" \
	"$win/AppData/Local/agctl/agctl-winobserve.exe" "$win/AppData/Local/agctl/claude-status-line.json" \
	"$win/.claude/settings.json" "$win/.claude/settings.local.json" "$win/.codex/config.toml"; do
	n=$(echo "$f" | sed "s#^$home#~#;s#^$win#WINDOWS#")
	if [ -f "$f" ]; then echo "$(sha256sum <"$f" | cut -c1-16) $n"; else echo "absent           $n"; fi
done
# Which version wrote the readings: another one here means that a test ran the wrong program.
for f in "$home/.local/state/agent-supervisor/claude-limits.json" "$win/AppData/Local/limctl/claude-limits.json" "$win/AppData/Local/agctl/claude-limits.json"; do
	[ -f "$f" ] && echo "format $(grep -o '"version":[0-9]*' "$f" | head -1) $(basename "$(dirname "$f")")"
done
exit 0
