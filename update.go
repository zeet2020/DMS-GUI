package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const releasesAPI = "https://api.github.com/repos/zeet2020/DMS-GUI/releases/latest"

// UpdateInfo tells the UI whether a newer release exists and where to get it.
type UpdateInfo struct {
	Available bool   `json:"available"`
	Latest    string `json:"latest"`
	URL       string `json:"url"`
}

// CheckUpdate asks GitHub for the latest release. Notify-only: the user
// downloads from the release page.
// ponytail: no self-install; Wails' pkg/updater can do download+swap if that's ever wanted.
func (a *App) CheckUpdate() (UpdateInfo, error) {
	client := http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest("GET", releasesAPI, nil)
	if err != nil {
		return UpdateInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return UpdateInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return UpdateInfo{}, fmt.Errorf("update check: %s", resp.Status)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return UpdateInfo{}, err
	}
	return UpdateInfo{
		Available: versionNewer(rel.TagName, appVersion),
		Latest:    strings.TrimPrefix(rel.TagName, "v"),
		URL:       rel.HTMLURL,
	}, nil
}

// versionNewer reports whether a > b for "v1.2.3"-style versions. Any
// pre-release/build suffix after '-' or '+' is ignored.
func versionNewer(a, b string) bool {
	pa, pb := versionParts(a), versionParts(b)
	for i := range 3 {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func versionParts(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, s := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(s)
	}
	return out
}
