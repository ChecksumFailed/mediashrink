package main

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

func FinalPath(src string, replace bool) string {
	dir := filepath.Dir(src)
	base := filepath.Base(src)
	ext := filepath.Ext(base)
	stem := base[:len(base)-len(ext)]
	if replace {
		return filepath.Join(dir, stem+".mkv")
	}
	return filepath.Join(dir, stem+".h265.mkv")
}

func TempPath(src, tempDir string) string {
	base := filepath.Base(src)
	ext := filepath.Ext(base)
	stem := base[:len(base)-len(ext)]
	dir := filepath.Dir(src)
	if tempDir != "" {
		dir = tempDir
		// Different source dirs can hold identical basenames; disambiguate
		// with a hash of the full source path so temp files never collide.
		h := fnv.New32a()
		h.Write([]byte(src))
		stem = fmt.Sprintf("%s.%08x", stem, h.Sum32())
	}
	return filepath.Join(dir, stem+".tmp.mkv")
}

type MediaProbe struct {
	VideoCodec string
	PixFmt     string
	FieldOrder string
	HasMovText bool
}

// abortGracePeriod stores (in nanoseconds) how long ffmpeg's process group gets
// to exit after SIGTERM on abort before it is SIGKILLed. Stored atomically so
// tests can shorten it without racing concurrent EncodeAndVerify calls.
var abortGracePeriod atomic.Int64

func init() {
	abortGracePeriod.Store(int64(5 * time.Second))
}

func getAbortGracePeriod() time.Duration {
	return time.Duration(abortGracePeriod.Load())
}

// parseProcStat extracts the process state byte and process group ID from Linux
// /proc/<pid>/stat contents, locating the last ')' so process names containing
// whitespace or parentheses do not shift field indices.
func parseProcStat(data []byte) (state byte, pgrp int, ok bool) {
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+1 >= len(s) {
		return 0, 0, false
	}
	fields := strings.Fields(s[idx+1:])
	if len(fields) < 3 || len(fields[0]) == 0 {
		return 0, 0, false
	}
	pg, err := strconv.Atoi(fields[2])
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], pg, true
}

// processGroupHasLiveMembers reports whether any live (non-zombie) process
// still belongs to process group pgid. Bare kill(-pgid, 0) returns nil when
// only un-reaped zombies remain in the group (e.g. under a non-reaping PID 1
// in containers/sandboxes), so when kill(-pgid, 0) succeeds we confirm at
// least one non-zombie member exists via /proc (Linux-only; an unreadable
// /proc is treated as "assume live" so we never miss a live process).
func processGroupHasLiveMembers(pgid int) bool {
	if err := syscall.Kill(-pgid, 0); err != nil {
		// ESRCH (group gone) or EPERM (pgid no longer ours): stop waiting/signaling.
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	readable := 0
	for _, e := range entries {
		name := e.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", name, "stat"))
		if err != nil {
			continue
		}
		state, pgrp, ok := parseProcStat(data)
		if !ok {
			continue
		}
		readable++
		if pgrp == pgid && state != 'Z' && state != 'X' {
			return true
		}
	}
	if readable == 0 {
		// /proc was listed but no stat entry was readable; assume the group is live.
		return true
	}
	return false
}

func ffprobeOutput(ctx context.Context, isolate bool, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ffprobe", args...)
	if isolate {
		// Own process group so a terminal SIGINT cannot kill the probe.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	return cmd.Output()
}

func probeMedia(ctx context.Context, path string) (MediaProbe, error) {
	out, err := ffprobeOutput(ctx, true,
		"-v", "error",
		"-show_entries", "stream=codec_type,codec_name,pix_fmt,field_order",
		"-of", "json",
		path,
	)
	if err != nil {
		return MediaProbe{}, err
	}
	return parseMediaProbe(out)
}

func parseMediaProbe(data []byte) (MediaProbe, error) {
	var parsed struct {
		Streams []struct {
			CodecType  string `json:"codec_type"`
			CodecName  string `json:"codec_name"`
			PixFmt     string `json:"pix_fmt"`
			FieldOrder string `json:"field_order"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return MediaProbe{}, err
	}
	var probe MediaProbe
	seenVideo := false
	for _, s := range parsed.Streams {
		switch s.CodecType {
		case "video":
			if !seenVideo {
				seenVideo = true
				probe.VideoCodec = s.CodecName
				probe.PixFmt = s.PixFmt
				probe.FieldOrder = s.FieldOrder
			}
		case "subtitle":
			sub := strings.ToLower(s.CodecName)
			if sub == "mov_text" || sub == "tx3g" {
				probe.HasMovText = true
			}
		}
	}
	return probe, nil
}

func is10Bit(pixFmt string) bool {
	p := strings.ToLower(pixFmt)
	for _, token := range []string{"p10", "010", "10le", "10be", "p12", "012", "12le", "12be", "gray10", "gray12", "y210", "y212"} {
		if strings.Contains(p, token) {
			return true
		}
	}
	return false
}

func isInterlaced(fieldOrder string) bool {
	switch strings.ToLower(strings.TrimSpace(fieldOrder)) {
	case "tt", "bb", "tb", "bt":
		return true
	}
	return false
}

// EncodeAndVerify runs ffmpeg and verifies the output, returning the temp file path.
// The caller is responsible for committing or cleaning up the temp file.
// Cancelling ctx aborts the encode: ffmpeg's process group receives SIGTERM,
// then SIGKILL after abortGracePeriod if it has not exited, and the partial
// temp file is removed. An abort during verification also discards the output.
func EncodeAndVerify(ctx context.Context, src string, enc EncoderConfig, qp int, tempDir string, srcCodec string, minSavingsPct float64) (tmpPath string, err error) {
	probe, probeErr := probeMedia(ctx, src)
	if probeErr != nil {
		return "", fmt.Errorf("probing source: %w", probeErr)
	}
	if probe.VideoCodec == "" {
		probe.VideoCodec = srcCodec
	}
	if enc.Type == "vaapi" && !vaapiHWDecodeSupported(probe.VideoCodec) {
		fmt.Printf("  [%s] no VAAPI hw decode — using libx265 software encode (~80 fps)\n", probe.VideoCodec)
	}
	tmp := TempPath(src, tempDir)
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()

	args := encoderArgs(enc, src, tmp, qp, probe)
	cmd := exec.Command("ffmpeg", args...)
	cmd.Stderr = os.Stderr
	// Own process group: terminal Ctrl+C sends SIGINT to the whole foreground
	// group, which would abort the in-flight encode. main handles the signal
	// and lets the current job finish. On abort (ctx cancelled) the whole
	// group is terminated instead: SIGTERM first, then SIGKILL of the group
	// after abortGracePeriod if it has not exited.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if startErr := cmd.Start(); startErr != nil {
		return "", fmt.Errorf("ffmpeg failed: %w", startErr)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		// Check if leader already finished to avoid signaling a potentially reused PGID.
		select {
		case <-waitCh:
			return "", fmt.Errorf("ffmpeg aborted: %w", ctx.Err())
		default:
		}

		pgid := cmd.Process.Pid
		// Note: A leader exiting concurrently with the first signal leaves a
		// microsecond-scale window where PID reuse would be required to misdirect.
		_ = syscall.Kill(-pgid, syscall.SIGTERM)

		// Wait until no live processes remain in the group or abortGracePeriod elapses.
		deadline := time.Now().Add(getAbortGracePeriod())
		groupGone := false
		for time.Now().Before(deadline) {
			if !processGroupHasLiveMembers(pgid) {
				groupGone = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		if !groupGone {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			killDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(killDeadline) {
				if !processGroupHasLiveMembers(pgid) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}

		<-waitCh
		return "", fmt.Errorf("ffmpeg aborted: %w", ctx.Err())
	}
	if waitErr != nil {
		return "", fmt.Errorf("ffmpeg failed: %w", waitErr)
	}

	if err = verifyOutput(ctx, src, tmp, minSavingsPct); err != nil {
		return "", fmt.Errorf("verification failed: %w", err)
	}
	// An abort that landed during verification must discard the temp file
	// rather than let the caller commit it.
	if ctx.Err() != nil {
		return "", fmt.Errorf("ffmpeg aborted: %w", ctx.Err())
	}

	return tmp, nil
}

// CommitTemp moves the verified temp file to its final destination and
// optionally removes the original. Returns bytes saved.
func CommitTemp(src, tmpPath string, replace bool) (savedBytes int64, err error) {
	srcSize, err := fileSize(src)
	if err != nil {
		os.Remove(tmpPath)
		return 0, err
	}

	final := FinalPath(src, replace)
	if err = moveFile(tmpPath, final); err != nil {
		os.Remove(tmpPath)
		return 0, fmt.Errorf("move failed: %w", err)
	}

	if replace && src != final {
		if err = os.Remove(src); err != nil {
			return 0, fmt.Errorf("removing original: %w", err)
		}
	}

	dstSize, _ := fileSize(final)
	return srcSize - dstSize, nil
}

func checkSizeSavings(srcSize, dstSize int64, minSavingsPct float64) error {
	if dstSize >= srcSize {
		return fmt.Errorf("output (%d bytes) is not smaller than source (%d bytes)", dstSize, srcSize)
	}
	if minSavingsPct > 0 && srcSize > 0 {
		savingsPct := (float64(srcSize-dstSize) / float64(srcSize)) * 100
		if savingsPct < minSavingsPct {
			return fmt.Errorf("size reduction %.1f%% is below --min-savings threshold %.1f%%", savingsPct, minSavingsPct)
		}
	}
	return nil
}

func verifyOutput(ctx context.Context, src, dst string, minSavingsPct float64) error {
	dstCodec, err := getVideoCodecIsolated(ctx, dst)
	if err != nil {
		return fmt.Errorf("could not probe output: %w", err)
	}
	if !isHEVC(dstCodec) {
		return fmt.Errorf("output codec is %q, expected hevc", dstCodec)
	}

	srcDur, err := getDuration(ctx, src)
	if err != nil {
		return fmt.Errorf("could not get source duration: %w", err)
	}
	dstDur, err := getDuration(ctx, dst)
	if err != nil {
		return fmt.Errorf("could not get output duration: %w", err)
	}
	if dstDur <= 0 {
		return fmt.Errorf("output has no readable duration")
	}

	if srcDur > 0 && math.Abs(dstDur-srcDur)/srcDur > 0.01 {
		return fmt.Errorf("duration mismatch: src=%.1fs dst=%.1fs", srcDur, dstDur)
	}

	srcSize, err := fileSize(src)
	if err != nil {
		return fmt.Errorf("could not stat source: %w", err)
	}
	dstSize, err := fileSize(dst)
	if err != nil {
		return fmt.Errorf("could not stat output: %w", err)
	}
	if err := checkSizeSavings(srcSize, dstSize, minSavingsPct); err != nil {
		return err
	}

	return nil
}

func getDuration(ctx context.Context, path string) (float64, error) {
	out, err := ffprobeOutput(ctx, true,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	)
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(out))
	if s == "" || s == "N/A" {
		return 0, nil
	}
	return strconv.ParseFloat(s, 64)
}

// vaapiHWDecodeSupported returns true for codecs the AMD VCN block can
// hardware-decode. Unsupported codecs fall back to software decode + libx265.
func vaapiHWDecodeSupported(codec string) bool {
	switch strings.ToLower(codec) {
	case "h264", "hevc", "vp9", "av1", "vp8":
		return true
	}
	return false
}

func encoderArgs(enc EncoderConfig, src, dst string, qp int, probe MediaProbe) []string {
	subCodec := "copy"
	if probe.HasMovText {
		// mov_text / tx3g from .mp4/.m4v cannot be stream-copied into Matroska (.mkv).
		subCodec = "srt"
	}
	tail := []string{"-c:a", "copy", "-c:s", subCodec, "-map", "0:V", "-map", "0:a?", "-map", "0:s?", "-map", "0:t?", "-y", dst}
	tenBit := is10Bit(probe.PixFmt)
	interlaced := isInterlaced(probe.FieldOrder)

	switch enc.Type {
	case "nvenc":
		args := []string{"-i", src}
		if interlaced {
			args = append(args, "-vf", "yadif")
		}
		args = append(args, "-c:v", "hevc_nvenc")
		if tenBit {
			args = append(args, "-profile:v", "main10")
		}
		args = append(args, "-rc", "constqp", "-qp", strconv.Itoa(qp))
		return append(args, tail...)
	case "software":
		args := []string{"-i", src}
		if interlaced {
			args = append(args, "-vf", "yadif")
		}
		args = append(args, "-c:v", "libx265", "-crf", strconv.Itoa(qp))
		return append(args, tail...)
	default: // vaapi
		if vaapiHWDecodeSupported(probe.VideoCodec) {
			// Zero-copy: GPU decode → GPU format conversion → GPU encode.
			// scale_vaapi handles both 8-bit and 10-bit HDR on the GPU.
			vf := "scale_vaapi=format=nv12"
			if tenBit {
				vf = "scale_vaapi=format=p010"
			}
			if interlaced {
				vf = "deinterlace_vaapi," + vf
			}
			args := []string{
				"-hwaccel", "vaapi",
				"-hwaccel_device", enc.Device,
				"-hwaccel_output_format", "vaapi",
				"-i", src,
				"-vf", vf,
				"-c:v", "hevc_vaapi",
			}
			if tenBit {
				args = append(args, "-profile:v", "main10")
			}
			args = append(args,
				"-rc_mode", "CQP",
				"-qp", strconv.Itoa(qp),
				// Mesa's hevc_vaapi re-embeds source A53 closed-caption SEI
				// messages by default, which on RDNA2 collapses encode speed
				// from ~400fps to ~0.7fps. CC tracks are already preserved as
				// real subtitle streams, so drop a53_cc but keep HDR SEI.
				"-sei", "hdr",
			)
			return append(args, tail...)
		}
		// Fallback: libx265 software encode. AMD Mesa's hwupload/VPP path for
		// software-decoded content is unusably slow (< 1 fps) on RDNA2; libx265
		// at preset=fast runs ~80–120 fps on the CPU, which is dramatically better.
		args := []string{"-i", src}
		if interlaced {
			args = append(args, "-vf", "yadif")
		}
		args = append(args,
			"-c:v", "libx265",
			"-preset", "fast",
			"-crf", strconv.Itoa(qp),
		)
		return append(args, tail...)
	}
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !isCrossDevice(err) {
		return err
	}
	// Cross-device: copy into a .part sidecar and rename it into place, so
	// dst — which is the original file when replacing in place — is never
	// truncated before the copy has fully landed.
	part := dst + ".part"
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(part)
		return err
	}
	if err = out.Sync(); err != nil {
		out.Close()
		os.Remove(part)
		return err
	}
	if err = out.Close(); err != nil {
		os.Remove(part)
		return err
	}
	if err = os.Rename(part, dst); err != nil {
		os.Remove(part)
		return err
	}
	if err = os.Remove(src); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not remove temp file %s after move: %v\n", src, err)
	}
	return nil
}

func isCrossDevice(err error) bool {
	if le, ok := err.(*os.LinkError); ok {
		if se, ok := le.Err.(syscall.Errno); ok {
			return se == syscall.EXDEV
		}
	}
	return false
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
