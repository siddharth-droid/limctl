# Sourced by the scripts beside it:  . isolate.sh HELPER
# Gives everything started afterwards folders of its own, here and on Windows, and proves it before anything starts.
# HELPER is a present limctl-winobserve.exe, which is only asked where it would work.
real_home=$(getent passwd "$(id -u)" | cut -d: -f6)
box=$(mktemp -d /tmp/limctl-box.XXXXXX)
win_temp=$(cd /mnt/c && /mnt/c/Windows/System32/cmd.exe /d /c 'echo %TEMP%' 2>/dev/null | tr -d '\r')
trap 'rm -rf "${box:?}" "${win_box:-$box}"' EXIT
[ -n "$win_temp" ] || { echo "isolate.sh: Windows does not answer" >&2; exit 1; }
win_box=$(mktemp -d "$(wslpath "$win_temp")/limctl box.XXXXXX")
mkdir -p "$box/home" "$win_box/user" "$win_box/local" "$win_box/roaming"
export HOME="$box/home" XDG_CONFIG_HOME="$box/home/.config" XDG_STATE_HOME="$box/home/.local/state" TMUX_TMPDIR="$box"
export USERPROFILE="$(wslpath -w "$win_box/user")" LOCALAPPDATA="$(wslpath -w "$win_box/local")" APPDATA="$(wslpath -w "$win_box/roaming")"
export CODEX_HOME="$box/home/.codex" WSLENV=USERPROFILE:LOCALAPPDATA:APPDATA:CODEX_HOME/p:CLAUDE_CONFIG_DIR/p
mkdir -p "$CODEX_HOME"
unset CLAUDE_CONFIG_DIR CLAUDECODE ANTHROPIC_API_KEY OPENAI_API_KEY TMUX
case $HOME in "$real_home"*) echo "isolate.sh: the home folder is the real one" >&2; exit 1 ;; esac
[ "$("$1" check-isolated | tr -d '\r')" = isolated ] || { echo "isolate.sh: Windows is not isolated, nothing was started" >&2; exit 1; }
