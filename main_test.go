package main

import (
	"testing"
	"time"
)

func TestFormatSize(t *testing.T) {
	const (
		MB = 1024 * 1024
		GB = 1024 * MB
	)
	tests := []struct {
		bytes int64
		want  string
	}{
		{0, "0 MB"},
		{500 * MB, "500 MB"},
		{2 * GB, "2.00 GB"},
		{2560 * MB, "2.50 GB"},
		{-500 * MB, "-500 MB"},
		{-2 * GB, "-2.00 GB"},
		{-2560 * MB, "-2.50 GB"},
	}
	for _, tc := range tests {
		if got := formatSize(tc.bytes); got != tc.want {
			t.Errorf("formatSize(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
}

func TestPauseStateWaitIfPaused(t *testing.T) {
	t.Run("not paused returns true immediately", func(t *testing.T) {
		p := newPauseState()
		stopCh := make(chan struct{})
		if !p.waitIfPaused(stopCh) {
			t.Fatalf("expected waitIfPaused to return true when not paused")
		}
	})

	t.Run("normal resume", func(t *testing.T) {
		p := newPauseState()
		p.toggle() // pause
		stopCh := make(chan struct{})

		done := make(chan bool, 1)
		go func() {
			done <- p.waitIfPaused(stopCh)
		}()

		select {
		case res := <-done:
			t.Fatalf("waitIfPaused returned %v prematurely while paused", res)
		case <-time.After(20 * time.Millisecond):
		}

		p.toggle() // resume

		select {
		case res := <-done:
			if !res {
				t.Fatalf("expected true on resume, got false")
			}
		case <-time.After(time.Second):
			t.Fatalf("waitIfPaused deadlocked after resume")
		}
	})

	t.Run("Ctrl+C while paused unblocks without deadlock", func(t *testing.T) {
		p := newPauseState()
		p.toggle() // pause
		stopCh := make(chan struct{})

		done := make(chan bool, 1)
		go func() {
			done <- p.waitIfPaused(stopCh)
		}()

		time.Sleep(20 * time.Millisecond)
		close(stopCh)

		select {
		case res := <-done:
			if res {
				t.Fatalf("expected false when stopCh closed while paused, got true")
			}
		case <-time.After(time.Second):
			t.Fatalf("waitIfPaused deadlocked when stopCh closed while paused")
		}
	})
}
