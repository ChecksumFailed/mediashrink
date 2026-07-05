package main

import (
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

// EncodeAndVerify runs ffmpeg and verifies the output, returning the temp file path.
// The caller is responsible for committing or cleaning up the temp file.
func EncodeAndVerify(src string, enc EncoderConfig, qp int, tempDir string, srcCodec string) (tmpPath string, err error) {
	if enc.Type == "vaapi" && !vaapiHWDecodeSupported(srcCodec) {
		fmt.Printf("  [%s] no VAAPI hw decode — using libx265 software encode (~80 fps)\n", srcCodec)
	}
	tmp := TempPath(src, tempDir)
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()

	args := encoderArgs(enc, src, tmp, qp, srcCodec)
	cmd := exec.Command("ffmpeg", args...)
	cmd.Stderr = os.Stderr
	// Own process group: terminal Ctrl+C sends SIGINT to the whole foreground
	// group, which would abort the in-flight encode. main handles the signal
	// and lets the current job finish.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if runErr := cmd.Run(); runErr != nil {
		return "", fmt.Errorf("ffmpeg failed: %w", runErr)
	}

	if err = verifyOutput(src, tmp); err != nil {
		return "", fmt.Errorf("verification failed: %w", err)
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

func verifyOutput(src, dst string) error {
	dstCodec, err := getVideoCodec(dst)
	if err != nil {
		return fmt.Errorf("could not probe output: %w", err)
	}
	if !isHEVC(dstCodec) {
		return fmt.Errorf("output codec is %q, expected hevc", dstCodec)
	}

	srcDur, err := getDuration(src)
	if err != nil {
		return fmt.Errorf("could not get source duration: %w", err)
	}
	dstDur, err := getDuration(dst)
	if err != nil {
		return fmt.Errorf("could not get output duration: %w", err)
	}
	if dstDur <= 0 {
		return fmt.Errorf("output has no readable duration")
	}

	if srcDur > 0 && math.Abs(dstDur-srcDur)/srcDur > 0.01 {
		return fmt.Errorf("duration mismatch: src=%.1fs dst=%.1fs", srcDur, dstDur)
	}

	return nil
}

func getDuration(path string) (float64, error) {
	out, err := exec.Command("ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	).Output()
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
// hardware-decode. Unsupported codecs fall back to software decode + hwupload.
func vaapiHWDecodeSupported(codec string) bool {
	switch codec {
	case "h264", "hevc", "vp9", "av1", "vp8":
		return true
	}
	return false
}

func encoderArgs(enc EncoderConfig, src, dst string, qp int, srcCodec string) []string {
	tail := []string{"-c:a", "copy", "-c:s", "copy", "-map", "0:V", "-map", "0:a?", "-map", "0:s?", "-map", "0:t?", "-y", dst}
	switch enc.Type {
	case "nvenc":
		return append([]string{
			"-i", src,
			"-c:v", "hevc_nvenc",
			"-rc", "constqp",
			"-qp", strconv.Itoa(qp),
		}, tail...)
	case "software":
		return append([]string{
			"-i", src,
			"-c:v", "libx265",
			"-crf", strconv.Itoa(qp),
		}, tail...)
	default: // vaapi
		if vaapiHWDecodeSupported(srcCodec) {
			// Zero-copy: GPU decode → GPU format conversion → GPU encode.
			// scale_vaapi handles both 8-bit and 10-bit HDR on the GPU.
			return append([]string{
				"-hwaccel", "vaapi",
				"-hwaccel_device", enc.Device,
				"-hwaccel_output_format", "vaapi",
				"-i", src,
				"-vf", "scale_vaapi=format=nv12",
				"-c:v", "hevc_vaapi",
				"-rc_mode", "CQP",
				"-qp", strconv.Itoa(qp),
				// Mesa's hevc_vaapi re-embeds source A53 closed-caption SEI
				// messages by default, which on RDNA2 collapses encode speed
				// from ~400fps to ~0.7fps. CC tracks are already preserved as
				// real subtitle streams, so drop a53_cc but keep HDR SEI.
				"-sei", "hdr",
			}, tail...)
		}
		// Fallback: libx265 software encode. AMD Mesa's hwupload/VPP path for
		// software-decoded content is unusably slow (< 1 fps) on RDNA2; libx265
		// at preset=fast runs ~80–120 fps on the CPU, which is dramatically better.
		return append([]string{
			"-i", src,
			"-c:v", "libx265",
			"-preset", "fast",
			"-crf", strconv.Itoa(qp),
		}, tail...)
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
	return os.Remove(src)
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
