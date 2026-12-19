package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFormatDuration(t *testing.T) {
	tests := []struct {
		secs float64
		want string
	}{
		{0, "0m00s"},
		{65, "1m05s"},
		{3661, "1h01m01s"},
		{7200, "2h00m00s"},
	}
	for _, tc := range tests {
		if got := formatDuration(tc.secs); got != tc.want {
			t.Errorf("formatDuration(%v) = %q, want %q", tc.secs, got, tc.want)
		}
	}
}

func TestDetectEncoderFromVendorFiltering(t *testing.T) {
	sysDRM := t.TempDir()

	writeVendor := func(node, vendor string) {
		dir := filepath.Join(sysDRM, node, "device")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	writeVendor("renderD128", "0x10de") // NVIDIA
	writeVendor("renderD129", "0x1002") // AMD

	// NVIDIA-only node should fall through to nvidia-smi / NVENC.
	enc, _ := detectEncoderFrom([]string{"/dev/dri/renderD128"}, sysDRM, func() bool { return true })
	if enc.Type != "nvenc" {
		t.Errorf("NVIDIA-only render node gave %+v, want nvenc", enc)
	}

	// NVIDIA node followed by AMD node should skip NVIDIA and select AMD VAAPI.
	enc, _ = detectEncoderFrom([]string{"/dev/dri/renderD128", "/dev/dri/renderD129"}, sysDRM, func() bool { return true })
	if enc.Type != "vaapi" || enc.Device != "/dev/dri/renderD129" {
		t.Errorf("mixed NVIDIA+AMD gave %+v, want vaapi /dev/dri/renderD129", enc)
	}

	// Unreadable vendor file should still be accepted as VAAPI.
	enc, _ = detectEncoderFrom([]string{"/dev/dri/renderD130"}, sysDRM, func() bool { return false })
	if enc.Type != "vaapi" || enc.Device != "/dev/dri/renderD130" {
		t.Errorf("missing vendor file gave %+v, want vaapi /dev/dri/renderD130", enc)
	}

	// No VAAPI and no nvidia-smi falls back to software.
	enc, _ = detectEncoderFrom(nil, sysDRM, func() bool { return false })
	if enc.Type != "software" {
		t.Errorf("no GPU gave %+v, want software", enc)
	}
}
