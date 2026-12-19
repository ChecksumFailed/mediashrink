package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsHEVCAndIsModernCodec(t *testing.T) {
	hevcTests := []struct {
		codec string
		want  bool
	}{
		{"hevc", true},
		{"HEVC", true},
		{"h265", true},
		{"H265", true},
		{"av1", false},
		{"h264", false},
		{"", false},
	}
	for _, tc := range hevcTests {
		if got := isHEVC(tc.codec); got != tc.want {
			t.Errorf("isHEVC(%q) = %v, want %v", tc.codec, got, tc.want)
		}
	}

	modernTests := []struct {
		codec string
		want  bool
	}{
		{"hevc", true},
		{"HEVC", true},
		{"h265", true},
		{"H265", true},
		{"av1", true},
		{"AV1", true},
		{"h264", false},
		{"mpeg2video", false},
		{"vc1", false},
		{"", false},
	}
	for _, tc := range modernTests {
		if got := isModernCodec(tc.codec); got != tc.want {
			t.Errorf("isModernCodec(%q) = %v, want %v", tc.codec, got, tc.want)
		}
	}
}

func TestAlreadyConverted(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "Movie.mkv")
	if err := os.WriteFile(orig, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}

	if alreadyConverted(orig) {
		t.Fatalf("alreadyConverted(%q) = true before sidecar exists", orig)
	}

	sidecar := filepath.Join(dir, "Movie.h265.mkv")
	if err := os.WriteFile(sidecar, []byte("hevc"), 0644); err != nil {
		t.Fatal(err)
	}

	if !alreadyConverted(orig) {
		t.Fatalf("alreadyConverted(%q) = false after sidecar created", orig)
	}
	if alreadyConverted(sidecar) {
		t.Fatalf("alreadyConverted(%q) = true for .h265.mkv output itself", sidecar)
	}

	mp4 := filepath.Join(dir, "Clip.mp4")
	if err := os.WriteFile(mp4, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	clipSidecar := filepath.Join(dir, "Clip.h265.mkv")
	if err := os.WriteFile(clipSidecar, []byte("hevc"), 0644); err != nil {
		t.Fatal(err)
	}
	if !alreadyConverted(mp4) {
		t.Fatalf("alreadyConverted(%q) = false when %q exists", mp4, clipSidecar)
	}
}

func TestFindCandidatesResilientToUnreadableChild(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory read permissions")
	}

	root := t.TempDir()
	blocked := filepath.Join(root, "unreadable")
	if err := os.Mkdir(blocked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(blocked, 0755)
	})

	candidates, err := FindCandidates(root, 1, true, true)
	if err != nil {
		t.Fatalf("FindCandidates returned error on unreadable child dir: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("expected 0 candidates, got %d", len(candidates))
	}

	// Non-existent root must still return an error.
	if _, err := FindCandidates(filepath.Join(root, "missing"), 1, true, true); err == nil {
		t.Fatalf("expected error for missing root directory, got nil")
	}
}
