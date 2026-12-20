package main

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// handleInternalUserPhotos is called by relay-admin (the /my/photos
// upload/manage page, real-browser file picker) and by Juxtaposition's
// own backend directly (the in-OLV picker on the new-post view, and the
// post-submit flow that copies a chosen photo into the post's own
// screenshot slot) - both reach account-proxy over the loopback internal
// listener, same trust model as every other /internal/* endpoint: the
// caller has already resolved pid itself and passes it explicitly.
//
//	GET  /internal/photos/?pid=N                    list (no image bytes)
//	POST /internal/photos/upload                     {pid, images:[base64,...]}
//	POST /internal/photos/{id}/delete                 {pid}
//	GET  /internal/photos/{id}/thumb?pid=N             raw thumb JPEG
//	GET  /internal/photos/{id}/full?pid=N              raw full JPEG
func handleInternalUserPhotos(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/internal/photos/")
	parts := strings.Split(strings.Trim(path, "/"), "/")

	switch {
	case path == "" && r.Method == http.MethodGet:
		handleUserPhotosList(w, r)
	case path == "upload" && r.Method == http.MethodPost:
		handleUserPhotosUpload(w, r)
	case len(parts) == 2 && parts[1] == "delete" && r.Method == http.MethodPost:
		handleUserPhotosDelete(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "thumb" && r.Method == http.MethodGet:
		handleUserPhotosServe(w, r, parts[0], false)
	case len(parts) == 2 && parts[1] == "full" && r.Method == http.MethodGet:
		handleUserPhotosServe(w, r, parts[0], true)
	default:
		http.NotFound(w, r)
	}
}

func parsePIDQuery(r *http.Request) (int64, bool) {
	s := r.URL.Query().Get("pid")
	if s == "" {
		return 0, false
	}
	pid, err := strconv.ParseInt(s, 10, 64)
	return pid, err == nil
}

func handleUserPhotosList(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePIDQuery(r)
	if !ok {
		http.Error(w, "missing pid", 400)
		return
	}
	photos, err := listUserPhotos(pid)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	out := make([]map[string]any, 0, len(photos))
	for _, p := range photos {
		out = append(out, map[string]any{
			"id":         p.ID,
			"created_at": p.CreatedAt,
		})
	}
	jsonOut(w, 200, map[string]any{"ok": true, "photos": out})
}

func handleUserPhotosUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PID    int64    `json:"pid"`
		Images []string `json:"images"`
	}
	if err := decodeBody(r, &req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	if req.PID == 0 {
		http.Error(w, "missing pid", 400)
		return
	}

	existing, err := countUserPhotos(req.PID)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	var created []map[string]any
	var skipped int
	for _, imgB64 := range req.Images {
		if existing+len(created) >= userPhotosMaxPerUser {
			skipped++
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(imgB64)
		if err != nil {
			continue
		}
		full, thumb, err := processUserPhoto(raw)
		if err != nil {
			continue
		}

		row, err := createUserPhoto(req.PID, "", "")
		if err != nil {
			continue
		}
		fullKey := userPhotoFullKey(req.PID, row.ID)
		thumbKey := userPhotoThumbKey(req.PID, row.ID)
		// Both PUTs go to the same S3 bucket over independent connections -
		// running them concurrently instead of one after another roughly
		// halves this step's contribution to total upload latency, which
		// matters on the 3DS's already-slow connection (see relay-admin's
		// user_photos_page.go for the rest of that fix).
		var fullErr, thumbErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			fullErr = putUserPhotoObject(fullKey, full)
		}()
		go func() {
			defer wg.Done()
			thumbErr = putUserPhotoObject(thumbKey, thumb)
		}()
		wg.Wait()
		if fullErr != nil {
			deleteUserPhotoRow(req.PID, row.ID)
			continue
		}
		if thumbErr != nil {
			deleteUserPhotoRow(req.PID, row.ID)
			deleteUserPhotoObject(fullKey)
			continue
		}
		db.Exec(`UPDATE user_photos SET key = $1, thumb_key = $2 WHERE id = $3`, fullKey, thumbKey, row.ID)

		created = append(created, map[string]any{"id": row.ID, "created_at": row.CreatedAt})
	}

	jsonOut(w, 200, map[string]any{"ok": true, "created": created, "skipped": skipped})
}

func handleUserPhotosDelete(w http.ResponseWriter, r *http.Request, idStr string) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid id", 400)
		return
	}
	var req struct {
		PID int64 `json:"pid"`
	}
	if err := decodeBody(r, &req); err != nil || req.PID == 0 {
		http.Error(w, "missing pid", 400)
		return
	}

	photo, err := getUserPhoto(req.PID, id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	deleted, err := deleteUserPhotoRow(req.PID, id)
	if err != nil || !deleted {
		http.Error(w, "not found", 404)
		return
	}
	deleteUserPhotoObject(photo.Key)
	deleteUserPhotoObject(photo.ThumbKey)
	jsonOut(w, 200, map[string]any{"ok": true})
}

func handleUserPhotosServe(w http.ResponseWriter, r *http.Request, idStr string, full bool) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid id", 400)
		return
	}
	pid, ok := parsePIDQuery(r)
	if !ok {
		http.Error(w, "missing pid", 400)
		return
	}
	photo, err := getUserPhoto(pid, id)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	key := photo.ThumbKey
	if full {
		key = photo.Key
	}
	data, err := getUserPhotoObject(key)
	if err != nil {
		http.Error(w, "not found", 404)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Write(data)
}
