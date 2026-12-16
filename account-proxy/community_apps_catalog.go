package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/minio/minio-go/v7"
)

// communityAppsCatalogMu serializes catalog.json read-modify-write from this
// file (loadSamuraiCatalog/catalog.json itself has no other writer today;
// see samurai.go's comment that catalog.json is re-read fresh on every
// request, so writing it here takes effect immediately, no restart needed).
var communityAppsCatalogMu = make(chan struct{}, 1)

func withCatalogLock(fn func(cat *samuraiCatalog) error) error {
	communityAppsCatalogMu <- struct{}{}
	defer func() { <-communityAppsCatalogMu }()
	cat, err := loadSamuraiCatalog()
	if err != nil {
		return err
	}
	if err := fn(cat); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(samuraiDir, "catalog.json"), raw, 0644)
}

// downloadS3ToFile fetches an S3 object into eshop-video/apps/ under the
// given filename, the same local directory the existing CCS download
// handler already serves official/testing apps from.
func downloadS3ToFile(key, filename string) error {
	c := communityAppsS3()
	if c == nil {
		return fmt.Errorf("S3 not configured")
	}
	obj, err := c.GetObject(context.Background(), communityAppsBucket, key, minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer obj.Close()
	dst := filepath.Join(samuraiDir, "apps", filename)
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadFrom(obj)
	return err
}

// publishCommunityAppToCatalog mirrors a live community_apps row into
// catalog.json's "apps" list on the "community" channel, downloading its
// base/update CIAs from S3 into eshop-video/apps/ so the existing CCS
// handler can serve them exactly like an official app. Safe to call again
// on every update (keeps old_cias so already-installed consoles can still
// fetch an older TMD).
func publishCommunityAppToCatalog(app *communityApp) error {
	baseFile := fmt.Sprintf("community-%d-base.cia", app.ID)
	if err := downloadS3ToFile(app.CIAKey, baseFile); err != nil {
		return fmt.Errorf("download base cia: %w", err)
	}
	var updateFile string
	if app.UpdateCIAKey != "" {
		updateFile = fmt.Sprintf("community-%d-update-%d.cia", app.ID, app.ReleaseMicro)
		if err := downloadS3ToFile(app.UpdateCIAKey, updateFile); err != nil {
			return fmt.Errorf("download update cia: %w", err)
		}
	}

	return withCatalogLock(func(cat *samuraiCatalog) error {
		idx := -1
		for i := range cat.Apps {
			if cat.Apps[i].NSUID == app.NSUID {
				idx = i
				break
			}
		}
		entry := samuraiApp{
			NSUID:       app.NSUID,
			TitleID:     app.TitleID,
			Name:        app.Name,
			Description: app.Description,
			Publisher:   "Revivetendo Community",
			Icon:        "i/community-app-icon.jpg",
			Banner:      "i/community-app-banner.jpg",
			Price:       app.Price,
			CIA:         baseFile,
			New:         idx == -1,
			OwnerPID:    app.PID,
			Channel:     "community",
		}
		if idx >= 0 {
			entry.New = cat.Apps[idx].New
			entry.OldCIAs = append(cat.Apps[idx].OldCIAs, cat.Apps[idx].CIA)
			// de-dup: don't carry the file forward twice if republished
			// without a CIA change.
			if len(entry.OldCIAs) > 0 && entry.OldCIAs[len(entry.OldCIAs)-1] == baseFile {
				entry.OldCIAs = entry.OldCIAs[:len(entry.OldCIAs)-1]
			}
		}
		if updateFile != "" {
			var oldUpdateCIAs []string
			if idx >= 0 && cat.Apps[idx].Update != nil {
				oldUpdateCIAs = cat.Apps[idx].Update.OldCIAs
				if cat.Apps[idx].Update.CIA != "" && cat.Apps[idx].Update.CIA != updateFile {
					oldUpdateCIAs = append(oldUpdateCIAs, cat.Apps[idx].Update.CIA)
				}
			}
			entry.Update = &struct {
				NSUID   int64    `json:"ns_uid"`
				CIA     string   `json:"cia"`
				OldCIAs []string `json:"old_cias"`
			}{NSUID: app.UpdateNSUID, CIA: updateFile, OldCIAs: oldUpdateCIAs}
		} else if idx >= 0 {
			entry.Update = cat.Apps[idx].Update
		}

		if idx >= 0 {
			cat.Apps[idx] = entry
		} else {
			cat.Apps = append(cat.Apps, entry)
		}
		return nil
	})
}

// unpublishCommunityAppFromCatalog removes an app's listing (staff disable,
// or a rejected app that was briefly live) without touching its DB row or
// build history - re-publishing just adds it back.
func unpublishCommunityAppFromCatalog(app *communityApp) error {
	return withCatalogLock(func(cat *samuraiCatalog) error {
		out := cat.Apps[:0]
		for _, a := range cat.Apps {
			if a.NSUID != app.NSUID {
				out = append(out, a)
			}
		}
		cat.Apps = out
		return nil
	})
}
