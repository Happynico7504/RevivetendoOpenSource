package main

// Shared helpers for the Community Apps pages: a player-facing "My Apps"
// (community_apps_page.go) and a staff review queue (community_apps_admin.go).
// All of the real state (DB, S3, sandboxed builds, catalog publish) lives in
// account-proxy; these pages are thin clients of its loopback-only
// /internal/community-apps/ API (same trust model as /internal/sync etc:
// account-proxy trusts relay-admin to have already checked the PNID session
// or the staff client cert).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const communityAppsAPIBase = "http://127.0.0.1:9191/internal/community-apps"

// communityAppsCall makes a JSON request to account-proxy's community-apps
// API and decodes the JSON response into out (if non-nil). On a non-2xx
// status it returns the response body as the error text.
func communityAppsCall(method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, communityAppsAPIBase+path, reader)
	if err != nil {
		return err
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := string(bytes.TrimSpace(raw))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("%s", msg)
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// communityAppsProxyDownload streams a binary download (dev .cia, source
// snapshot .zip, the SDK .zip) straight from account-proxy's internal API
// through to the browser, since only relay-admin's own pages are reachable
// from outside.
func communityAppsProxyDownload(w http.ResponseWriter, r *http.Request, path string) {
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(communityAppsAPIBase + path)
	if err != nil {
		http.Error(w, "backend unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		http.Error(w, string(raw), resp.StatusCode)
		return
	}
	for _, h := range []string{"Content-Type", "Content-Disposition", "Content-Length"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	io.Copy(w, resp.Body)
}

// communityApp mirrors account-proxy's appToJSON output.
type communityApp struct {
	ID           int64  `json:"id"`
	PID          uint32 `json:"pid"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Price        int    `json:"price"`
	GitURL       string `json:"git_url"`
	UniqueID     string `json:"unique_id"`
	TitleID      string `json:"title_id"`
	Status       string `json:"status"`
	ReviewNote   string `json:"review_note"`
	Verified     bool   `json:"verified"`
	HasBase      bool   `json:"has_base"`
	HasUpdate    bool   `json:"has_update"`
	HasDevBuild  bool   `json:"has_dev_build"`
	LastCommit   string `json:"last_commit"`
	ReleaseMicro int    `json:"release_micro"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// communityAppBuild mirrors account-proxy's buildToJSON output.
type communityAppBuild struct {
	ID          int64  `json:"id"`
	AppID       int64  `json:"app_id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Log         string `json:"log"`
	GitCommit   string `json:"git_commit"`
	CreatedAt   string `json:"created_at"`
	HasSnapshot bool   `json:"has_snapshot"`
}

func communityAppStatusLabel(status string) string {
	switch status {
	case "draft":
		return "Draft — not submitted yet"
	case "pending_review":
		return "Waiting for staff review"
	case "live":
		return "Live on the eShop"
	case "rejected":
		return "Rejected"
	case "disabled":
		return "Disabled by staff"
	default:
		return status
	}
}

func parsePID(r *http.Request) (int64, bool) {
	pid, ok := mySessionPID(r)
	return pid, ok
}

func formInt64(r *http.Request, name string) int64 {
	v, _ := strconv.ParseInt(r.FormValue(name), 10, 64)
	return v
}

// jsonOutRA/decodeBodyRA: this page's own small JSON helpers (distinct name
// from account-proxy's identical ones, which live in a separate binary).
func jsonOutRA(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func decodeBodyRA(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}
