#!/usr/bin/env bash
# ms — shortcuts for ./mediashrink (works from any cwd; cd's to its own folder)
set -euo pipefail
cd "$(dirname "$(readlink -f "$0")")"

BIN=./mediashrink
PLEX="${PLEX_URL:-https://plex:32400}"

die() { echo "ms: $*" >&2; exit 1; }

usage() {
  cat <<'EOF'
ms — mediashrink shortcuts

  ./ms movies  [--size N] [--dry] [--yes]    Plex "Movies"     (default min-size 8 GB)
  ./ms tv      [--size N] [--dry] [--yes]    Plex "TV Shows"   (default min-size 1 GB)
  ./ms all     [--size N] [--dry] [--yes]    Movies then TV Shows
  ./ms file    <path> [--yes] [--dry]        one file (always --replace)
  ./ms fs      [--size N] [--dry] [--yes]    filesystem scan of /mnt/Media (no Plex)
  ./ms history [N]                           last N runs from ~/.config/media-convert (default 10)
  ./ms stats                                 all-time totals
  ./ms pause | ./ms resume                   toggle pause on a running transcode (SIGUSR1)
  ./ms build                                 go build -o mediashrink .

Options (plex/fs commands):
  --size N   minimum file size in GB (defaults: movies 8, tv 1, fs 20)
  --dry      --dry-run: list candidates, transcode nothing
  --yes      skip the "proceed?" prompt (unattended)
  --qp N     HEVC quality, default 24 (lower = better quality, bigger files)
  --jobs N   parallel encodes, default 1

Env: PLEX_URL (default https://plex:32400)

During a run: Ctrl+C once = finish current file then stop; twice = abort the
current encode. Pause between files with ./ms pause (again to resume).
EOF
}

# parse flags into SIZE / DRY / YES / QP / JOBS. $1 = default size (may be "")
parse_opts() {
  local default_size="$1"; shift
  SIZE="$default_size"; DRY=0; YES=0; QP=""; JOBS=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --size) SIZE="${2:?--size needs a value}"; shift 2 ;;
      --dry|--dry-run) DRY=1; shift ;;
      --yes|-y) YES=1; shift ;;
      --qp) QP="${2:?--qp needs a value}"; shift 2 ;;
      --jobs) JOBS="${2:?--jobs needs a value}"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) die "unknown option: $1  (try ./ms with no args)" ;;
    esac
  done
}

# build ARGS for a Plex-library run from parsed flags. $1=library $2=min-size
plex_args() {
  ARGS=(--plex-url "$PLEX" --plex-insecure --plex-library "$1" --min-size "$2" --replace)
  if [ -n "$QP" ];   then ARGS+=(--qp "$QP"); fi
  if [ -n "$JOBS" ]; then ARGS+=(--jobs "$JOBS"); fi
  if [ "$DRY" = 1 ]; then ARGS+=(--dry-run); fi
  if [ "$YES" = 1 ]; then ARGS+=(--yes); fi
}

run_now() { echo "+ $BIN ${ARGS[*]}"; "$BIN" "${ARGS[@]}"; }
run_bin() { echo "+ $BIN ${ARGS[*]}"; exec "$BIN" "${ARGS[@]}"; }

cmd_file() {
  local path="${1:?usage: ./ms file <path-to-video> [--yes] [--dry]}"; shift
  [ -f "$path" ] || die "no such file: $path"
  local dry=0 yes=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --dry|--dry-run) dry=1; shift ;;
      --yes|-y) yes=1; shift ;;
      -h|--help) usage; exit 0 ;;
      *) die "unknown option: $1" ;;
    esac
  done
  ARGS=(--file "$path" --replace)
  if [ "$dry" = 1 ]; then ARGS+=(--dry-run); fi
  if [ "$yes" = 1 ]; then ARGS+=(--yes); fi
  run_bin
}

cmd_fs() {
  parse_opts 20 "$@"
  ARGS=(--dir /mnt/Media --min-size "$SIZE" --replace)
  if [ -n "$QP" ];   then ARGS+=(--qp "$QP"); fi
  if [ -n "$JOBS" ]; then ARGS+=(--jobs "$JOBS"); fi
  if [ "$DRY" = 1 ]; then ARGS+=(--dry-run); fi
  if [ "$YES" = 1 ]; then ARGS+=(--yes); fi
  run_bin
}

cmd_history() {
  local n="${1:-10}"
  local h="$HOME/.config/media-convert/history.json"
  [ -f "$h" ] || die "no history at $h"
  tail -n "$n" "$h" | jq -r '
    [(.timestamp[0:19] | gsub("T"; " ")),
     (.converted | tostring), (.failed | tostring),
     (((.total_saved // 0) / 1073741824 * 100 | round) / 100 | tostring) + " GB"]
    | @tsv' | awk -F'\t' 'BEGIN{printf "%-20s %10s %7s %12s\n","when","converted","failed","saved"}
      {printf "%-20s %10s %7s %12s\n",$1,$2,$3,$4}'
}

cmd_stats() {
  local h="$HOME/.config/media-convert/history.json"
  [ -f "$h" ] || die "no history at $h"
  jq -s -r '
    "runs:        \(length)
converted:   \(map(.converted // 0) | add)
failed:      \(map(.failed // 0) | add)
total saved: \((map(.total_saved // 0) | add) / 1073741824 * 10 | round / 10) GB"' "$h"
  printf 'last run:    %s\n' "$(tail -n 1 "$h" | jq -r '.timestamp[0:19] | gsub("T";" ")')"
}

cmd_signal() {
  local pids
  pids=$(pgrep -x mediashrink || true)
  [ -n "$pids" ] || die "no mediashrink process running"
  # shellcheck disable=SC2086
  kill -USR1 $pids
  echo "SIGUSR1 sent to PID(s) $pids — toggles pause between files"
}

cmd="${1:-}"
if [ $# -gt 0 ]; then shift; fi
case "$cmd" in
  movies) parse_opts 8 "$@";  plex_args "Movies"   "$SIZE"; run_bin ;;
  tv)     parse_opts 1 "$@";  plex_args "TV Shows" "$SIZE"; run_bin ;;
  all)
    parse_opts "" "$@"
    for pair in "Movies:8" "TV Shows:1"; do
      lib="${pair%:*}"; def="${pair##*:}"; sz="${SIZE:-$def}"
      ARGS=(--plex-url "$PLEX" --plex-insecure --plex-library "$lib" --min-size "$sz" --replace)
      if [ -n "$QP" ];   then ARGS+=(--qp "$QP"); fi
      if [ -n "$JOBS" ]; then ARGS+=(--jobs "$JOBS"); fi
      if [ "$DRY" = 1 ]; then ARGS+=(--dry-run); fi
      if [ "$YES" = 1 ]; then ARGS+=(--yes); fi
      echo "== $lib (min-size ${sz}GB) =="
      run_now
    done
    ;;
  file)    cmd_file "$@" ;;
  fs)      cmd_fs "$@" ;;
  history) cmd_history "$@" ;;
  stats)   cmd_stats ;;
  pause|resume) cmd_signal ;;
  build)   go build -o mediashrink . && echo "built ./mediashrink" ;;
  ""|-h|--help|help) usage ;;
  *) die "unknown command: $cmd  (try ./ms with no args)" ;;
esac
