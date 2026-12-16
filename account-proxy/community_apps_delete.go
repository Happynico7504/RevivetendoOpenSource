package main

// Deleting a community app is permanent (DB rows, every S3 object, and the
// eShop listing if it's live) so it needs a two-step confirmation: the
// caller first requests a short random code, then has to send that code
// back to actually delete. This catches a misclick on the delete button
// itself; it is not a defense against a hostile caller, since the loopback
// /internal/community-apps/ API already trusts relay-admin to be the only
// caller (same model as every other /internal/* endpoint).

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
)

const (
	communityAppDeleteCodeChars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no 0/O, 1/I - easy to type back
	communityAppDeleteCodeLen   = 6
	communityAppDeleteCodeTTL   = 5 * time.Minute
)

type communityAppDeleteCode struct {
	code    string
	expires time.Time
}

var (
	communityAppDeleteMu    sync.Mutex
	communityAppDeleteCodes = map[int64]communityAppDeleteCode{}
)

func generateCommunityAppDeleteCode() string {
	b := make([]byte, communityAppDeleteCodeLen)
	rand.Read(b)
	out := make([]byte, communityAppDeleteCodeLen)
	for i, v := range b {
		out[i] = communityAppDeleteCodeChars[int(v)%len(communityAppDeleteCodeChars)]
	}
	return string(out)
}

// requestCommunityAppDelete issues (or replaces) the one pending delete code
// for an app.
func requestCommunityAppDelete(appID int64) string {
	code := generateCommunityAppDeleteCode()
	communityAppDeleteMu.Lock()
	communityAppDeleteCodes[appID] = communityAppDeleteCode{code: code, expires: time.Now().Add(communityAppDeleteCodeTTL)}
	communityAppDeleteMu.Unlock()
	return code
}

// confirmCommunityAppDelete checks the typed-back code, then permanently
// removes the app: unpublishes it from the catalog if it's currently live,
// deletes every S3 object it owns (base/update/dev CIAs, every build's
// source snapshot and build output), and deletes its DB rows.
func confirmCommunityAppDelete(app *communityApp, typedCode string) error {
	communityAppDeleteMu.Lock()
	entry, ok := communityAppDeleteCodes[app.ID]
	communityAppDeleteMu.Unlock()
	if !ok || time.Now().After(entry.expires) {
		return fmt.Errorf("no pending delete confirmation for this app - request a new code first")
	}
	if !strings.EqualFold(strings.TrimSpace(typedCode), entry.code) {
		return fmt.Errorf("that code doesn't match - request a new one and type it exactly")
	}

	if app.Status == "live" {
		unpublishCommunityAppFromCatalog(app)
	}
	deleteCommunityAppS3Objects(app)
	if err := deleteCommunityAppRows(app.ID); err != nil {
		return err
	}

	communityAppDeleteMu.Lock()
	delete(communityAppDeleteCodes, app.ID)
	communityAppDeleteMu.Unlock()
	log.Printf("community apps: #%d (%q, pid %d) deleted", app.ID, app.Name, app.PID)
	return nil
}

func deleteCommunityAppS3Objects(app *communityApp) {
	c := communityAppsS3()
	if c == nil {
		return
	}
	keys := map[string]bool{}
	for _, k := range []string{app.CIAKey, app.UpdateCIAKey, app.DevBuildKey} {
		if k != "" {
			keys[k] = true
		}
	}
	if builds, err := listCommunityAppBuilds(app.ID); err == nil {
		for _, b := range builds {
			if b.SourceSnapshotKey != "" {
				keys[b.SourceSnapshotKey] = true
			}
			if b.OutputKey != "" {
				keys[b.OutputKey] = true
			}
		}
	}
	ctx := context.Background()
	for k := range keys {
		if err := c.RemoveObject(ctx, communityAppsBucket, k, minio.RemoveObjectOptions{}); err != nil {
			log.Printf("community apps: delete S3 object %s for app #%d: %v", k, app.ID, err)
		}
	}
}
