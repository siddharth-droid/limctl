#!/bin/bash
# Installs one archive over another in folders of their own, here and on Windows, uses both, and removes them again:
#   upgrade.sh OLD.tar.gz NEW.tar.gz      (both from 0.5.0 on: before that the program was called agctl)
# It checks what a tester would do by hand, with the exact files. No real folder is used, see isolate.sh.
set -u
old=$(realpath "$1"); new=$(realpath "$2"); here=$(cd "$(dirname "$0")" && pwd)
unpacked=$(mktemp -d /tmp/limctl-new.XXXXXX); tar xzf "$new" -C "$unpacked"
. "$here/isolate.sh" "$(echo "$unpacked"/*/limctl-winobserve.exe)"
bad=0; ok() { echo "ok    $1"; }; no() { echo "FAIL  $1"; bad=1; }
is() { if [ "$2" = "$3" ]; then ok "$1"; else no "$1: got '$2', want '$3'"; fi; }
has() { case $2 in *"$3"*) ok "$1" ;; *) no "$1: '$3' is not in: $2" ;; esac; }
hasnt() { case $2 in *"$3"*) no "$1: '$3' is in: $2" ;; *) ok "$1" ;; esac; }
sum() { [ -f "$1" ] && sha256sum <"$1" | cut -c1-16 || echo absent; }
A=$HOME/.local/bin/limctl; copy="$win_box/local/limctl/limctl-winobserve.exe"; wset="$win_box/user/.claude/settings.json"; lset=$HOME/.claude/settings.json
wread="$win_box/local/limctl/claude-limits.json"; lread=$XDG_STATE_HOME/agent-supervisor/claude-limits.json
export PATH=$HOME/.local/bin:/usr/bin:/bin
install() { rm -rf "$box/unpack"; mkdir "$box/unpack"; (cd "$(dirname "$1")" && sha256sum -c "$(basename "$1").sha256" >/dev/null) && tar xzf "$1" -C "$box/unpack" && "$box"/unpack/*/install.sh >"$box/install.log"; }
# What Claude Code sends to a status line. The shell runs the command from the settings, as Claude Code does.
say() { python3 -c 'import json,sys,time
n=int(time.time()); print(json.dumps({"session_id":sys.argv[1],"cost":{"total_api_duration_ms":int(sys.argv[2])},"rate_limits":{"five_hour":{"used_percentage":float(sys.argv[3]),"resets_at":n-n%600+7200},"seven_day":{"used_percentage":40,"resets_at":n-n%600+90000}}}))' "$@"; }
line() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1],encoding="utf-8-sig"))["statusLine"]["command"])' "$1"; }
lin() { say "$@" | sh -c "$(line "$lset")" 2>&1; }
bash_exe="/mnt/c/Program Files/Git/bin/bash.exe"
win() { say "$@" | (cd /mnt/c && "$bash_exe" -c "$(line "$wset")") 2>&1; }

mkdir -p "$HOME/.claude" "$win_box/user/.claude"
printf '{\n  "model": "x",\n  "statusLine": { "type": "command", "command": "cat >/dev/null; echo mine" }\n}\n' >"$lset"
printf '{\r\n  "theme": "dark"\r\n}\r\n' >"$wset"
l0=$(sum "$lset"); w0=$(sum "$wset")

echo "== first installation: $(basename "$old")"
install "$old"; oldv=$("$A" version); echo "      $oldv"
"$A" claude-limits on --yes >/dev/null && "$A" claude-limits on --yes --windows >/dev/null && ok "limits on, both sides"
is "own status line still shows" "$(lin a 0 30)" mine; lin a 5 35 >/dev/null; win b 0 50; win b 5 55
s=$("$A" claude-limits)
has "old version, here" "$s" "35% used"; has "old version, Windows" "$s" "55% used"
c0=$(sum "$copy")

echo "== upgrade: $(basename "$new")"
install "$new"; echo "      $("$A" version)"
[ "$("$A" version)" != "$oldv" ] && ok "another version" || no "same version"
s=$("$A" claude-limits)
has "readings kept, here" "$s" "35% used"; has "readings kept, Windows" "$s" "55% used"; hasnt "nothing uncertain" "$s" uncertain
(cd "$box" && exec "$A" observe --addr 127.0.0.1:7794 >"$box/observe.log" 2>&1) & 
get() { curl -s -m 5 -H "Authorization: Bearer $(cat "$XDG_STATE_HOME/agent-supervisor/api-token" 2>/dev/null)" "http://127.0.0.1:7794/api/v1/$1"; }
for _ in $(seq 60); do sleep 0.5; case $(get overview) in *claude_status_line_windows*) break ;; esac; done
o=$(get overview); has "page: here" "$o" claude_status_line_wsl; has "page: Windows" "$o" claude_status_line_windows
has "page: Windows is watched" "$(echo "$o" | python3 -c 'import json,sys; print(json.load(sys.stdin)["external"]["windows"]["state"])')" live
for _ in $(seq 20); do [ "$(sum "$copy")" != "$c0" ] && break; sleep 0.5; done
is "Claude Code on Windows runs the new helper" "$(sum "$copy")" "$(sum "$HOME/.local/bin/limctl-winobserve.exe")"
is "own status line still shows" "$(lin a 9 36)" mine; win b 9 56
s=$("$A" claude-limits); has "new reading, here" "$s" "36% used"; has "new reading, Windows" "$s" "56% used"
kill "$(pgrep -f "^$A observe")"; wait; ok "observer ended"

echo "== back to $(basename "$old"), which is not supported"
cp "$lread" "$box/l.json"; cp "$wread" "$box/w.json"; install "$old"
s=$("$A" claude-limits 2>&1); has "it says so" "$s" "format this version does not know"; hasnt "no invented number" "$s" "%"
is "Claude Code goes on" "$(lin a 12 37)" mine; is "also on Windows" "$(win b 12 57)" ""
install "$new"; cp "$box/l.json" "$lread"; cp "$box/w.json" "$wread"

echo "== readings of a later version, and damaged ones"
echo '{"version":9,"limits":{"five_hour":{"used_percent":0}}}' >"$lread"; cp "$lread" "$wread"; n0=$(sum "$lread")
"$A" claude-limits on --yes --windows >/dev/null 2>&1; "$HOME/.local/bin/limctl-winobserve.exe" claude-limits on --yes >/dev/null 2>&1
is "Claude Code goes on" "$(lin a 20 38)" mine; is "also on Windows" "$(win b 20 58)" ""
is "kept, here" "$(sum "$lread")" "$n0"; is "kept, Windows" "$(sum "$wread")" "$n0"
s=$("$A" claude-limits 2>&1); has "explained" "$s" "newer version of limctl"; hasnt "no invented number" "$s" "%"
printf '{"version":3,"lim' >"$wread"; win b 21 59; s=$("$A" claude-limits status --windows)
has "damaged: explained" "$s" "damaged"; has "damaged: started anew" "$s" "59% used"; is "damaged: kept" "$(cat "$wread.damaged")" '{"version":3,"lim'
"$A" claude-limits clear >/dev/null; "$A" claude-limits clear --windows >/dev/null; has "cleared" "$("$A" claude-limits)" "no reading yet"

echo "== limits off and uninstall"
"$A" claude-limits off --yes >/dev/null; is "settings here, same bytes" "$(sum "$lset")" "$l0"
"$A" claude-limits off --yes --windows >/dev/null; is "settings on Windows, same bytes" "$(sum "$wset")" "$w0"
"$A" claude-limits on --yes >/dev/null; "$A" claude-limits on --yes --windows >/dev/null
"$A" uninstall --yes >"$box/uninstall.log" 2>&1 || no "uninstall: $(cat "$box/uninstall.log")"
is "after uninstall, here" "$(sum "$lset")" "$l0"; is "after uninstall, Windows" "$(sum "$wset")" "$w0"
is "programs gone" "$(ls "$HOME/.local/bin")" ""; is "helper copy gone" "$(sum "$copy")" absent
left=$(pgrep -af "$box" | grep -v upgrade.sh); is "no process left" "$left" ""

echo "== first run in an empty home"
rm -rf "${XDG_STATE_HOME:?}/agent-supervisor" "${XDG_CONFIG_HOME:?}/agent-supervisor"; install "$new"
began=$(date +%s)
(cd "$box" && exec "$A" observe --addr 127.0.0.1:7794 >"$box/observe.log" 2>&1) &
for _ in $(seq 60); do grep -q Dashboard "$box/observe.log" && break; sleep 0.5; done; echo "      after $(($(date +%s) - began)) seconds"
kill "$(pgrep -f "^$A observe")"; wait
has "it starts and says where" "$(cat "$box/observe.log")" "http://localhost:7794"
"$A" uninstall --yes --data >/dev/null 2>&1; is "data gone when asked" "$(ls "$XDG_STATE_HOME" "$XDG_CONFIG_HOME" 2>/dev/null | grep agent-supervisor)" ""
rm -rf "${unpacked:?}"
[ $bad = 0 ] && echo "ALL OK" || { echo "SOMETHING FAILED"; exit 1; }
