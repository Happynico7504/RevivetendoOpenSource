package main

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// Homebrew unique-id range (same convention our own official/testing apps
// use, e.g. 0xFE5ED-0xFE5F2 in catalog.json): a real update-aware console
// skips any check Nico's NS patch doesn't already bypass for 0x300-0xF7FFF /
// 0xFF000-0xFF3FF, leaving 0xF8000-0xFEFFF reserved for homebrew.
const (
	communityUniqueIDMin = 0xF8000
	communityUniqueIDMax = 0xFEFFF
)

func titleIDFromUniqueID(category string, uniqueID int) string {
	return "0004000" + category + fmt.Sprintf("%06X", uniqueID) + "00"
}

// usedUniqueIDs collects every unique id already spoken for, from the live
// catalog (official/testing apps) and from previously generated community
// apps, so a freshly rolled id can be checked against both.
func usedUniqueIDs(db *sql.DB) (map[int]bool, error) {
	used := map[int]bool{}
	if cat, err := loadSamuraiCatalog(); err == nil {
		for _, app := range cat.Apps {
			if id, ok := uniqueIDFromTitleID(app.TitleID); ok {
				used[id] = true
			}
		}
	}
	rows, err := db.Query(`SELECT unique_id FROM community_apps`)
	if err != nil {
		return used, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			used[id] = true
		}
	}
	return used, rows.Err()
}

// uniqueIDFromTitleID extracts the middle 6 hex digits ("unique id") out of
// a 16-hex-digit title id, e.g. "000400000FE5F200" -> 0xFE5F2.
func uniqueIDFromTitleID(titleID string) (int, bool) {
	if len(titleID) != 16 {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.ToUpper(titleID[8:14]), 16, 64)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

func randomUniqueID() (int, error) {
	span := int64(communityUniqueIDMax - communityUniqueIDMin + 1)
	n, err := rand.Int(rand.Reader, big.NewInt(span))
	if err != nil {
		return 0, err
	}
	return communityUniqueIDMin + int(n.Int64()), nil
}

// generateCommunityTitleID rolls a free unique id in the homebrew range and
// returns it along with the base and update title ids it implies.
func generateCommunityTitleID(db *sql.DB) (uniqueID int, baseTitleID, updateTitleID string, err error) {
	used, err := usedUniqueIDs(db)
	if err != nil {
		return 0, "", "", err
	}
	for attempt := 0; attempt < 200; attempt++ {
		id, err := randomUniqueID()
		if err != nil {
			return 0, "", "", err
		}
		if used[id] {
			continue
		}
		return id, titleIDFromUniqueID("0", id), titleIDFromUniqueID("E", id), nil
	}
	return 0, "", "", fmt.Errorf("community apps: could not find a free unique id after 200 attempts")
}
