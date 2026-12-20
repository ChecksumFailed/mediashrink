package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".m4v": true,
	".mov": true, ".wmv": true, ".ts": true, ".m2ts": true,
}

type Candidate struct {
	Path  string
	Size  int64
	Codec string
}

func FindCandidates(root string, minBytes int64, skipHEVC, skipConverted bool) ([]Candidate, error) {
	var candidates []Candidate

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != root {
				fmt.Fprintf(os.Stderr, "warning: skipping %s: %v\n", path, err)
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !videoExts[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		// Orphaned temp files from an interrupted run are not candidates.
		if strings.HasSuffix(strings.ToLower(path), ".tmp.mkv") {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			if path != root {
				fmt.Fprintf(os.Stderr, "warning: skipping %s: %v\n", path, err)
				return nil
			}
			return err
		}
		if info.Size() < minBytes {
			return nil
		}
		if skipConverted && alreadyConverted(path) {
			return nil
		}

		codec, err := getVideoCodec(context.Background(), path)
		if err != nil {
			fmt.Printf("warning: could not probe %s: %v\n", path, err)
			return nil
		}
		if codec == "" {
			fmt.Printf("warning: no video stream found in %s\n", path)
			return nil
		}
		if skipHEVC && isModernCodec(codec) {
			return nil
		}

		candidates = append(candidates, Candidate{Path: path, Size: info.Size(), Codec: codec})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking %s: %w", root, err)
	}

	return candidates, nil
}

func getVideoCodec(ctx context.Context, path string) (string, error) {
	return getVideoCodecWithIsolation(ctx, path, false)
}

func getVideoCodecIsolated(ctx context.Context, path string) (string, error) {
	return getVideoCodecWithIsolation(ctx, path, true)
}

func getVideoCodecWithIsolation(ctx context.Context, path string, isolate bool) (string, error) {
	out, err := ffprobeOutput(ctx, isolate,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func isHEVC(codec string) bool {
	codec = strings.ToLower(codec)
	return codec == "hevc" || codec == "h265"
}

func isModernCodec(codec string) bool {
	codec = strings.ToLower(codec)
	return codec == "hevc" || codec == "h265" || codec == "av1"
}

// alreadyConverted reports whether a <stem>.h265.mkv sidecar from a previous
// no-replace run exists next to path, meaning the file was already transcoded.
func alreadyConverted(path string) bool {
	if strings.HasSuffix(strings.ToLower(path), ".h265.mkv") {
		return false // path is itself a converted output
	}
	_, err := os.Stat(FinalPath(path, false))
	return err == nil
}
