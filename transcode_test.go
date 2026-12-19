package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFinalPathAndTempPath(t *testing.T) {
	src := "/mnt/Media/Movies/Big.Movie.2020.mp4"
	if got := FinalPath(src, false); got != "/mnt/Media/Movies/Big.Movie.2020.h265.mkv" {
		t.Errorf("FinalPath(replace=false) = %q", got)
	}
	if got := FinalPath(src, true); got != "/mnt/Media/Movies/Big.Movie.2020.mkv" {
		t.Errorf("FinalPath(replace=true) = %q", got)
	}

	if got := TempPath(src, ""); got != "/mnt/Media/Movies/Big.Movie.2020.tmp.mkv" {
		t.Errorf("TempPath(empty tempDir) = %q", got)
	}

	tmpA := TempPath("/mnt/Media/MoviesA/Film.mkv", "/tmp/work")
	tmpB := TempPath("/mnt/Media/MoviesB/Film.mkv", "/tmp/work")
	if filepath.Dir(tmpA) != "/tmp/work" {
		t.Errorf("TempPath dir = %q, want /tmp/work", filepath.Dir(tmpA))
	}
	if !strings.HasSuffix(tmpA, ".tmp.mkv") || !strings.HasPrefix(filepath.Base(tmpA), "Film.") {
		t.Errorf("unexpected TempPath format: %q", tmpA)
	}
	if tmpA == tmpB {
		t.Errorf("TempPath collided for different source dirs: %q", tmpA)
	}
}

func TestIs10BitAndIsInterlaced(t *testing.T) {
	tenBitTests := []struct {
		pixFmt string
		want   bool
	}{
		{"yuv420p10le", true},
		{"yuv420p10be", true},
		{"p010le", true},
		{"YUV422P10LE", true},
		{"yuv444p10le", true},
		{"yuv420p12le", true},
		{"p010", true},
		{"yuv420p", false},
		{"yuv410p", false},
		{"nv12", false},
		{"", false},
	}
	for _, tc := range tenBitTests {
		if got := is10Bit(tc.pixFmt); got != tc.want {
			t.Errorf("is10Bit(%q) = %v, want %v", tc.pixFmt, got, tc.want)
		}
	}

	interlacedTests := []struct {
		fieldOrder string
		want       bool
	}{
		{"tt", true},
		{"bb", true},
		{"tb", true},
		{"bt", true},
		{"TT", true},
		{"Bt", true},
		{"progressive", false},
		{"unknown", false},
		{"", false},
	}
	for _, tc := range interlacedTests {
		if got := isInterlaced(tc.fieldOrder); got != tc.want {
			t.Errorf("isInterlaced(%q) = %v, want %v", tc.fieldOrder, got, tc.want)
		}
	}
}

func TestParseMediaProbe(t *testing.T) {
	raw := []byte(`{
		"streams": [
			{"codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p10le", "field_order": "tt"},
			{"codec_type": "video", "codec_name": "mjpeg", "pix_fmt": "yuvj420p", "field_order": "progressive"},
			{"codec_type": "audio", "codec_name": "aac"},
			{"codec_type": "subtitle", "codec_name": "subrip"},
			{"codec_type": "subtitle", "codec_name": "mov_text"}
		]
	}`)
	probe, err := parseMediaProbe(raw)
	if err != nil {
		t.Fatalf("parseMediaProbe failed: %v", err)
	}
	if probe.VideoCodec != "h264" || probe.PixFmt != "yuv420p10le" || probe.FieldOrder != "tt" || !probe.HasMovText {
		t.Fatalf("unexpected probe: %+v", probe)
	}

	rawTx3g := []byte(`{"streams": [{"codec_type": "video", "codec_name": "h264"}, {"codec_type": "subtitle", "codec_name": "TX3G"}]}`)
	probeTx3g, err := parseMediaProbe(rawTx3g)
	if err != nil {
		t.Fatalf("parseMediaProbe tx3g failed: %v", err)
	}
	if !probeTx3g.HasMovText {
		t.Fatalf("expected HasMovText=true for tx3g, got %+v", probeTx3g)
	}
}

func assertArgPair(t *testing.T, args []string, flag, val string) {
	t.Helper()
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == val {
			return
		}
	}
	t.Errorf("expected %s %s in args %v", flag, val, args)
}

func assertNoArg(t *testing.T, args []string, flag string) {
	t.Helper()
	if slices.Contains(args, flag) {
		t.Errorf("did not expect %s in args %v", flag, args)
	}
}

func TestEncoderArgs(t *testing.T) {
	vaapi := EncoderConfig{Type: "vaapi", Device: "/dev/dri/renderD128"}
	nvenc := EncoderConfig{Type: "nvenc"}
	sw := EncoderConfig{Type: "software"}

	t.Run("VAAPI 8-bit progressive", func(t *testing.T) {
		args := encoderArgs(vaapi, "in.mkv", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p", FieldOrder: "progressive",
		})
		assertArgPair(t, args, "-c:v", "hevc_vaapi")
		assertArgPair(t, args, "-vf", "scale_vaapi=format=nv12")
		assertArgPair(t, args, "-c:s", "copy")
		assertNoArg(t, args, "-profile:v")
	})

	t.Run("VAAPI 10-bit progressive", func(t *testing.T) {
		args := encoderArgs(vaapi, "in.mkv", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p10le", FieldOrder: "progressive",
		})
		assertArgPair(t, args, "-c:v", "hevc_vaapi")
		assertArgPair(t, args, "-vf", "scale_vaapi=format=p010")
		assertArgPair(t, args, "-profile:v", "main10")
	})

	t.Run("VAAPI 8-bit interlaced", func(t *testing.T) {
		args := encoderArgs(vaapi, "in.mkv", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p", FieldOrder: "tt",
		})
		assertArgPair(t, args, "-vf", "deinterlace_vaapi,scale_vaapi=format=nv12")
		assertNoArg(t, args, "-profile:v")
	})

	t.Run("VAAPI 10-bit interlaced", func(t *testing.T) {
		args := encoderArgs(vaapi, "in.mkv", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "h264", PixFmt: "p010le", FieldOrder: "bb",
		})
		assertArgPair(t, args, "-vf", "deinterlace_vaapi,scale_vaapi=format=p010")
		assertArgPair(t, args, "-profile:v", "main10")
	})

	t.Run("VAAPI software fallback", func(t *testing.T) {
		args := encoderArgs(vaapi, "in.mkv", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "mpeg2video", PixFmt: "yuv420p", FieldOrder: "tb",
		})
		assertArgPair(t, args, "-c:v", "libx265")
		assertArgPair(t, args, "-preset", "fast")
		assertArgPair(t, args, "-vf", "yadif")
		assertNoArg(t, args, "-hwaccel")
	})

	t.Run("NVENC 8-bit progressive", func(t *testing.T) {
		args := encoderArgs(nvenc, "in.mkv", "out.tmp.mkv", 22, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p", FieldOrder: "progressive",
		})
		assertArgPair(t, args, "-c:v", "hevc_nvenc")
		assertNoArg(t, args, "-profile:v")
		assertNoArg(t, args, "-vf")
	})

	t.Run("NVENC 10-bit interlaced", func(t *testing.T) {
		args := encoderArgs(nvenc, "in.mkv", "out.tmp.mkv", 22, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p10le", FieldOrder: "bt",
		})
		assertArgPair(t, args, "-c:v", "hevc_nvenc")
		assertArgPair(t, args, "-profile:v", "main10")
		assertArgPair(t, args, "-vf", "yadif")
	})

	t.Run("Software libx265 interlaced with mov_text", func(t *testing.T) {
		args := encoderArgs(sw, "in.mp4", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p", FieldOrder: "tt", HasMovText: true,
		})
		assertArgPair(t, args, "-c:v", "libx265")
		assertArgPair(t, args, "-vf", "yadif")
		assertArgPair(t, args, "-c:s", "srt")
	})

	t.Run("Software libx265 progressive normal subtitles", func(t *testing.T) {
		args := encoderArgs(sw, "in.mkv", "out.tmp.mkv", 24, MediaProbe{
			VideoCodec: "h264", PixFmt: "yuv420p", FieldOrder: "progressive", HasMovText: false,
		})
		assertArgPair(t, args, "-c:v", "libx265")
		assertArgPair(t, args, "-c:s", "copy")
		assertNoArg(t, args, "-vf")
	})
}

func TestCheckSizeSavings(t *testing.T) {
	tests := []struct {
		name      string
		srcSize   int64
		dstSize   int64
		minPct    float64
		wantError bool
	}{
		{"larger output rejected", 1000, 1200, 5, true},
		{"equal output rejected", 1000, 1000, 0, true},
		{"below threshold rejected", 1000, 960, 5, true},
		{"exact threshold accepted", 1000, 950, 5, false},
		{"above threshold accepted", 1000, 500, 5, false},
		{"zero threshold accepts any smaller", 1000, 999, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSizeSavings(tc.srcSize, tc.dstSize, tc.minPct)
			if (err != nil) != tc.wantError {
				t.Errorf("checkSizeSavings(%d, %d, %v) error = %v, wantError = %v",
					tc.srcSize, tc.dstSize, tc.minPct, err, tc.wantError)
			}
		})
	}
}

// stubTool writes an executable shell script to dir and returns its path.
func stubTool(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// stubFFprobe writes an ffprobe stub reporting an h264 source, an hevc output
// and matching 100s durations, so verification would pass if it were reached.
func stubFFprobe(t *testing.T, binDir string) {
	t.Helper()
	stubTool(t, binDir, "ffprobe", `#!/bin/sh
case "$*" in
  *stream=codec_type*) echo '{"streams":[{"codec_type":"video","codec_name":"h264","pix_fmt":"yuv420p","field_order":"progressive"}]}' ;;
  *stream=codec_name*) echo hevc ;;
  *format=duration*) echo 100.0 ;;
  *) echo h264 ;;
esac
`)
}

// waitFakeFFmpeg waits until the fake ffmpeg has written partial output to
// tmpPath and recorded both its own pid and its child's pid, returning both.
func waitFakeFFmpeg(t *testing.T, tmpPath, pidFile, childPidFile string) (leader, child int) {
	t.Helper()
	readPid := func(path string) int {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0
		}
		p, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || p <= 0 {
			return 0
		}
		return p
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		leader, child = readPid(pidFile), readPid(childPidFile)
		if leader > 0 && child > 0 {
			if _, err := os.Stat(tmpPath); err == nil {
				return leader, child
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("fake ffmpeg never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// assertProcessGone polls until kill(pid, 0) fails or state is zombie, allowing a moment for
// orphaned children to be reaped by init.
func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			fields := strings.Fields(string(data))
			if len(fields) >= 3 && fields[2] == "Z" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d still alive after abort", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEncodeAndVerifyAbortsOnContextCancel(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubFFprobe(t, binDir)
	pidFile := filepath.Join(dir, "ffmpeg.pid")
	childPidFile := filepath.Join(dir, "child.pid")
	// Write partial output (the last argument), spawn a child in the same
	// process group, and record both pids.
	stubTool(t, binDir, "ffmpeg", `#!/bin/sh
echo $$ > "$PIDFILE"
for out; do :; done
printf partial > "$out"
sleep 30 &
echo $! > "$CHILDPID"
wait
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PIDFILE", pidFile)
	t.Setenv("CHILDPID", childPidFile)

	src := filepath.Join(dir, "Movie.mkv")
	if err := os.WriteFile(src, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := EncodeAndVerify(ctx, src, EncoderConfig{Type: "software"}, 24, "", "h264", 0)
		done <- err
	}()

	// Wait for the fake ffmpeg to be running before cancelling.
	leader, child := waitFakeFFmpeg(t, TempPath(src, ""), pidFile, childPidFile)

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("EncodeAndVerify did not return after context cancel")
	}

	assertProcessGone(t, leader)
	assertProcessGone(t, child)
	if _, err := os.Stat(TempPath(src, "")); !os.IsNotExist(err) {
		t.Errorf("temp file %s was not cleaned up after abort", TempPath(src, ""))
	}
}

func TestEncodeAndVerifyEscalatesToSigkillForTermIgnoringFfmpeg(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubFFprobe(t, binDir)
	pidFile := filepath.Join(dir, "ffmpeg.pid")
	childPidFile := filepath.Join(dir, "child.pid")
	// Both the shell and its child ignore SIGTERM (ignored dispositions are
	// inherited across fork/exec), so only SIGKILL escalation can stop them.
	stubTool(t, binDir, "ffmpeg", `#!/bin/sh
trap '' TERM
echo $$ > "$PIDFILE"
for out; do :; done
printf partial > "$out"
sh -c 'trap "" TERM; sleep 30' &
echo $! > "$CHILDPID"
wait
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PIDFILE", pidFile)
	t.Setenv("CHILDPID", childPidFile)

	saved := abortGracePeriod
	abortGracePeriod = 300 * time.Millisecond
	defer func() { abortGracePeriod = saved }()

	src := filepath.Join(dir, "Movie.mkv")
	if err := os.WriteFile(src, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := EncodeAndVerify(ctx, src, EncoderConfig{Type: "software"}, 24, "", "h264", 0)
		done <- err
	}()

	leader, child := waitFakeFFmpeg(t, TempPath(src, ""), pidFile, childPidFile)

	cancel()
	start := time.Now()
	select {
	case err := <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("EncodeAndVerify took %v to abort, want < 2s", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EncodeAndVerify did not escalate to SIGKILL within 2s")
	}

	assertProcessGone(t, leader)
	assertProcessGone(t, child)
	if _, err := os.Stat(TempPath(src, "")); !os.IsNotExist(err) {
		t.Errorf("temp file %s was not cleaned up after abort", TempPath(src, ""))
	}
}

func TestEncodeAndVerifySigkillsChildWhenLeaderExitsOnSigterm(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubFFprobe(t, binDir)
	pidFile := filepath.Join(dir, "ffmpeg.pid")
	childPidFile := filepath.Join(dir, "child.pid")
	// The leader exits on SIGTERM, but spawns a child that ignores SIGTERM.
	// Escalation must still send SIGKILL to the process group after abortGracePeriod.
	stubTool(t, binDir, "ffmpeg", `#!/bin/sh
echo $$ > "$PIDFILE"
for out; do :; done
printf partial > "$out"
sh -c 'trap "" TERM; sleep 30' &
echo $! > "$CHILDPID"
wait
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PIDFILE", pidFile)
	t.Setenv("CHILDPID", childPidFile)

	saved := abortGracePeriod
	abortGracePeriod = 300 * time.Millisecond
	defer func() { abortGracePeriod = saved }()

	src := filepath.Join(dir, "Movie.mkv")
	if err := os.WriteFile(src, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := EncodeAndVerify(ctx, src, EncoderConfig{Type: "software"}, 24, "", "h264", 0)
		done <- err
	}()

	leader, child := waitFakeFFmpeg(t, TempPath(src, ""), pidFile, childPidFile)

	cancel()
	start := time.Now()
	select {
	case err := <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("EncodeAndVerify took %v to abort, want < 2s", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EncodeAndVerify did not escalate to SIGKILL within 2s")
	}

	assertProcessGone(t, leader)
	assertProcessGone(t, child)
	if _, err := os.Stat(TempPath(src, "")); !os.IsNotExist(err) {
		t.Errorf("temp file %s was not cleaned up after abort", TempPath(src, ""))
	}
}
