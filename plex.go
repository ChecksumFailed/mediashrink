package main

import (
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

type plexSectionList struct {
	Sections []plexSection `xml:"Directory"`
}

type plexSection struct {
	Key       string          `xml:"key,attr"`
	Type      string          `xml:"type,attr"`
	Title     string          `xml:"title,attr"`
	Locations []plexLocation  `xml:"Location"`
}

type plexLocation struct {
	Path string `xml:"path,attr"`
}

type plexItemList struct {
	Videos []plexVideo `xml:"Video"`
}

type plexVideo struct {
	Media []plexMedia `xml:"Media"`
}

type plexMedia struct {
	VideoCodec      string     `xml:"videoCodec,attr"`
	VideoResolution string     `xml:"videoResolution,attr"`
	Parts           []plexPart `xml:"Part"`
}

type plexPart struct {
	File string `xml:"file,attr"`
	Size int64  `xml:"size,attr"`
}

type plexSignIn struct {
	Token string `xml:"authToken,attr"`
}

// PlexLogin prompts for Plex credentials and returns an auth token.
func PlexLogin() (string, error) {
	fmt.Print("Plex username/email: ")
	var username string
	fmt.Scanln(&username)

	fmt.Print("Plex password: ")
	pw, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("reading password: %w", err)
	}

	req, err := http.NewRequest("POST", "https://plex.tv/users/sign_in.xml", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(username, string(pw))
	req.Header.Set("X-Plex-Client-Identifier", "media-convert")
	req.Header.Set("X-Plex-Product", "media-convert")
	req.Header.Set("X-Plex-Version", "1.0")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("signing in to plex.tv: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return "", fmt.Errorf("invalid Plex credentials")
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("plex.tv returned HTTP %d", resp.StatusCode)
	}

	var result plexSignIn
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("parsing plex sign-in response: %w", err)
	}
	if result.Token == "" {
		return "", fmt.Errorf("no token in plex.tv response")
	}
	return result.Token, nil
}

func plexClient(insecure bool) *http.Client {
	c := &http.Client{Timeout: 30 * time.Second}
	if insecure {
		c.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}
	return c
}

func parsePathMap(spec string) (string, string, error) {
	if spec == "" {
		return "", "", nil
	}
	from, to, ok := strings.Cut(spec, "=")
	if !ok || from == "" || to == "" {
		return "", "", fmt.Errorf("--plex-path-map must be in plexPrefix=localPrefix format with non-empty prefixes")
	}
	return from, to, nil
}

func trimTrailingSlash(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" && strings.HasPrefix(p, "/") {
		return "/"
	}
	return trimmed
}

func mapPath(path, fromPrefix, toPrefix string) string {
	if fromPrefix == "" || toPrefix == "" {
		return path
	}
	from := trimTrailingSlash(fromPrefix)
	to := trimTrailingSlash(toPrefix)
	if from == "/" {
		if path == "/" {
			return to
		}
		if strings.HasPrefix(path, "/") {
			if to == "/" {
				return path
			}
			return to + path
		}
		return path
	}
	if path == from {
		return to
	}
	if strings.HasPrefix(path, from+"/") {
		rest := path[len(from):]
		if to == "/" {
			return rest
		}
		return to + rest
	}
	return path
}

func FindCandidatesFromPlex(baseURL, token string, minBytes int64, insecure, skipHEVC, skipConverted bool, library, pathMap string) ([]Candidate, error) {
	plexPrefix, localPrefix, err := parsePathMap(pathMap)
	if err != nil {
		return nil, err
	}

	client := plexClient(insecure)
	var sections plexSectionList
	if err := plexFetch(client, baseURL, token, "/library/sections", &sections); err != nil {
		return nil, fmt.Errorf("fetching plex sections: %w", err)
	}

	if library != "" {
		var matched []plexSection
		for _, section := range sections.Sections {
			if strings.EqualFold(section.Title, library) {
				matched = append(matched, section)
			}
		}
		if len(matched) == 0 {
			var titles []string
			for _, s := range sections.Sections {
				titles = append(titles, s.Title)
			}
			return nil, fmt.Errorf("no Plex library named %q found (available: %s)", library, strings.Join(titles, ", "))
		}
		sections.Sections = matched
	}

	var candidates []Candidate
	for _, section := range sections.Sections {
		var endpoint string
		switch section.Type {
		case "movie":
			endpoint = "/library/sections/" + section.Key + "/all"
		case "show":
			endpoint = "/library/sections/" + section.Key + "/allLeaves"
		default:
			continue
		}

		var items plexItemList
		if err := plexFetch(client, baseURL, token, endpoint, &items); err != nil {
			return nil, fmt.Errorf("fetching plex section %q: %w", section.Title, err)
		}

		for _, video := range items.Videos {
			for _, media := range video.Media {
				if skipHEVC && isModernCodec(media.VideoCodec) {
					continue
				}
				// If another version of this item at the same resolution is already HEVC,
				// a previous conversion (or existing H.265 copy) covers it.
				if skipConverted && videoHasHEVCForMedia(video, media) {
					continue
				}
				for _, part := range media.Parts {
					if part.Size < minBytes {
						continue
					}
					localPath := mapPath(part.File, plexPrefix, localPrefix)
					if skipConverted && alreadyConverted(localPath) {
						continue
					}
					candidates = append(candidates, Candidate{Path: localPath, Size: part.Size, Codec: media.VideoCodec})
				}
			}
		}
	}

	return candidates, nil
}

func videoHasHEVCForMedia(video plexVideo, target plexMedia) bool {
	for _, m := range video.Media {
		if !isHEVC(m.VideoCodec) {
			continue
		}
		if m.VideoResolution != "" && target.VideoResolution != "" {
			if strings.EqualFold(m.VideoResolution, target.VideoResolution) {
				return true
			}
			continue
		}
		return true
	}
	return false
}

// RefreshPlexDirs tells Plex to re-scan the directories containing the given
// file paths. Each dir is matched to its library section by longest location prefix.
func RefreshPlexDirs(baseURL, token string, insecure bool, filePaths []string, pathMap string) error {
	plexPrefix, localPrefix, err := parsePathMap(pathMap)
	if err != nil {
		return err
	}

	client := plexClient(insecure)

	var sections plexSectionList
	if err := plexFetch(client, baseURL, token, "/library/sections", &sections); err != nil {
		return fmt.Errorf("fetching sections: %w", err)
	}

	// Deduplicate directories (mapped back to Plex server paths if configured).
	seen := map[string]bool{}
	var dirs []string
	for _, p := range filePaths {
		d := mapPath(filepath.Dir(p), localPrefix, plexPrefix)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}

	var errs []error
	for _, dir := range dirs {
		key := ""
		bestLen := -1
		for _, s := range sections.Sections {
			for _, loc := range s.Locations {
				locPath := trimTrailingSlash(loc.Path)
				if locPath == "" {
					continue
				}
				matched := false
				if locPath == "/" {
					matched = strings.HasPrefix(dir, "/")
				} else {
					matched = dir == locPath || strings.HasPrefix(dir, locPath+"/")
				}
				if matched && len(locPath) > bestLen {
					bestLen = len(locPath)
					key = s.Key
				}
			}
		}
		if key == "" {
			fmt.Printf("  plex refresh: no section found for %s — skipping\n", dir)
			continue
		}

		endpoint := "/library/sections/" + key + "/refresh?path=" + url.QueryEscape(dir)
		req, err := http.NewRequest("GET", strings.TrimRight(baseURL, "/")+endpoint, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  plex refresh error for %s: %v\n", dir, err)
			errs = append(errs, err)
			continue
		}
		req.Header.Set("X-Plex-Token", token)
		resp, err := client.Do(req)
		if err != nil {
			refreshErr := fmt.Errorf("refreshing %s: %w", dir, err)
			fmt.Fprintf(os.Stderr, "  plex refresh error for %s: %v\n", dir, refreshErr)
			errs = append(errs, refreshErr)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			refreshErr := fmt.Errorf("plex refresh returned HTTP %d for %s", resp.StatusCode, dir)
			fmt.Fprintf(os.Stderr, "  plex refresh error for %s: %v\n", dir, refreshErr)
			errs = append(errs, refreshErr)
			continue
		}
		fmt.Printf("  plex: refreshed %s\n", dir)
	}
	return errors.Join(errs...)
}

func plexFetch(client *http.Client, baseURL, token, path string, out interface{}) error {
	url := strings.TrimRight(baseURL, "/") + path
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("Accept", "application/xml")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	return xml.NewDecoder(resp.Body).Decode(out)
}
