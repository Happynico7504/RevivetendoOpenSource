package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7"
)

// handleInternalCommunityApps is called by relay-admin only, over the
// loopback internal listener (same trust model as handleInternalFriends
// etc: relay-admin has already authenticated the PNID session and passes
// its pid explicitly; staff-only sub-routes have no pid check because
// relay-admin itself gates who can reach them).
func handleInternalCommunityApps(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/internal/community-apps/")
	parts := strings.Split(strings.Trim(path, "/"), "/")

	switch {
	case path == "" && r.Method == http.MethodGet:
		handleCommunityAppsList(w, r)
	case path == "create" && r.Method == http.MethodPost:
		handleCommunityAppsCreate(w, r)
	case path == "pending" && r.Method == http.MethodGet:
		handleCommunityAppsPending(w, r)
	case path == "by-status" && r.Method == http.MethodGet:
		handleCommunityAppsByStatus(w, r)
	case path == "sdk/upload" && r.Method == http.MethodPost:
		handleCommunityAppsSDKUpload(w, r)
	case path == "sdk/download" && r.Method == http.MethodGet:
		handleCommunityAppsSDKDownload(w, r)
	case len(parts) == 2 && parts[0] == "builds" && r.Method == http.MethodGet:
		handleCommunityAppsBuildStatus(w, r, parts[1])
	case len(parts) == 2 && parts[1] == "config" && r.Method == http.MethodPost:
		handleCommunityAppsConfig(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "sync" && r.Method == http.MethodPost:
		handleCommunityAppsSync(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "build" && r.Method == http.MethodPost:
		handleCommunityAppsBuild(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "builds" && r.Method == http.MethodGet:
		handleCommunityAppsBuilds(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "approve" && r.Method == http.MethodPost:
		handleCommunityAppsReview(w, r, parts[0], "live")
	case len(parts) == 2 && parts[1] == "reject" && r.Method == http.MethodPost:
		handleCommunityAppsReview(w, r, parts[0], "rejected")
	case len(parts) == 2 && parts[1] == "disable" && r.Method == http.MethodPost:
		handleCommunityAppsReview(w, r, parts[0], "disabled")
	case len(parts) == 2 && parts[1] == "enable" && r.Method == http.MethodPost:
		handleCommunityAppsReview(w, r, parts[0], "live")
	case len(parts) == 2 && parts[1] == "download" && r.Method == http.MethodGet:
		handleCommunityAppsDownloadDev(w, r, parts[0])
	case len(parts) == 3 && parts[1] == "delete" && parts[2] == "request" && r.Method == http.MethodPost:
		handleCommunityAppsDeleteRequest(w, r, parts[0])
	case len(parts) == 3 && parts[1] == "delete" && parts[2] == "confirm" && r.Method == http.MethodPost:
		handleCommunityAppsDeleteConfirm(w, r, parts[0])
	case len(parts) == 3 && parts[1] == "snapshot" && r.Method == http.MethodGet:
		handleCommunityAppsSnapshot(w, r, parts[0], parts[2])
	default:
		http.NotFound(w, r)
	}
}

func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func decodeBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func appToJSON(a *communityApp) map[string]any {
	return map[string]any{
		"id": a.ID, "pid": a.PID, "name": a.Name, "description": a.Description,
		"price": a.Price, "git_url": a.GitURL, "unique_id": fmt.Sprintf("%06X", a.UniqueID),
		"title_id": a.TitleID, "status": a.Status, "review_note": a.ReviewNote,
		"verified": developerIsVerified(a.PID), "has_base": a.CIAKey != "",
		"has_update": a.UpdateCIAKey != "", "has_dev_build": a.DevBuildKey != "",
		"last_commit": a.LastCommit, "release_micro": a.ReleaseMicro,
		"created_at": a.CreatedAt, "updated_at": a.UpdatedAt,
	}
}

func buildToJSON(b *communityAppBuild) map[string]any {
	return map[string]any{
		"id": b.ID, "app_id": b.AppID, "kind": b.Kind, "status": b.Status,
		"log": b.Log, "git_commit": b.GitCommit, "created_at": b.CreatedAt,
		"has_snapshot": b.SourceSnapshotKey != "",
	}
}

func handleCommunityAppsList(w http.ResponseWriter, r *http.Request) {
	pid, err := strconv.ParseUint(r.URL.Query().Get("pid"), 10, 32)
	if err != nil {
		http.Error(w, "pid required", http.StatusBadRequest)
		return
	}
	apps, err := listCommunityAppsByPID(uint32(pid))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		out = append(out, appToJSON(a))
	}
	jsonOut(w, http.StatusOK, out)
}

func handleCommunityAppsCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PID         uint32 `json:"pid"`
		Name        string `json:"name"`
		Description string `json:"description"`
		GitURL      string `json:"git_url"`
		Price       int    `json:"price"`
	}
	if err := decodeBody(r, &req); err != nil || req.PID == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	if req.GitURL != "" {
		if err := validateGitURL(req.GitURL); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	app, err := createCommunityApp(req.PID, req.Name, req.Description, req.GitURL, req.Price)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOut(w, http.StatusOK, appToJSON(app))
}

func loadOwnedApp(w http.ResponseWriter, r *http.Request, idStr string, pid uint32) *communityApp {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return nil
	}
	app, err := getCommunityApp(id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil
	}
	if pid != 0 && app.PID != pid {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil
	}
	return app
}

func handleCommunityAppsConfig(w http.ResponseWriter, r *http.Request, idStr string) {
	var req struct {
		PID         uint32 `json:"pid"`
		Name        string `json:"name"`
		Description string `json:"description"`
		GitURL      string `json:"git_url"`
		Price       int    `json:"price"`
	}
	if err := decodeBody(r, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	app := loadOwnedApp(w, r, idStr, req.PID)
	if app == nil {
		return
	}
	if req.GitURL != "" {
		if err := validateGitURL(req.GitURL); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if err := updateCommunityAppConfig(app.ID, req.Name, req.Description, req.GitURL, req.Price); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	app, _ = getCommunityApp(app.ID)
	jsonOut(w, http.StatusOK, appToJSON(app))
}

func handleCommunityAppsSync(w http.ResponseWriter, r *http.Request, idStr string) {
	var req struct {
		PID uint32 `json:"pid"`
	}
	decodeBody(r, &req)
	app := loadOwnedApp(w, r, idStr, req.PID)
	if app == nil {
		return
	}
	if app.GitURL == "" {
		http.Error(w, "set a git URL first", http.StatusBadRequest)
		return
	}
	buildID, err := createCommunityAppBuild(app.ID, "sync")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	go func() {
		checkoutDir, commit, snapshotKey, err := syncCommunityAppSource(app, buildID)
		if err != nil {
			updateCommunityAppBuild(buildID, "failed", err.Error(), "", "", "")
			return
		}
		defer os.RemoveAll(checkoutDir)
		updateCommunityAppBuild(buildID, "success", "synced "+commit, commit, snapshotKey, "")
	}()
	jsonOut(w, http.StatusOK, map[string]any{"build_id": buildID})
}

func handleCommunityAppsBuild(w http.ResponseWriter, r *http.Request, idStr string) {
	var req struct {
		PID  uint32 `json:"pid"`
		Kind string `json:"kind"`
	}
	if err := decodeBody(r, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.Kind != "dev" && req.Kind != "release" {
		http.Error(w, "kind must be dev or release", http.StatusBadRequest)
		return
	}
	app := loadOwnedApp(w, r, idStr, req.PID)
	if app == nil {
		return
	}
	if app.GitURL == "" {
		http.Error(w, "set a git URL first", http.StatusBadRequest)
		return
	}
	buildID, err := createCommunityAppBuild(app.ID, req.Kind)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	go runCommunityAppBuild(app.ID, buildID, req.Kind)
	jsonOut(w, http.StatusOK, map[string]any{"build_id": buildID})
}

func handleCommunityAppsBuildStatus(w http.ResponseWriter, r *http.Request, idStr string) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	b, err := getCommunityAppBuild(id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	jsonOut(w, http.StatusOK, buildToJSON(b))
}

func handleCommunityAppsBuilds(w http.ResponseWriter, r *http.Request, idStr string) {
	pid, _ := strconv.ParseUint(r.URL.Query().Get("pid"), 10, 32)
	app := loadOwnedApp(w, r, idStr, uint32(pid))
	if app == nil {
		return
	}
	builds, err := listCommunityAppBuilds(app.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(builds))
	for _, b := range builds {
		out = append(out, buildToJSON(b))
	}
	jsonOut(w, http.StatusOK, out)
}

func handleCommunityAppsPending(w http.ResponseWriter, r *http.Request) {
	apps, err := listCommunityAppsByStatus("pending_review")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		out = append(out, appToJSON(a))
	}
	jsonOut(w, http.StatusOK, out)
}

// handleCommunityAppsByStatus: staff-only listing by an arbitrary status, for
// the review page's other tabs (live/rejected/disabled/draft).
func handleCommunityAppsByStatus(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	switch status {
	case "pending_review", "live", "rejected", "disabled", "draft":
	default:
		http.Error(w, "bad status", http.StatusBadRequest)
		return
	}
	apps, err := listCommunityAppsByStatus(status)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		out = append(out, appToJSON(a))
	}
	jsonOut(w, http.StatusOK, out)
}

// handleCommunityAppsReview: staff-only (relay-admin gates access; no pid
// check here, matching other staff-facing internal endpoints).
func handleCommunityAppsReview(w http.ResponseWriter, r *http.Request, idStr, status string) {
	var req struct {
		Note string `json:"note"`
	}
	decodeBody(r, &req)
	app := loadOwnedApp(w, r, idStr, 0)
	if app == nil {
		return
	}
	// Publish (or unpublish) before touching the DB status, so a failed
	// catalog write never leaves status=live/verified with nothing actually
	// listed - the opposite ordering was tried and caught doing exactly that
	// on an app with no release build yet.
	if status == "live" {
		if app.CIAKey == "" {
			http.Error(w, "this app has no release build yet - run a release build before approving", http.StatusBadRequest)
			return
		}
		if err := publishCommunityAppToCatalog(app); err != nil {
			http.Error(w, "publish failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
	} else if status == "disabled" || status == "rejected" {
		unpublishCommunityAppFromCatalog(app)
	}
	if err := setCommunityAppStatus(app.ID, status, req.Note); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	app, _ = getCommunityApp(app.ID)
	jsonOut(w, http.StatusOK, appToJSON(app))
}

func handleCommunityAppsDownloadDev(w http.ResponseWriter, r *http.Request, idStr string) {
	pid, _ := strconv.ParseUint(r.URL.Query().Get("pid"), 10, 32)
	app := loadOwnedApp(w, r, idStr, uint32(pid))
	if app == nil {
		return
	}
	if app.DevBuildKey == "" {
		http.Error(w, "no dev build yet", http.StatusNotFound)
		return
	}
	streamS3Object(w, communityAppsBucket, app.DevBuildKey, "application/octet-stream", app.Name+"-dev.cia")
}

// handleCommunityAppsDeleteRequest: dev-facing (pid-checked) or staff-facing
// (pid omitted, same "pid 0 skips the check" convention as review), matching
// how relay-admin's two pages call every other dev/staff pair of endpoints.
func handleCommunityAppsDeleteRequest(w http.ResponseWriter, r *http.Request, idStr string) {
	var req struct {
		PID uint32 `json:"pid"`
	}
	decodeBody(r, &req)
	app := loadOwnedApp(w, r, idStr, req.PID)
	if app == nil {
		return
	}
	jsonOut(w, http.StatusOK, map[string]any{"code": requestCommunityAppDelete(app.ID)})
}

func handleCommunityAppsDeleteConfirm(w http.ResponseWriter, r *http.Request, idStr string) {
	var req struct {
		PID  uint32 `json:"pid"`
		Code string `json:"code"`
	}
	if err := decodeBody(r, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	app := loadOwnedApp(w, r, idStr, req.PID)
	if app == nil {
		return
	}
	if err := confirmCommunityAppDelete(app, req.Code); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOut(w, http.StatusOK, map[string]bool{"ok": true})
}

func handleCommunityAppsSnapshot(w http.ResponseWriter, r *http.Request, idStr, buildIDStr string) {
	app := loadOwnedApp(w, r, idStr, 0) // staff-only
	if app == nil {
		return
	}
	buildID, err := strconv.ParseInt(buildIDStr, 10, 64)
	if err != nil {
		http.Error(w, "bad build id", http.StatusBadRequest)
		return
	}
	b, err := getCommunityAppBuild(buildID)
	if err != nil || b.AppID != app.ID || b.SourceSnapshotKey == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	streamS3Object(w, communityAppsBucket, b.SourceSnapshotKey, "application/zip", fmt.Sprintf("%s-%d.zip", app.Name, buildID))
}

func handleCommunityAppsSDKUpload(w http.ResponseWriter, r *http.Request) {
	if err := uploadFile("/nico-pretendo-bridge/revivetendo-sdk-dist/revivetendo-sdk.zip", "sdk/revivetendo-sdk.zip", "application/zip"); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOut(w, http.StatusOK, map[string]bool{"ok": true})
}

func handleCommunityAppsSDKDownload(w http.ResponseWriter, r *http.Request) {
	streamS3Object(w, communityAppsBucket, "sdk/revivetendo-sdk.zip", "application/zip", "revivetendo-sdk.zip")
}

func streamS3Object(w http.ResponseWriter, bucket, key, contentType, filename string) {
	c := communityAppsS3()
	if c == nil {
		http.Error(w, "S3 not configured", http.StatusServiceUnavailable)
		return
	}
	obj, err := c.GetObject(context.Background(), bucket, key, minio.GetObjectOptions{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer obj.Close()
	info, err := obj.Stat()
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.WriteHeader(http.StatusOK)
	io.Copy(w, obj)
}
