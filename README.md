# mediashrink

Scans a media library for large video files and transcodes them to H.265 using hardware acceleration (AMD/Intel VAAPI, NVIDIA NVENC, or software fallback). By default the original is kept alongside the new `.h265.mkv` output; pass `--replace` to delete it after a verified transcode. Supports Plex as an alternative to filesystem scanning for faster candidate discovery.

## Requirements

- Go 1.21+
- `ffmpeg` and `ffprobe` built with the relevant encoder support:
  - AMD/Intel GPU → VAAPI (`hevc_vaapi`)
  - NVIDIA GPU → NVENC (`hevc_nvenc`)
  - No GPU → software (`libx265`, slow)

On first run the encoder is detected automatically and saved to `~/.config/media-convert/encoder.json`.

## Build

```bash
go build -o mediashrink .
```

## Usage

```bash
# See what would be converted — no changes made
./mediashrink --dry-run

# Run for real (prompts for confirmation before starting)
./mediashrink

# Replace originals after verified transcode
./mediashrink --replace

# Target a single file
./mediashrink --file /mnt/Media/Movies/BigMovie.mkv

# Lower the size threshold to 10 GB
./mediashrink --min-size 10

# Scan a specific directory
./mediashrink --dir /mnt/OtherMedia

# Use Plex instead of walking the filesystem (much faster for large libraries)
./mediashrink --plex-url http://localhost:32400 --dry-run
# First run prompts for plex.tv credentials and saves the token automatically.
# Subsequent runs load the token from ~/.config/media-convert/token.

# Report all large files with codec info — no transcoding
./mediashrink --report --min-size 10
./mediashrink --report-csv report.csv

# Write temp files to local NVMe while output goes to a NAS share
./mediashrink --temp-dir /mnt/nvme/tmp --replace

# View transcoding history (shows per-file results and any errors)
./mediashrink --history
```

## Flags

| Flag | Default | Description |
|---|---|---|
| `--dir` | `/mnt/Media` | Root media directory to scan |
| `--file` | — | Transcode a single file instead of scanning |
| `--min-size` | `20` | Size threshold in GB |
| `--replace` | off | Delete original after successful transcode |
| `--skip-converted` | on | Skip files already converted (existing `.h265.mkv` sidecar, or an HEVC version in Plex); `--skip-converted=false` to re-convert |
| `--dry-run` | off | List candidates without transcoding |
| `--report` | off | Print a table of all large files (including H.265) and exit |
| `--report-csv` | — | Write report to a CSV file |
| `--history` | off | Print transcoding history and exit |
| `--qp` | `24` | H.265 quality (18 = excellent, 24 = good, 28 = smaller files) |
| `--jobs` | `1` | Parallel transcode jobs (hardware encoders rarely benefit from >1) |
| `--vaapi-device` | — | Force VAAPI encoder with a specific device path |
| `--detect-gpu` | off | Scan for GPU encoders, save result, and exit |
| `--temp-dir` | — | Write temp files here during encoding, then move to destination (useful when output is on a NAS) |
| `--plex-url` | — | Plex server URL — uses Plex API instead of filesystem scan |
| `--plex-token` | — | Plex API token (prompted and saved automatically if omitted) |
| `--plex-insecure` | off | Skip TLS certificate verification for Plex server |

## Pause / Stop

The PID is printed when transcoding begins:

```
PID 12345 — send SIGUSR1 to pause/resume, Ctrl+C to stop after current job.
```

| Action | Effect |
|---|---|
| `kill -USR1 <pid>` | Pause after current job finishes |
| `kill -USR1 <pid>` (again) | Resume |
| `Ctrl+C` | Finish current job(s), then exit |

## How it works

1. Discovers candidates via filesystem walk (`--dir`) or Plex API (`--plex-url`)
2. Filters to files at or above `--min-size` that are not already H.265
3. Prints the candidate list and total size, then asks for confirmation
4. Encodes each file to a temp `.tmp.mkv` (in `--temp-dir` if set, otherwise alongside the source)
5. Verifies the output codec and that the duration matches the source (within 1%)
6. Moves the verified temp file to its final destination (cross-device copy+delete if needed)
7. On success: writes `<stem>.h265.mkv` (or replaces original if `--replace`)
8. On failure: deletes the temp file, leaves the original untouched
9. Appends results to `~/.config/media-convert/history.json` for later review (including per-file errors)
10. If `--plex-url` is set, tells Plex to re-scan the affected directories so it picks up the new files automatically

## Known issues

- **VAAPI HEVC encode can be pathologically slow (<1 fps) on some AMD GPUs when the source has embedded closed captions** (common in US broadcast/streaming TV rips). Mesa's `hevc_vaapi` re-embeds ATSC A53 closed-caption SEI data by default, and on at least RDNA2 this collapses encode speed by ~300x. mediashrink passes `-sei hdr` to disable the CC re-embed (keeping HDR SEI) since CC tracks are already preserved as real subtitle streams.

## Persistent storage

All state is kept in `~/.config/media-convert/`:

| File | Contents |
|---|---|
| `token` | Saved Plex auth token (0600 permissions) |
| `encoder.json` | Detected GPU encoder config (type + device path) |
| `history.json` | Per-run transcoding records (JSON Lines) |
