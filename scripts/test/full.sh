#!/bin/bash
# The whole regression, in WSL:  full.sh [-race] [DIR]
# Builds everything first, so that nothing compiles beside the tests, and compares the installed limctl and the provider
# settings before and after. Results go to a new folder in DIR (default: ~/.local/state/limctl-tests).
#   AGSUP_CLAUDE, AGSUP_NODE (a folder), AGSUP_BWRAP, GATEB_CODEX   the real programs; tests without them are skipped
#   AGSUP_OLD                                                       archive of 0.4.1-alpha.1
set -u
race=; [ "${1:-}" = -race ] && { race=-race; shift; }
here=$(cd "$(dirname "$0")" && pwd); root=$(cd "$here/../.." && pwd)
base=${1:-$HOME/.local/state/limctl-tests}; mkdir -p "$base"; out=$(mktemp -d "$base/run-XXXXXX"); bin=$out/bin; mkdir "$bin"; echo "$out"
src=$out/src; mkdir "$src"; cp -r "$root/supervisor/." "$src"; cd "$src" || exit 1 # Linux's own disk
export GOPROXY=off GOFLAGS=-mod=readonly DISABLE_AUTOUPDATER=1
[ -e /proc/sys/fs/binfmt_misc/WSLInterop ] || echo "WSL has lost its entry for Windows programs; using a private one" >&2
win() { "$here/with-windows.sh" "$@"; }
{ gofmt -l .; go vet ./... && echo "vet linux ok"; GOOS=windows go vet ./cmd/limctl-winobserve $(go list ./internal/... | grep -E 'claudelimits|codexlimits|observe|realplaces|build') && echo "vet windows ok"; } >"$out/vet" 2>&1; cat "$out/vet"
for p in $(go list -f '{{if .TestGoFiles}}{{.ImportPath}}{{end}}' ./...); do go test $race -c -o "$bin/$(basename "$p").test" "$p" || exit 1; echo "$(basename "$p") $src/${p#agent-supervisor/}" >>"$out/packages"; done
winbin="$(wslpath "$(cd /mnt/c && win /mnt/c/Windows/System32/cmd.exe /d /c 'echo %TEMP%' 2>/dev/null | tr -d '\r')")"; [ -d "$winbin" ] || { echo "Windows does not answer" >&2; exit 1; }
winbin=$(mktemp -d "$winbin/limctl test.XXXXXX"); trap 'rm -rf "${winbin:?}"' EXIT
for p in cmd/limctl-winobserve internal/realplaces internal/codexlimits internal/build; do GOOS=windows go test -c -o "$winbin/$(basename $p).test.exe" ./$p || exit 1; done
GOOS=windows CGO_ENABLED=0 go build -o "$winbin/new.exe" ./cmd/limctl-winobserve || exit 1
if [ -n "${AGSUP_OLD:-}" ]; then mkdir "$out/old"; tar xzf "$AGSUP_OLD" -C "$out/old"; cp "$out"/old/*/agctl-winobserve.exe "$winbin/old.exe"; export AGSUP_OLD_AGCTL=$(echo "$out"/old/*/agctl); fi
# The helpers, for a Windows user who has nothing but a simulated Codex.
mkdir -p "$winbin/bin" "$winbin/user" "$winbin/local" "$winbin/roaming"; cp "$winbin/limctl-winobserve.test.exe" "$winbin/bin/codex.exe"; w=$(wslpath -w "$winbin")
for h in new old; do cat >"$out/$h.sh" <<H
#!/bin/sh
e=$h; [ "\$1" = check-isolated ] && e=new # the old one does not know the question; both get the same folders
exec "$here/with-windows.sh" /mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe -NoProfile -Command "\\\$env:USERPROFILE='$w\\user';\\\$env:LOCALAPPDATA='$w\\local';\\\$env:APPDATA='$w\\roaming';\\\$env:CODEX_HOME='$w\\codex';\\\$env:CLAUDE_CONFIG_DIR='$w\\claude';\\\$env:TEST_NOTES='$w\\notes.txt';\\\$env:PATH='$w\\bin'; & '$w\\\\\$e.exe' \$1; exit \\\$LASTEXITCODE"
H
chmod +x "$out/$h.sh"; done
export AGSUP_WINDOWS_HELPER=$out/new.sh AGSUP_WINDOWS_WANT='codex_rpc_read_windows 41' AGSUP_OLD_HELPER=$out/old.sh

win "$here/real-state.sh" >"$out/real.before" || exit 1
lane() { local n=$1 s; s=$(date +%s); shift; timeout 1500 "$@" >"$out/$n.log" 2>&1; echo "exit $? $n $(($(date +%s) - s))s" | tee -a "$out/summary"; }
cd "$src/internal/api"; real=$("$bin/api.test" -test.list '^TestReal|Alpha|OldHelper|NewHelper' | grep ^Test | paste -sd'|'); rest=$("$bin/api.test" -test.list . | grep ^Test | grep -vxE "$real" | paste -sd'|')
grep -vE '^(api|runtime|limctl-winobserve) ' "$out/packages" | while read -r n d; do cd "$d"; lane "$n" "$bin/$n.test" -test.v; done
lane api "$bin/api.test" -test.v -test.parallel 4 -test.run "^($rest)\$"
lane api-real "$bin/api.test" -test.v -test.parallel 2 -test.run "^($real)\$"
cd "$src/internal/runtime"; lane runtime "$bin/runtime.test" -test.v -test.parallel 4
cd "$winbin"; for t in ./*.test.exe; do lane "windows-$(basename "$t" .test.exe)" "$here/with-windows.sh" "$t" -test.v; done
win "$here/real-state.sh" >"$out/real.after" && cmp "$out/real.before" "$out/real.after" && echo "the real installation and settings are unchanged" | tee -a "$out/summary"
echo "linux: pass $(cat $(ls "$out"/*.log | grep -v windows-) | grep -c '^--- PASS'), windows: pass $(cat "$out"/windows-*.log | grep -c '^--- PASS')" | tee -a "$out/summary"
grep -H '^--- SKIP\|^--- FAIL\|DATA RACE\|^panic' "$out"/*.log | sed "s#$out/##" | tee -a "$out/summary"
echo DONE | tee -a "$out/summary"
