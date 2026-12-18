#!/usr/bin/env bash
# Merge driver that auto-fixes conflicts made only of createdAt/generated_at style lines, the rest still conflict.

set -uo pipefail

base=$1
current=$2
other=$3
marker_size=${4:-7}
path=${5:-$current}

merged=$(mktemp)
trap 'rm -f "$merged"' EXIT

git merge-file -p --marker-size="$marker_size" \
  -L "current" -L "base" -L "incoming" \
  "$current" "$base" "$other" > "$merged"
conflicts=$?

if [[ $conflicts -eq 0 ]]; then
  cp -f "$merged" "$current"
  exit 0
fi
if [[ $conflicts -lt 0 || $conflicts -gt 127 ]]; then
  echo "merge-timestamp-lines: git merge-file failed on ${path}" >&2
  exit 1
fi

awk -v n="$marker_size" -v path="$path" '
  function repeat(c, k,   s) { s = ""; while (k-- > 0) s = s c; return s }
  BEGIN {
    open_m = repeat("<", n); base_m = repeat("|", n)
    sep_m = repeat("=", n); close_m = repeat(">", n)
    ts = "^[[:space:]]*\"?(createdAt|created_at|generatedAt|generated_at|updatedAt|updated_at)\"?[[:space:]]*:"
    state = 0; left = 0
  }
  function marker(line, m) { return line == m || index(line, m " ") == 1 }
  function only_timestamps(buf, cnt,   i) {
    if (cnt == 0) return 0
    for (i = 1; i <= cnt; i++) if (buf[i] !~ ts) return 0
    return 1
  }
  state == 0 && marker($0, open_m) { state = 1; hunk = $0 "\n"; oc = 0; tc = 0; next }
  state == 0 { print; next }
  state == 1 && marker($0, base_m) { state = 2; hunk = hunk $0 "\n"; next }
  (state == 1 || state == 2) && $0 == sep_m { state = 3; hunk = hunk $0 "\n"; next }
  state == 1 { ours[++oc] = $0; hunk = hunk $0 "\n"; next }
  state == 2 { hunk = hunk $0 "\n"; next }
  state == 3 && marker($0, close_m) {
    hunk = hunk $0 "\n"; state = 0
    if (only_timestamps(ours, oc) && only_timestamps(theirs, tc)) {
      for (i = 1; i <= tc; i++) print theirs[i]
      printf "merge-timestamp-lines: %s: took incoming timestamp line(s)\n", path > "/dev/stderr"
    } else {
      printf "%s", hunk; left++
    }
    next
  }
  state == 3 { theirs[++tc] = $0; hunk = hunk $0 "\n"; next }
  END { exit (left > 0 ? 1 : 0) }
' "$merged" > "$current"
