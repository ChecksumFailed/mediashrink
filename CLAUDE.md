# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Purpose

CLI tool (`mediashrink`) that scans a media library at `/mnt/Media` (TV and Movies subdirs), finds video files above a configurable size threshold that are not already H.265/AV1, and transcodes them using hardware acceleration (AMD/Intel VAAPI, NVIDIA NVENC, or software `libx265` fallback). Originals are deleted only after the output is verified (`--replace`).

## Commands

```bash
# Build
go build -o mediashrink .

# Dry run — lists candidates without touching anything
./mediashrink --dry-run

# Transcode a single file (keeps original by default, add --replace to delete it)
./mediashrink --file /mnt/Media/Movies/BigMovie.mkv
./mediashrink --file /mnt/Media/Movies/BigMovie.mkv --replace

# Full run with non-default options
./mediashrink --dir /mnt/Media --min-size 10 --qp 26 --jobs 1 --replace

# Use Plex to get candidate list (faster — skips filesystem walk and ffprobe)
./mediashrink --plex-url http://localhost:32400 --plex-token YOUR_TOKEN --dry-run

# Limit Plex scan to one library section by title, and map container paths to local paths
./mediashrink --plex-url http://localhost:32400 --plex-token YOUR_TOKEN --plex-library "Movies" --plex-path-map /data=/mnt/Media --dry-run

# Non-interactive scheduled run with minimum 5% size savings check
./mediashrink --yes --min-savings 5 --replace

# Use Plex without a pre-existing token (prompts for plex.tv credentials, saves token)
./mediashrink --plex-url http://localhost:32400 --dry-run

# Report: table of all large files with codec info (no transcoding)
./mediashrink --report --min-size 10
./mediashrink --report-csv report.csv --min-size 10
./mediashrink --report --report-csv report.csv  # both at once

# View transcoding history
./mediashrink --history
```

## Architecture

Five source files, one external dependency (`golang.org/x/term`):

- **`scan.go`** — `FindCandidates(root, minBytes, skipHEVC, skipConverted)`: walks the given directory recursively (logging warnings and continuing on unreadable child paths), filters by file size and video extension, then runs `ffprobe` to get the codec. Skips HEVC/AV1 files (`isModernCodec`) when `skipHEVC=true` (transcode mode); includes them when `skipHEVC=false` (report mode). `skipConverted` skips files with an existing `.h265.mkv` sidecar (`alreadyConverted`).
- **`plex.go`** — `FindCandidatesFromPlex(baseURL, token, minBytes, insecure, skipHEVC, skipConverted, library, pathMap)`: queries the Plex API (with 30s HTTP timeouts) for movie and TV libraries, returns candidates using Plex's indexed codec/size/resolution data (no ffprobe needed). `library` (`--plex-library`) restricts the scan to one section by title (case-insensitive); `pathMap` (`--plex-path-map`, via `mapPath`) translates Plex container paths to local paths and back. `videoHasHEVCForMedia` checks per-resolution HEVC coverage so a 4K HEVC copy does not skip a 1080p H.264 file. `RefreshPlexDirs` matches directories to sections by longest path-boundary prefix and continues on partial failures. `PlexLogin()` prompts for plex.tv credentials and exchanges them for an auth token.
- **`transcode.go`** — `EncodeAndVerify(ctx, src, enc, qp, tempDir, srcCodec, minSavingsPct)` and `CommitTemp(src, tmpPath, replace)`: runs `probeMedia` (`ffprobe` JSON stream probe) before encoding to detect 10-bit pixel formats (`is10Bit` → `p010` / `-profile:v main10`), interlaced sources (`isInterlaced` → `deinterlace_vaapi` or `yadif`), and `.mp4`/`.m4v` `mov_text`/`tx3g` subtitles (transcoded to `srt` for `.mkv`). Runs `ffmpeg` (`hevc_vaapi`, `hevc_nvenc`, or `libx265`) in its own process group (`Setpgid`) into a `.tmp.mkv` sidecar, verifies codec, duration (within 1%), and size reduction (`checkSizeSavings` / `--min-savings`). Cancelling `ctx` aborts the encode: SIGTERM to ffmpeg's process group, SIGKILL of the group after `abortGracePeriod` (5s) if it has not exited, and the partial temp file is removed — an abort during verification also discards the output. Transcode and verification ffprobe calls (`probeMedia`, `getVideoCodec` with `isolate=true`, `getDuration`) take a `context.Context` and run with `Setpgid` so a terminal SIGINT cannot kill a probe mid-verification (scan-time `getVideoCodec` runs without `Setpgid` so interactive Ctrl+C interrupts scanning immediately). `CommitTemp` moves the verified temp file to `<stem>.h265.mkv` (or `<stem>.mkv` and removes original when `replace=true`). On any failure the temp file is cleaned up.
- **`main.go`** — parses and validates flags (`--min-savings`, `--plex-path-map`, `--yes`, etc.), sorts candidates largest-first, prints candidate list with sizes, prompts for confirmation (unless `--yes`), runs a worker pool (`--jobs`) with bounded move backpressure (`moveCh` capacity 1) and responsive pause/stop (`pauseState.waitIfPaused(stopCh)`). Prints per-file results, summary, and triggers `RefreshPlexDirs`. `writeReport` handles `--report` / `--report-csv` output.
- **`config.go`** — manages `~/.config/media-convert/`: `LoadToken`/`SaveToken` for the Plex auth token, `LoadEncoderConfig`/`SaveEncoderConfig`/`DetectEncoder` (filtering out NVIDIA `0x10de` DRM render nodes before VAAPI fallback to `nvidia-smi` / NVENC) for GPU encoder detection and persistence, `AppendRun`/`PrintHistory` for the JSON Lines history log.

## Signals

- **SIGUSR1** — toggles pause between jobs (current job finishes, next job waits). The PID is printed at startup. Resume with a second `kill -USR1 <pid>`.
- **Ctrl+C (SIGINT)** — two-stage stop (`handleStopSignals` in `main.go`): the first SIGINT is a graceful stop (current job(s) finish, no new jobs start, summary is printed); a second signal aborts the in-flight encode by cancelling the encode context. Abort sends SIGTERM to ffmpeg's process group, then SIGKILL of the group after `abortGracePeriod` (5s) if it has not exited; the partial `.tmp.mkv` is removed and the summary is printed. An abort landing during verification also discards the temp file.
- **SIGTERM** — aborts immediately (no graceful stage).
- A subsequent SIGINT/SIGTERM after the abort stage gets the default disposition (interactive Ctrl+C force-terminates mediashrink).
- ffmpeg and transcode/verification ffprobe calls run with `Setpgid` (own process group), so a terminal Ctrl+C never kills them directly (scan-time ffprobe stays in the foreground group so Ctrl+C interrupts scanning). Limitation: `kill -9` / OOM of mediashrink itself can still leave an in-flight ffmpeg running, because ffmpeg is in its own process group.

## Key Behaviours

- Files already encoded as `hevc`/`h265` or `av1` are skipped during scan (`isModernCodec`).
- Files with an existing `<stem>.h265.mkv` sidecar (from a previous no-`--replace` run) are skipped in transcode mode; in Plex mode, items that already have an HEVC version at the same resolution are skipped too. Report mode still lists them. Controlled by `--skip-converted` (default true); pass `--skip-converted=false` to re-convert.
- Output is always `.mkv` regardless of input container; `mov_text`/`tx3g` subtitles are converted to `srt`.
- 10-bit pixel formats are preserved via `p010` / `-profile:v main10`, and interlaced sources are deinterlaced (`deinterlace_vaapi` or `yadif`).
- `--min-savings` (default 5%) discards outputs that fail to shrink the file by at least the configured percentage.
- `--qp` (default 24) controls H.265 quality; lower = better quality + larger file.
- VAAPI device defaults to the first AMD/Intel node under `/dev/dri/renderD*` (skipping NVIDIA `0x10de` nodes); override with `--vaapi-device`.
- `--jobs` defaults to 1; VAAPI hardware rarely benefits from more than 1 parallel job.
