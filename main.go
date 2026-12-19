package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"
)

// pauseState allows workers to block between jobs until resumed.
type pauseState struct {
	mu     sync.Mutex
	paused bool
	ch     chan struct{} // closed when transitioning from paused → running
}

func newPauseState() *pauseState {
	return &pauseState{ch: make(chan struct{})}
}

func (p *pauseState) waitIfPaused(stopCh <-chan struct{}) bool {
	for {
		select {
		case <-stopCh:
			return false
		default:
		}
		p.mu.Lock()
		if !p.paused {
			p.mu.Unlock()
			return true
		}
		ch := p.ch
		p.mu.Unlock()
		select {
		case <-ch:
		case <-stopCh:
			return false
		}
	}
}

func (p *pauseState) toggle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused {
		p.paused = false
		old := p.ch
		p.ch = make(chan struct{})
		close(old)
		fmt.Println("\nResumed.")
	} else {
		p.paused = true
		fmt.Println("\nPausing after current job completes. Send SIGUSR1 again to resume.")
	}
}

// handleStopSignals gives the user a two-stage stop for SIGINT: the first
// Ctrl+C requests a graceful stop (no new jobs start, the current job
// finishes); a second signal aborts the in-flight encode. SIGTERM skips the
// graceful stage and aborts immediately.
func handleStopSignals(sigCh <-chan os.Signal, onGraceful, onAbort func()) {
	if <-sigCh == syscall.SIGTERM {
		onAbort()
		return
	}
	onGraceful()
	<-sigCh
	onAbort()
}

type jobResult struct {
	path         string
	outputPath   string
	originalSize int64
	codec        string
	saved        int64
	duration     time.Duration
	err          error
}

type moveJob struct {
	candidate Candidate
	tmpPath   string
	jobNum    int
	encodeDur time.Duration
}

func main() {
	dir := flag.String("dir", "/mnt/Media", "root media directory (used when --plex-url is not set)")
	plexURL := flag.String("plex-url", "", "Plex server URL (e.g. http://localhost:32400); skips filesystem scan")
	plexToken := flag.String("plex-token", "", "Plex API token (required with --plex-url)")
	plexInsecure := flag.Bool("plex-insecure", false, "skip TLS certificate verification for Plex server")
	plexLibrary := flag.String("plex-library", "", "only scan this Plex library section (by title); default is all movie/show libraries")
	plexPathMap := flag.String("plex-path-map", "", "map Plex path prefix to local path prefix in plexPrefix=localPrefix format (e.g. /data=/mnt/Media)")
	minSizeGB := flag.Float64("min-size", 20, "minimum file size in GB to target")
	minSavings := flag.Float64("min-savings", 5, "minimum percentage size reduction required to keep transcoded output (0 to allow any smaller output)")
	report := flag.Bool("report", false, "print a table of all large files (including H.265) and exit")
	reportCSV := flag.String("report-csv", "", "write report to a CSV file instead of (or in addition to) stdout")
	replace := flag.Bool("replace", false, "delete original after successful transcode (default: keep original alongside .h265.mkv output)")
	skipConverted := flag.Bool("skip-converted", true, "skip files already converted (existing <stem>.h265.mkv sidecar, or an HEVC version in Plex); set =false to allow re-converting")
	dryRun := flag.Bool("dry-run", false, "list candidates without transcoding")
	yes := flag.Bool("yes", false, "skip confirmation prompt and proceed with transcoding")
	jobs := flag.Int("jobs", 1, "number of parallel transcode jobs")
	vaapiDevice := flag.String("vaapi-device", "", "force VAAPI encoder with this device path (overrides saved config)")
	detectGPU := flag.Bool("detect-gpu", false, "scan for GPU encoders, save result, and exit")
	qp := flag.Int("qp", 24, "H.265 quantization parameter (lower = better quality, larger files)")
	fileFlag := flag.String("file", "", "transcode a single file instead of scanning")
	tempDir := flag.String("temp-dir", "", "write temp files here during transcoding, then move to destination (useful when output is on a NAS)")
	history := flag.Bool("history", false, "print transcoding history and exit")
	flag.Parse()

	if *history {
		if err := PrintHistory(); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if *detectGPU {
		enc, notes := DetectEncoder()
		for _, n := range notes {
			fmt.Println(" ", n)
		}
		fmt.Printf("Selected: %s\n", enc.Description())
		if err := SaveEncoderConfig(enc); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not save encoder config: %v\n", err)
		} else {
			fmt.Println("Saved to ~/.config/media-convert/encoder.json")
		}
		return
	}

	// Resolve encoder: explicit flag > saved config > auto-detect on first run.
	var enc EncoderConfig
	if *vaapiDevice != "" {
		enc = EncoderConfig{Type: "vaapi", Device: *vaapiDevice}
	} else {
		enc = LoadEncoderConfig()
		if enc.Type == "" {
			var notes []string
			enc, notes = DetectEncoder()
			fmt.Println("No encoder configured — detecting GPU:")
			for _, n := range notes {
				fmt.Println(" ", n)
			}
			fmt.Printf("Selected: %s\n", enc.Description())
			if err := SaveEncoderConfig(enc); err != nil {
				fmt.Fprintf(os.Stderr, "warning: could not save encoder config: %v\n", err)
			}
		}
	}

	var flagErrs []string
	if *jobs < 1 {
		flagErrs = append(flagErrs, "--jobs must be at least 1")
	}
	if *qp < 0 || *qp > 51 {
		flagErrs = append(flagErrs, "--qp must be between 0 and 51")
	}
	if *minSizeGB <= 0 {
		flagErrs = append(flagErrs, "--min-size must be greater than 0")
	}
	if *minSavings < 0 || *minSavings >= 100 {
		flagErrs = append(flagErrs, "--min-savings must be >= 0 and < 100")
	}
	if *fileFlag == "" && *plexURL == "" {
		if _, err := os.Stat(*dir); err != nil {
			flagErrs = append(flagErrs, fmt.Sprintf("--dir %q: %v", *dir, err))
		}
	}
	if *tempDir != "" {
		if info, err := os.Stat(*tempDir); err != nil {
			flagErrs = append(flagErrs, fmt.Sprintf("--temp-dir %q: %v", *tempDir, err))
		} else if !info.IsDir() {
			flagErrs = append(flagErrs, fmt.Sprintf("--temp-dir %q: not a directory", *tempDir))
		}
	}
	if *plexURL != "" {
		if _, err := url.ParseRequestURI(*plexURL); err != nil {
			flagErrs = append(flagErrs, fmt.Sprintf("--plex-url %q is not a valid URL", *plexURL))
		}
	}
	if *plexLibrary != "" && *plexURL == "" {
		flagErrs = append(flagErrs, "--plex-library requires --plex-url")
	}
	if *plexPathMap != "" {
		if *plexURL == "" {
			flagErrs = append(flagErrs, "--plex-path-map requires --plex-url")
		}
		if _, _, err := parsePathMap(*plexPathMap); err != nil {
			flagErrs = append(flagErrs, err.Error())
		}
	}
	if enc.Type == "vaapi" {
		if _, err := os.Stat(enc.Device); err != nil {
			flagErrs = append(flagErrs, fmt.Sprintf("VAAPI device %q: %v", enc.Device, err))
		}
	}
	if len(flagErrs) > 0 {
		for _, e := range flagErrs {
			fmt.Fprintf(os.Stderr, "error: %s\n", e)
		}
		os.Exit(1)
	}

	if *plexURL != "" {
		if *plexToken != "" {
			// Explicit token provided — save it for future runs.
			if LoadToken() != *plexToken {
				if err := SaveToken(*plexToken); err != nil {
					fmt.Fprintf(os.Stderr, "warning: could not save token: %v\n", err)
				}
			}
		} else if saved := LoadToken(); saved != "" {
			*plexToken = saved
		} else {
			fmt.Println("No --plex-token provided; signing in to plex.tv to obtain one.")
			tok, err := PlexLogin()
			if err != nil {
				fmt.Fprintf(os.Stderr, "plex login failed: %v\n", err)
				os.Exit(1)
			}
			*plexToken = tok
			if err := SaveToken(tok); err != nil {
				fmt.Fprintf(os.Stderr, "warning: could not save token: %v\n", err)
			} else {
				fmt.Println("Token saved to ~/.config/media-convert/token")
			}
		}
	}

	var candidates []Candidate

	if *fileFlag != "" {
		info, err := os.Stat(*fileFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		codec, err := getVideoCodec(context.Background(), *fileFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "could not probe file: %v\n", err)
			os.Exit(1)
		}
		if isModernCodec(codec) {
			fmt.Printf("File is already %s — nothing to do.\n", strings.ToUpper(codec))
			return
		}
		if *skipConverted && alreadyConverted(*fileFlag) {
			fmt.Printf("Already converted — %s exists. Delete it or pass --skip-converted=false to re-convert.\n", FinalPath(*fileFlag, false))
			return
		}
		candidates = []Candidate{{Path: *fileFlag, Size: info.Size(), Codec: codec}}
	} else {
		minBytes := int64(*minSizeGB * 1024 * 1024 * 1024)
		skipHEVC := !(*report || *reportCSV != "")
		// The already-converted check only applies in transcode mode; reports
		// always list everything.
		skipConv := skipHEVC && *skipConverted
		var err error
		if *plexURL != "" {
			if *plexLibrary != "" {
				fmt.Printf("Querying Plex at %s for video files >= %g GB in library %q...\n", *plexURL, *minSizeGB, *plexLibrary)
			} else {
				fmt.Printf("Querying Plex at %s for video files >= %g GB...\n", *plexURL, *minSizeGB)
			}
			candidates, err = FindCandidatesFromPlex(*plexURL, *plexToken, minBytes, *plexInsecure, skipHEVC, skipConv, *plexLibrary, *plexPathMap)
		} else {
			fmt.Printf("Scanning %s for video files >= %g GB...\n", *dir, *minSizeGB)
			candidates, err = FindCandidates(*dir, minBytes, skipHEVC, skipConv)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "scan error: %v\n", err)
			os.Exit(1)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Size != candidates[j].Size {
			return candidates[i].Size > candidates[j].Size
		}
		return candidates[i].Path < candidates[j].Path
	})

	if *report || *reportCSV != "" {
		if err := writeReport(candidates, *report, *reportCSV); err != nil {
			fmt.Fprintf(os.Stderr, "report error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if len(candidates) == 0 {
		fmt.Println("No candidates found.")
		return
	}

	// Split into GPU (VAAPI hw-decode) and CPU (software-encode) tracks.
	// For non-VAAPI encoders everything goes through a single GPU queue.
	var gpuCandidates, cpuCandidates []Candidate
	if enc.Type == "vaapi" {
		for _, c := range candidates {
			if vaapiHWDecodeSupported(c.Codec) {
				gpuCandidates = append(gpuCandidates, c)
			} else {
				cpuCandidates = append(cpuCandidates, c)
			}
		}
	} else {
		gpuCandidates = candidates
	}

	total := len(candidates)
	showTrack := len(gpuCandidates) > 0 && len(cpuCandidates) > 0
	if showTrack {
		fmt.Printf("\nFound %d candidate(s) — %d GPU (VAAPI), %d CPU (software):\n", total, len(gpuCandidates), len(cpuCandidates))
	} else {
		fmt.Printf("\nFound %d candidate(s):\n", total)
	}
	var totalBytes int64
	for i, c := range candidates {
		if showTrack {
			track := "GPU"
			if !vaapiHWDecodeSupported(c.Codec) {
				track = "SW "
			}
			fmt.Printf("  %d. [%s][%s] %s  %s\n", i+1, track, formatSize(c.Size), c.Codec, c.Path)
		} else {
			fmt.Printf("  %d. [%s] %s\n", i+1, formatSize(c.Size), c.Path)
		}
		totalBytes += c.Size
	}
	if total > 1 {
		fmt.Printf("\nTotal size: %s\n", formatSize(totalBytes))
	}

	if *dryRun {
		return
	}

	if !*yes {
		fmt.Print("\nProceed with transcoding? [y/N] ")
		sc := bufio.NewScanner(os.Stdin)
		sc.Scan()
		if strings.ToLower(strings.TrimSpace(sc.Text())) != "y" {
			fmt.Println("Aborted.")
			return
		}
	}

	pause := newPauseState()

	// Ctrl+C (SIGINT): the first signal finishes current job(s) then exits;
	// a second signal aborts the in-flight encode. SIGTERM aborts immediately.
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stopQueue := func() {
		stopOnce.Do(func() {
			close(stopCh)
		})
	}
	encodeCtx, cancelEncode := context.WithCancel(context.Background())
	defer cancelEncode()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		handleStopSignals(sigCh,
			func() {
				fmt.Println("\nStopping after current job(s) finish — signal again to abort immediately.")
				stopQueue()
			},
			func() {
				fmt.Println("\nAborting in-flight job(s)...")
				stopQueue()
				cancelEncode()
			},
		)
		// Restore the default disposition so a subsequent SIGINT/SIGTERM after
		// abort kills mediashrink instead of landing in an unread channel.
		signal.Stop(sigCh)
	}()

	// SIGUSR1: toggle pause between jobs.
	sigUsrCh := make(chan os.Signal, 1)
	signal.Notify(sigUsrCh, syscall.SIGUSR1)
	go func() {
		for range sigUsrCh {
			pause.toggle()
		}
	}()

	fmt.Printf("PID %d — send SIGUSR1 to pause/resume, Ctrl+C to stop after current job (again to abort).\n\n", os.Getpid())

	runID := time.Now().Format(time.RFC3339)

	// Single queue: GPU and CPU jobs run sequentially to avoid hammering the CPU
	// while VAAPI is also active.
	allCh := make(chan Candidate, total)
	for _, c := range gpuCandidates {
		allCh <- c
	}
	for _, c := range cpuCandidates {
		allCh <- c
	}
	close(allCh)

	moveCh := make(chan moveJob, 1)
	resultCh := make(chan jobResult, total)
	var counter atomic.Int32
	var encodeWg sync.WaitGroup

	runWorker := func(ch <-chan Candidate) {
		defer encodeWg.Done()
		for c := range ch {
			select {
			case <-stopCh:
				return
			default:
			}

			if !pause.waitIfPaused(stopCh) {
				return
			}

			select {
			case <-stopCh:
				return
			default:
			}

			n := int(counter.Add(1))
			fmt.Printf("[%d/%d] Encoding: %s\n", n, total, c.Path)
			start := time.Now()
			tmpPath, err := EncodeAndVerify(encodeCtx, c.Path, enc, *qp, *tempDir, c.Codec, *minSavings)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[%d/%d] FAILED: %s: %v\n", n, total, c.Path, err)
				resultCh <- jobResult{path: c.Path, originalSize: c.Size, codec: c.Codec, err: err}
				continue
			}
			moveCh <- moveJob{candidate: c, tmpPath: tmpPath, jobNum: n, encodeDur: time.Since(start)}
		}
	}

	for j := 0; j < *jobs; j++ {
		encodeWg.Add(1)
		go runWorker(allCh)
	}

	// Close moveCh once all encode workers are done.
	go func() {
		encodeWg.Wait()
		close(moveCh)
	}()

	// Single move goroutine: copy temp → final destination while next encode runs.
	go func() {
		for job := range moveCh {
			c := job.candidate
			n := job.jobNum
			moveStart := time.Now()
			if *tempDir != "" {
				fmt.Printf("[%d/%d] Moving to destination: %s\n", n, total, c.Path)
			}
			saved, err := CommitTemp(c.Path, job.tmpPath, *replace)
			result := jobResult{path: c.Path, originalSize: c.Size, codec: c.Codec, saved: saved, duration: job.encodeDur + time.Since(moveStart), err: err}
			if err != nil {
				fmt.Fprintf(os.Stderr, "[%d/%d] FAILED (move): %s: %v\n", n, total, c.Path, err)
			} else {
				result.outputPath = FinalPath(c.Path, *replace)
				fmt.Printf("[%d/%d] Done: %s (saved %s)\n", n, total, c.Path, formatSize(saved))
			}
			resultCh <- result
		}
		close(resultCh)
	}()

	var totalSaved int64
	var errCount, doneCount int
	var outputPaths []string
	for r := range resultCh {
		doneCount++
		fr := FileRecord{Path: r.path, OutputPath: r.outputPath, OriginalSize: r.originalSize, Codec: r.codec}
		converted, failed := 1, 0
		if r.err != nil {
			errCount++
			fr.Error = r.err.Error()
			converted, failed = 0, 1
		} else {
			fr.SavedBytes = r.saved
			fr.DurationSeconds = r.duration.Seconds()
			if r.saved > 0 {
				totalSaved += r.saved
			}
			if r.outputPath != "" {
				outputPaths = append(outputPaths, r.outputPath)
			}
		}
		rec := RunRecord{
			RunID:      runID,
			Timestamp:  time.Now(),
			Files:      []FileRecord{fr},
			Converted:  converted,
			Failed:     failed,
			TotalSaved: fr.SavedBytes,
		}
		if err := AppendRun(rec); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not save history: %v\n", err)
		}
	}

	skipped := total - doneCount
	converted := doneCount - errCount
	fmt.Printf("\n=== Summary ===\n")
	fmt.Printf("Converted: %d  Failed: %d  Skipped: %d\n", converted, errCount, skipped)
	fmt.Printf("Space reclaimed: %s\n", formatSize(totalSaved))

	if *plexURL != "" && len(outputPaths) > 0 {
		fmt.Println("\nRefreshing Plex library...")
		if err := RefreshPlexDirs(*plexURL, *plexToken, *plexInsecure, outputPaths, *plexPathMap); err != nil {
			fmt.Fprintf(os.Stderr, "warning: plex refresh failed: %v\n", err)
		}
	}
}

func writeReport(candidates []Candidate, table bool, csvPath string) error {
	if table {
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "SIZE\tCODEC\tPATH")
		fmt.Fprintln(w, "----\t-----\t----")
		var total int64
		for _, c := range candidates {
			fmt.Fprintf(w, "%s\t%s\t%s\n", formatSize(c.Size), c.Codec, c.Path)
			total += c.Size
		}
		fmt.Fprintf(w, "\nTotal: %s\t%d file(s)\t\n", formatSize(total), len(candidates))
		if err := w.Flush(); err != nil {
			return err
		}
	}

	if csvPath != "" {
		f, err := os.Create(csvPath)
		if err != nil {
			return err
		}
		defer f.Close()
		w := csv.NewWriter(f)
		w.Write([]string{"Path", "Size", "Size (bytes)", "Codec"})
		for _, c := range candidates {
			w.Write([]string{c.Path, formatSize(c.Size), fmt.Sprintf("%d", c.Size), c.Codec})
		}
		w.Flush()
		if err := w.Error(); err != nil {
			return err
		}
		fmt.Printf("Report written to %s (%d file(s))\n", csvPath, len(candidates))
	}

	return nil
}

func formatSize(bytes int64) string {
	const (
		GB = 1024 * 1024 * 1024
		MB = 1024 * 1024
	)
	sign := ""
	abs := float64(bytes)
	if bytes < 0 {
		sign = "-"
		abs = -abs
	}
	if abs >= GB {
		return fmt.Sprintf("%s%.2f GB", sign, abs/float64(GB))
	}
	return fmt.Sprintf("%s%.0f MB", sign, abs/float64(MB))
}
