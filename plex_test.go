package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMapPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		from string
		to   string
		want string
	}{
		{"exact match", "/data", "/data", "/mnt/Media", "/mnt/Media"},
		{"nested path", "/data/Movies/Inception.mkv", "/data", "/mnt/Media", "/mnt/Media/Movies/Inception.mkv"},
		{"sibling non-match", "/data2/Movies/Inception.mkv", "/data", "/mnt/Media", "/data2/Movies/Inception.mkv"},
		{"trailing slashes", "/data/Movies/Inception.mkv", "/data/", "/mnt/Media/", "/mnt/Media/Movies/Inception.mkv"},
		{"trailing slashes exact", "/data", "/data/", "/mnt/Media/", "/mnt/Media"},
		{"empty from prefix", "/data/Movies/Inception.mkv", "", "/mnt/Media", "/data/Movies/Inception.mkv"},
		{"empty to prefix", "/data/Movies/Inception.mkv", "/data", "", "/data/Movies/Inception.mkv"},
		{"root from prefix", "/Movies/Inception.mkv", "/", "/mnt/Media", "/mnt/Media/Movies/Inception.mkv"},
		{"root to prefix", "/mnt/Media/Movies/Inception.mkv", "/mnt/Media", "/", "/Movies/Inception.mkv"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mapPath(tc.path, tc.from, tc.to); got != tc.want {
				t.Errorf("mapPath(%q, %q, %q) = %q, want %q", tc.path, tc.from, tc.to, got, tc.want)
			}
		})
	}
}

func TestParsePathMap(t *testing.T) {
	if from, to, err := parsePathMap(""); err != nil || from != "" || to != "" {
		t.Errorf("parsePathMap(\"\") = (%q, %q, %v)", from, to, err)
	}
	if from, to, err := parsePathMap("/data=/mnt/Media"); err != nil || from != "/data" || to != "/mnt/Media" {
		t.Errorf("parsePathMap valid = (%q, %q, %v)", from, to, err)
	}
	for _, bad := range []string{"/data", "=/mnt/Media", "/data=", "="} {
		if _, _, err := parsePathMap(bad); err == nil {
			t.Errorf("parsePathMap(%q) expected error, got nil", bad)
		}
	}
}

func TestVideoHasHEVCForMedia(t *testing.T) {
	v := plexVideo{
		Media: []plexMedia{
			{VideoCodec: "hevc", VideoResolution: "4k"},
			{VideoCodec: "h264", VideoResolution: "1080"},
			{VideoCodec: "h264", VideoResolution: "4k"},
		},
	}

	if videoHasHEVCForMedia(v, plexMedia{VideoCodec: "h264", VideoResolution: "1080"}) {
		t.Errorf("4K HEVC should not cause 1080p H.264 to be skipped")
	}
	if !videoHasHEVCForMedia(v, plexMedia{VideoCodec: "h264", VideoResolution: "4k"}) {
		t.Errorf("4K HEVC should cover 4K H.264")
	}
	if !videoHasHEVCForMedia(v, plexMedia{VideoCodec: "h264", VideoResolution: ""}) {
		t.Errorf("empty target resolution should fall back to true")
	}

	vNoRes := plexVideo{
		Media: []plexMedia{
			{VideoCodec: "hevc", VideoResolution: ""},
			{VideoCodec: "h264", VideoResolution: "1080"},
		},
	}
	if !videoHasHEVCForMedia(vNoRes, plexMedia{VideoCodec: "h264", VideoResolution: "1080"}) {
		t.Errorf("empty HEVC resolution should fall back to true")
	}
}

func TestFindCandidatesFromPlex(t *testing.T) {
	localRoot := t.TempDir()
	// Create a .h265.mkv sidecar for AlreadyConverted.mkv to verify path mapping
	// happens before alreadyConverted checks.
	moviesDir := filepath.Join(localRoot, "Movies")
	if err := os.MkdirAll(moviesDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moviesDir, "AlreadyConverted.h265.mkv"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		switch r.URL.Path {
		case "/library/sections":
			_, _ = w.Write([]byte(`<MediaContainer>
				<Directory key="1" type="movie" title="Movies"><Location path="/data/Movies" /></Directory>
				<Directory key="2" type="show" title="TV Shows"><Location path="/data/TV" /></Directory>
			</MediaContainer>`))
		case "/library/sections/1/all":
			_, _ = w.Write([]byte(`<MediaContainer>
				<Video>
					<Media videoCodec="hevc" videoResolution="4k"><Part file="/data/Movies/Dune.4k.mkv" size="30000000000" /></Media>
					<Media videoCodec="h264" videoResolution="1080"><Part file="/data/Movies/Dune.1080p.mkv" size="25000000000" /></Media>
				</Video>
				<Video>
					<Media videoCodec="av1" videoResolution="1080"><Part file="/data/Movies/Modern.av1.mkv" size="25000000000" /></Media>
				</Video>
				<Video>
					<Media videoCodec="h264" videoResolution="1080"><Part file="/data/Movies/AlreadyConverted.mkv" size="25000000000" /></Media>
				</Video>
			</MediaContainer>`))
		case "/library/sections/2/allLeaves":
			_, _ = w.Write([]byte(`<MediaContainer>
				<Video>
					<Media videoCodec="vc1" videoResolution="1080"><Part file="/data/TV/Show/S01E01.mkv" size="22000000000" /></Media>
				</Video>
			</MediaContainer>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	pathMap := "/data=" + localRoot
	candidates, err := FindCandidatesFromPlex(srv.URL, "secret", 20*1000*1000*1000, false, true, true, "", pathMap)
	if err != nil {
		t.Fatalf("FindCandidatesFromPlex failed: %v", err)
	}

	gotPaths := make([]string, len(candidates))
	for i, c := range candidates {
		gotPaths[i] = c.Path
	}
	wantPaths := []string{
		filepath.Join(localRoot, "Movies/Dune.1080p.mkv"),
		filepath.Join(localRoot, "TV/Show/S01E01.mkv"),
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("candidates = %v, want %v", gotPaths, wantPaths)
	}
}

func TestRefreshPlexDirsLongestPrefixAndResilience(t *testing.T) {
	var refreshed []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch r.URL.Path {
		case "/library/sections":
			// Section 1 has /data and /data/Movie (sibling prefix trap);
			// Section 2 has /data/Movies (longer matching prefix).
			_, _ = w.Write([]byte(`<MediaContainer>
				<Directory key="1" type="movie" title="Root"><Location path="/data" /><Location path="/data/Movie" /></Directory>
				<Directory key="2" type="movie" title="Movies"><Location path="/data/Movies" /></Directory>
			</MediaContainer>`))
		case "/library/sections/2/refresh":
			p := r.URL.Query().Get("path")
			refreshed = append(refreshed, "2:"+p)
			if strings.Contains(p, "FailDir") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/library/sections/1/refresh":
			p := r.URL.Query().Get("path")
			refreshed = append(refreshed, "1:"+p)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	paths := []string{
		"/mnt/Media/Movies/FailDir/a.h265.mkv",
		"/mnt/Media/Movies/GoodDir/b.h265.mkv",
		"/mnt/Media/MoviesExtra/c.h265.mkv", // should match /data (key 1), NOT /data/Movies or /data/Movie
	}

	err := RefreshPlexDirs(srv.URL, "tok", false, paths, "/data=/mnt/Media")
	if err == nil {
		t.Fatalf("expected error from FailDir refresh, got nil")
	}

	wantRefreshed := []string{
		"2:/data/Movies/FailDir",
		"2:/data/Movies/GoodDir",
		"1:/data/MoviesExtra",
	}
	if !slices.Equal(refreshed, wantRefreshed) {
		t.Fatalf("refreshed = %v, want %v", refreshed, wantRefreshed)
	}
}
