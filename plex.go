package main

import (
	"crypto/tls"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"syscall"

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
	VideoCodec string     `xml:"videoCodec,attr"`
	Parts      []plexPart `xml:"Part"`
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

	resp, err := http.DefaultClient.Do(req)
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
	if !insecure {
		return http.DefaultClient
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
}

func FindCandidatesFromPlex(baseURL, token string, minBytes int64, insecure, skipHEVC, skipConverted bool, library string) ([]Candidate, error) {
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
			// If any version of this item is already HEVC, a previous conversion
			// (or an existing H.265 copy) covers it — skip the whole item.
			if skipConverted && videoHasHEVC(video) {
				continue
			}
			for _, media := range video.Media {
				if skipHEVC && isHEVC(media.VideoCodec) {
					continue
				}
				for _, part := range media.Parts {
					if part.Size < minBytes {
						continue
					}
					if skipConverted && alreadyConverted(part.File) {
						continue
					}
					candidates = append(candidates, Candidate{Path: part.File, Size: part.Size, Codec: media.VideoCodec})
				}
			}
		}
	}

	return candidates, nil
}

func videoHasHEVC(video plexVideo) bool {
	for _, media := range video.Media {
		if isHEVC(media.VideoCodec) {
			return true
		}
	}
	return false
}

// RefreshPlexDirs tells Plex to re-scan the directories containing the given
// file paths. Each dir is matched to its library section by location prefix.
func RefreshPlexDirs(baseURL, token string, insecure bool, filePaths []string) error {
	client := plexClient(insecure)

	var sections plexSectionList
	if err := plexFetch(client, baseURL, token, "/library/sections", &sections); err != nil {
		return fmt.Errorf("fetching sections: %w", err)
	}

	// Deduplicate directories.
	seen := map[string]bool{}
	var dirs []string
	for _, p := range filePaths {
		d := filepath.Dir(p)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}

	for _, dir := range dirs {
		key := ""
		for _, s := range sections.Sections {
			for _, loc := range s.Locations {
				if strings.HasPrefix(dir, loc.Path) {
					key = s.Key
					break
				}
			}
			if key != "" {
				break
			}
		}
		if key == "" {
			fmt.Printf("  plex refresh: no section found for %s — skipping\n", dir)
			continue
		}

		endpoint := "/library/sections/" + key + "/refresh?path=" + url.QueryEscape(dir)
		req, err := http.NewRequest("GET", strings.TrimRight(baseURL, "/")+endpoint, nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Plex-Token", token)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("refreshing %s: %w", dir, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("plex refresh returned HTTP %d for %s", resp.StatusCode, dir)
		}
		fmt.Printf("  plex: refreshed %s\n", dir)
	}
	return nil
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
