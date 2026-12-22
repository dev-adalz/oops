#!/usr/bin/env bash
# Times oops on a throwaway tree. Usage: scripts/bench.sh [files] (default 50000)
set -euo pipefail
N=${1:-50000}
BIN=$(cd "$(dirname "$0")/.." && pwd)/oops
T=$(mktemp -d "${TMPDIR:-/tmp}/oops-bench.XXXXXX")
trap 'rm -rf "$T"' EXIT
export OOPS_HOME=$T/store OOPS_NO_TIDY=1 OOPS_VAULT_SOCK=$T/none
python3 - "$T/data" "$N" <<'P'
import os,sys
d,n=sys.argv[1],int(sys.argv[2])
for i in range(n):
    p=f"{d}/{i//1000}/{i//50%20}"
    if i%50==0: os.makedirs(p,exist_ok=True)
    with open(f"{p}/{i}.dat","wb") as f: f.write(os.urandom(4096+i%8192))
P
sum() { (cd "$T/data" && find . -type f -print0 | sort -z | xargs -0 sha256sum | sha256sum); }
t() { local l=$1 a b; shift; a=$(date +%s%N); "$@" >/dev/null; b=$(date +%s%N); printf '%-36s %6d ms\n' "$l" $(((b-a)/1000000)); }
echo "$N files, $(du -sh "$T/data" | cut -f1)"
before=$(sum)
t "start-up (oops version)" "$BIN" version
t "first save" "$BIN" save "$T/data"
t "save again, nothing changed" "$BIN" save "$T/data"
echo x >> "$T/data/0/0/0.dat"
t "diff, 1 file changed" "$BIN" diff "$T/data"
t "save, 1 file changed" "$BIN" save "$T/data"
hook() { printf '{"session_id":"b","cwd":"%s","hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"1","tool_input":{"command":"%s"}}' "$T/data" "$1" | "$BIN" hook; }
t "agent hook, command that only reads" hook "ls -la"
t "agent hook, any other command" hook "make thing"
t "undo, 1 file" "$BIN" undo "$T/data/0/0/0.dat" --id "$("$BIN" list "$T/data" | grep -o '"id":"[^"]*"' | tail -1 | cut -d'"' -f4)"
"$BIN" save "$T/data" >/dev/null
rm -rf "$T/data"
t "undo, whole folder deleted" "$BIN" undo "$T/data"
[ "$before" = "$(sum)" ] && echo "every file verified identical" || { echo "MISMATCH"; exit 1; }
