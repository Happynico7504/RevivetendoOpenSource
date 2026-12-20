package main

import "time"

// User photo library: up to userPhotosMaxPerUser images per PID, uploaded
// from the real browser's file picker (via relay-admin's /my/photos page,
// since neither OLV nor PNOTE_AP can do a reliable native picker - see
// patches/miiverse's history). Juxtaposition's new-post view picks from
// this list instead of launching a native applet.
const userPhotosMaxPerUser = 25

type userPhoto struct {
	ID        int64
	PID       int64
	Key       string
	ThumbKey  string
	CreatedAt time.Time
}

func countUserPhotos(pid int64) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM user_photos WHERE pid = $1`, pid).Scan(&n)
	return n, err
}

func listUserPhotos(pid int64) ([]userPhoto, error) {
	rows, err := db.Query(`SELECT id, pid, key, thumb_key, created_at FROM user_photos WHERE pid = $1 ORDER BY created_at DESC`, pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []userPhoto
	for rows.Next() {
		var p userPhoto
		if err := rows.Scan(&p.ID, &p.PID, &p.Key, &p.ThumbKey, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func getUserPhoto(pid, id int64) (*userPhoto, error) {
	var p userPhoto
	err := db.QueryRow(`SELECT id, pid, key, thumb_key, created_at FROM user_photos WHERE id = $1 AND pid = $2`, id, pid).
		Scan(&p.ID, &p.PID, &p.Key, &p.ThumbKey, &p.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func createUserPhoto(pid int64, key, thumbKey string) (*userPhoto, error) {
	var p userPhoto
	err := db.QueryRow(`INSERT INTO user_photos (pid, key, thumb_key) VALUES ($1, $2, $3)
		RETURNING id, pid, key, thumb_key, created_at`, pid, key, thumbKey).
		Scan(&p.ID, &p.PID, &p.Key, &p.ThumbKey, &p.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// deleteUserPhotoRow removes the row only if owned by pid, returning
// whether a row was actually deleted (so the caller knows whether to also
// remove the S3 objects).
func deleteUserPhotoRow(pid, id int64) (bool, error) {
	res, err := db.Exec(`DELETE FROM user_photos WHERE id = $1 AND pid = $2`, id, pid)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
