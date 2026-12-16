package main

import (
	"database/sql"
	"time"
)

type communityApp struct {
	ID           int64
	PID          uint32
	Name         string
	Description  string
	Price        int // 0 = free
	GitURL       string
	UniqueID     int
	TitleID      string
	NSUID        int64
	UpdateNSUID  int64
	Status       string // draft, pending_review, live, rejected, disabled
	ReviewNote   string
	ApprovedAt   sql.NullTime
	CIAKey       string
	UpdateCIAKey string
	DevBuildKey  string
	IconKey      string
	BannerKey    string
	LastCommit   string
	ReleaseMicro int
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type communityAppBuild struct {
	ID                int64
	AppID             int64
	Kind              string // dev, release
	Status            string // queued, building, success, failed
	Log               string
	GitCommit         string
	SourceSnapshotKey string
	OutputKey         string
	CreatedAt         time.Time
	FinishedAt        sql.NullTime
}

const communityAppCols = `id, pid, name, description, price, git_url, unique_id, title_id, ns_uid, update_ns_uid,
	status, review_note, approved_at, cia_key, update_cia_key, dev_build_key, icon_key, banner_key, last_commit,
	release_micro, created_at, updated_at`

func scanCommunityApp(row interface{ Scan(...any) error }) (*communityApp, error) {
	var a communityApp
	err := row.Scan(&a.ID, &a.PID, &a.Name, &a.Description, &a.Price, &a.GitURL, &a.UniqueID, &a.TitleID,
		&a.NSUID, &a.UpdateNSUID, &a.Status, &a.ReviewNote, &a.ApprovedAt, &a.CIAKey, &a.UpdateCIAKey,
		&a.DevBuildKey, &a.IconKey, &a.BannerKey, &a.LastCommit, &a.ReleaseMicro, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// developerIsVerified: a developer with at least one app that has ever gone
// live (approved_at set, even if currently disabled) counts as verified -
// their next submissions auto-approve instead of queuing for review.
func developerIsVerified(pid uint32) bool {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM community_apps WHERE pid = $1 AND approved_at IS NOT NULL`, pid).Scan(&n)
	return n > 0
}

func createCommunityApp(pid uint32, name, description, gitURL string, price int) (*communityApp, error) {
	uniqueID, titleID, _, err := generateCommunityTitleID(db)
	if err != nil {
		return nil, err
	}
	var id int64
	err = db.QueryRow(`INSERT INTO community_apps (pid, name, description, price, git_url, unique_id, title_id, ns_uid, update_ns_uid)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
		pid, name, description, price, gitURL, uniqueID, titleID, int64(0), int64(0)).Scan(&id)
	if err != nil {
		return nil, err
	}
	// ns_uid/update_ns_uid are derived from our own row id (5002.. block,
	// kept entirely separate from the 5001.. block official/testing apps
	// use in catalog.json, so there is no cross-table collision to check).
	nsuid := 50020000000000 + id
	updateNSUID := 50020100000000 + id
	if _, err := db.Exec(`UPDATE community_apps SET ns_uid = $1, update_ns_uid = $2 WHERE id = $3`, nsuid, updateNSUID, id); err != nil {
		return nil, err
	}
	return getCommunityApp(id)
}

func getCommunityApp(id int64) (*communityApp, error) {
	row := db.QueryRow(`SELECT `+communityAppCols+` FROM community_apps WHERE id = $1`, id)
	return scanCommunityApp(row)
}

func listCommunityAppsByPID(pid uint32) ([]*communityApp, error) {
	rows, err := db.Query(`SELECT `+communityAppCols+` FROM community_apps WHERE pid = $1 ORDER BY created_at DESC`, pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*communityApp
	for rows.Next() {
		a, err := scanCommunityApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func listCommunityAppsByStatus(status string) ([]*communityApp, error) {
	rows, err := db.Query(`SELECT `+communityAppCols+` FROM community_apps WHERE status = $1 ORDER BY created_at`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*communityApp
	for rows.Next() {
		a, err := scanCommunityApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func updateCommunityAppConfig(id int64, name, description, gitURL string, price int) error {
	_, err := db.Exec(`UPDATE community_apps SET name=$1, description=$2, git_url=$3, price=$4, updated_at=NOW() WHERE id=$5`,
		name, description, gitURL, price, id)
	return err
}

func setCommunityAppStatus(id int64, status, reviewNote string) error {
	if status == "live" {
		_, err := db.Exec(`UPDATE community_apps SET status=$1, review_note=$2, approved_at=COALESCE(approved_at, NOW()), updated_at=NOW() WHERE id=$3`,
			status, reviewNote, id)
		return err
	}
	_, err := db.Exec(`UPDATE community_apps SET status=$1, review_note=$2, updated_at=NOW() WHERE id=$3`, status, reviewNote, id)
	return err
}

// recordCommunityAppBaseRelease stores the newly built base CIA's S3 key
// and (if this is the app's first-ever release) moves it to pending_review
// or straight to live for a verified developer.
func recordCommunityAppBaseRelease(a *communityApp, ciaKey, commit string) error {
	status := "pending_review"
	if developerIsVerified(a.PID) {
		status = "live"
	}
	_, err := db.Exec(`UPDATE community_apps SET cia_key=$1, last_commit=$2,
		status=$3, approved_at=CASE WHEN $3='live' THEN COALESCE(approved_at, NOW()) ELSE approved_at END,
		updated_at=NOW() WHERE id=$4`, ciaKey, commit, status, a.ID)
	return err
}

// recordCommunityAppUpdateRelease stores a new update CIA for an app that
// already has a live/previously-approved base, bumping release_micro.
func recordCommunityAppUpdateRelease(a *communityApp, updateCIAKey, commit string) error {
	status := "pending_review"
	if developerIsVerified(a.PID) {
		status = "live"
	}
	_, err := db.Exec(`UPDATE community_apps SET update_cia_key=$1, last_commit=$2, release_micro=release_micro+1,
		status=$3, approved_at=CASE WHEN $3='live' THEN COALESCE(approved_at, NOW()) ELSE approved_at END,
		updated_at=NOW() WHERE id=$4`, updateCIAKey, commit, status, a.ID)
	return err
}

func createCommunityAppBuild(appID int64, kind string) (int64, error) {
	var id int64
	err := db.QueryRow(`INSERT INTO community_app_builds (app_id, kind, status) VALUES ($1,$2,'queued') RETURNING id`, appID, kind).Scan(&id)
	return id, err
}

func updateCommunityAppBuild(id int64, status, logText, gitCommit, snapshotKey, outputKey string) error {
	finished := interface{}(nil)
	if status == "success" || status == "failed" {
		finished = time.Now()
	}
	_, err := db.Exec(`UPDATE community_app_builds SET status=$1, log=$2, git_commit=COALESCE(NULLIF($3,''), git_commit),
		source_snapshot_key=COALESCE(NULLIF($4,''), source_snapshot_key), output_key=COALESCE(NULLIF($5,''), output_key),
		finished_at=COALESCE($6, finished_at) WHERE id=$7`,
		status, logText, gitCommit, snapshotKey, outputKey, finished, id)
	return err
}

func getCommunityAppBuild(id int64) (*communityAppBuild, error) {
	var b communityAppBuild
	err := db.QueryRow(`SELECT id, app_id, kind, status, log, git_commit, source_snapshot_key, output_key, created_at, finished_at
		FROM community_app_builds WHERE id = $1`, id).Scan(&b.ID, &b.AppID, &b.Kind, &b.Status, &b.Log, &b.GitCommit,
		&b.SourceSnapshotKey, &b.OutputKey, &b.CreatedAt, &b.FinishedAt)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// deleteCommunityAppRows removes an app and its build history from the DB.
// Callers must have already handled anything external (S3 objects, catalog
// publish) first - this is the point of no return.
func deleteCommunityAppRows(appID int64) error {
	if _, err := db.Exec(`DELETE FROM community_app_builds WHERE app_id = $1`, appID); err != nil {
		return err
	}
	_, err := db.Exec(`DELETE FROM community_apps WHERE id = $1`, appID)
	return err
}

func listCommunityAppBuilds(appID int64) ([]*communityAppBuild, error) {
	rows, err := db.Query(`SELECT id, app_id, kind, status, log, git_commit, source_snapshot_key, output_key, created_at, finished_at
		FROM community_app_builds WHERE app_id = $1 ORDER BY created_at DESC`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*communityAppBuild
	for rows.Next() {
		var b communityAppBuild
		if err := rows.Scan(&b.ID, &b.AppID, &b.Kind, &b.Status, &b.Log, &b.GitCommit,
			&b.SourceSnapshotKey, &b.OutputKey, &b.CreatedAt, &b.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}
