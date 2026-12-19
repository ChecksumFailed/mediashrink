package main

import (
	"os"
	"sync"
	"syscall"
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

func TestHandleStopSignals(t *testing.T) {
	sigCh := make(chan os.Signal, 2)
	var mu sync.Mutex
	var events []string
	record := func(name string) func() {
		return func() {
			mu.Lock()
			events = append(events, name)
			mu.Unlock()
		}
	}
	done := make(chan struct{})
	go func() {
		handleStopSignals(sigCh, record("graceful"), record("abort"))
		close(done)
	}()

	sigCh <- syscall.SIGINT

	// The first signal alone must only request the graceful stop.
	deadline := time.Now().Add(time.Second)
	for {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("graceful stop not triggered by the first signal")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("handleStopSignals returned after a single signal")
	case <-time.After(20 * time.Millisecond):
	}

	sigCh <- syscall.SIGTERM
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handleStopSignals did not finish after the second signal")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0] != "graceful" || events[1] != "abort" {
		t.Fatalf("events = %v, want [graceful abort]", events)
	}
}
