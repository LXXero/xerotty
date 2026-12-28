#!/bin/sh
# Capture the stacks of a hung xerotty GUI before killing it, into
# ~/.cache/xerotty/hang-<time>.txt. Ends the GUI (SIGQUIT); the daemon
# and its tabs are untouched, so start the GUI again afterwards.
#
#   tools/hang-dump.sh [pid]
#
# 1. Native stacks of every thread (eu-stack, or gdb when it is
#    missing). The main thread runs the render loop, so its stack says
#    where the GUI is stuck, C frames included.
# 2. Go stacks of every goroutine: SIGQUIT makes the Go runtime print
#    them to stderr. The GUI's stderr is often a console (/dev/tty1
#    under labwc) where all but the last screen scrolls away, so gdb
#    first points fd 2 at the same output file.
#
# Linux only. Needs sudo: ptrace_scope=1 stops attaching to a process
# that is not your child.
set -eu

pid=${1:-}
if [ -z "$pid" ]; then
    for p in $(pgrep -x xerotty); do
        case " $(tr '\0' ' ' <"/proc/$p/cmdline")" in
        *" serve"* | *" mcp"* | *" connect"*) ;;
        *) pid=$p; break ;;
        esac
    done
fi
[ -n "$pid" ] || { echo "hang-dump: no xerotty GUI process found" >&2; exit 1; }

out="$HOME/.cache/xerotty/hang-$(date +%Y%m%d-%H%M%S).txt"
mkdir -p "$(dirname "$out")"
{
    echo "xerotty GUI pid $pid, $(date -Is)"
    tr '\0' ' ' <"/proc/$pid/cmdline"; echo
    echo "== native stacks"
} >"$out"
if command -v eu-stack >/dev/null; then
    sudo eu-stack -p "$pid" >>"$out" 2>&1 || true
else
    sudo gdb -q -p "$pid" -batch -ex "thread apply all bt" >>"$out" 2>&1 || true
fi

echo "== Go stacks (SIGQUIT)" >>"$out"
# open(out, O_WRONLY|O_APPEND|O_CREAT = 1|1024|64, 0644) then dup2 onto 2.
sudo gdb -q -p "$pid" -batch \
    -ex "call (int)dup2((int)open(\"$out\", 1089, 420), 2)" -ex detach >/dev/null 2>&1 || true
kill -QUIT "$pid"
sleep 2
echo "hang-dump: wrote $out"
