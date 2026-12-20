package main

// 3DS HOME Menu notifications ("SpotPass notifications" from the notification
// module, title 0004013000003502), built from n3ds_system_messages.
//
// Format recovered 2026-10-07 from Nintendo's own Swapdoodle ring files
// (RNG_NT1/nt1, RNG_NT2/nt2), decrypted with the 3DS BOSS key: a 3DS BOSS file
// can carry payloads for several titles, and a payload addressed to the
// notification module (ContentDataType 0x00020001) becomes a HOME Menu
// notification. Its content:
//
//	0x00   flags: 01 01 <has image> 01, then 4 zero bytes
//	0x08   u64 title ID the notification can launch (0 = none)
//	0x20   title, UTF-16LE, 0x40 bytes (31 characters + terminator)
//	0x60   message, UTF-16LE, up to 0x17E0
//	0x17E0 optional JPEG (not used here)
//
// The 3DS never asks us for a generic system-message channel (the old
// sysmsg-tasksheet guess was never requested), so the notifications ride along
// in files of tasks consoles do poll: Swapdoodle's RNG_NT1 (the path Nintendo
// itself used) and NZOffPg.

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/Happynico7504/badgearcade"
)

const (
	// n3dsNewsTitleIDs are the Notification/News module's own ProgramID, per
	// system region (Nintendo's standard JPN/USA/EUR system-title numbering:
	// .../3402, .../3502, .../3602) - a BOSS payload addressed to the wrong
	// region's ProgramID isn't the console's own notification module, so a
	// single hardcoded USA value here silently dropped every notification on
	// non-USA consoles. Keyed by the same J/U/E letter as
	// badgeArcadeUserAgentRegionRe (main.go); "U" is also the fallback when
	// the region can't be determined from the request.
	n3dsNewsContentDataType = 0x00020001
	n3dsNewsContentSize     = 0x17E0
	// n3dsNewsNsDataIDBase + message id identifies a notification to the
	// console, so each message is shown once (Nintendo's own were in the 39000s).
	n3dsNewsNsDataIDBase = 0x00A00000
)

var n3dsNewsTitleIDs = map[string]uint64{
	"J": 0x0004013000003402,
	"U": 0x0004013000003502,
	"E": 0x0004013000003602,
}

// n3dsNewsTitleIDForRequest picks the Notification module's ProgramID for the
// requesting console's own system region, from the same User-Agent
// region-letter convention as badgeArcadeRegionForRequest (main.go) - unlike
// Badge Arcade, the module's ProgramID only needs the J/U/E split, not a
// specific EU locale, so no IP geolocation fallback is needed here.
func n3dsNewsTitleIDForRequest(r *http.Request) uint64 {
	if r != nil {
		if m := badgeArcadeUserAgentRegionRe.FindStringSubmatch(r.Header.Get("User-Agent")); m != nil {
			if id, ok := n3dsNewsTitleIDs[m[1]]; ok {
				return id
			}
		}
	}
	return n3dsNewsTitleIDs["U"]
}

func putUTF16(dst []byte, s string) {
	for i, c := range utf16.Encode([]rune(s)) {
		if 2*i+2 > len(dst)-2 { // keep the terminator
			break
		}
		binary.LittleEndian.PutUint16(dst[2*i:], c)
	}
}

// buildN3DSNews encodes one notification (no image).
func buildN3DSNews(title, message string, launchTitleID uint64) []byte {
	b := make([]byte, n3dsNewsContentSize)
	copy(b, []byte{0x01, 0x01, 0x00, 0x01})
	binary.LittleEndian.PutUint64(b[0x08:], launchTitleID)
	putUTF16(b[0x20:0x60], title)
	putUTF16(b[0x60:], strings.ReplaceAll(message, "\r\n", "\n"))
	return b
}

// n3dsNewsPayloads are the active 3DS system messages as notification payloads.
// title_id is the title a notification can launch; the old sysmsg placeholder
// IDs (000400300000a102/b102) mean none.
func n3dsNewsPayloads(r *http.Request) []badgearcade.BOSSPayload {
	var out []badgearcade.BOSSPayload
	programID := n3dsNewsTitleIDForRequest(r)
	for _, m := range active3DSSysMsgs() {
		var launch uint64
		if !n3dsHomeMenuTitleIDs[strings.ToLower(m.titleID)] {
			launch, _ = strconv.ParseUint(m.titleID, 16, 64)
		}
		out = append(out, badgearcade.BOSSPayload{
			ProgramID:       programID,
			ContentDataType: n3dsNewsContentDataType,
			NsDataID:        uint32(n3dsNewsNsDataIDBase + m.id),
			Version:         1,
			Content:         buildN3DSNews(m.subject, m.body, launch),
		})
	}
	return out
}

var n3dsNewsCache sync.Map // sha256(base file + payloads) -> []byte

// withN3DSNews returns base (a 3DS BOSS file) with the active notifications
// appended as extra payloads; base unchanged when there are none or anything
// fails. Re-encryption is cached per content.
func withN3DSNews(base []byte, r *http.Request) []byte {
	news := n3dsNewsPayloads(r)
	if len(news) == 0 {
		return base
	}
	h := sha256.New()
	h.Write(base)
	for _, p := range news {
		fmt.Fprintf(h, "|%d|%d|%x", p.ProgramID, p.NsDataID, p.Content)
	}
	key := string(h.Sum(nil))
	if v, ok := n3dsNewsCache.Load(key); ok {
		return v.([]byte)
	}
	k, err := loadBoss3DSKey()
	if err != nil {
		log.Printf("3ds news: %v", err)
		return base
	}
	serial, payloads, err := badgearcade.ParseBOSS(k, base)
	if err != nil {
		log.Printf("3ds news: base file: %v", err)
		return base
	}
	out, err := badgearcade.BuildBOSS(k, serial, append(payloads, news...), nil)
	if err != nil {
		log.Printf("3ds news: build: %v", err)
		return base
	}
	n3dsNewsCache.Store(key, out)
	return out
}

// n3dsNewsSerial computes n3dsNewsOnlyFile's own content hash (reused as its
// cache key) and the BuildBOSS serial to pair with it.
//
// serial must be stable for unchanged content, not a fresh wall-clock value
// every call - contrast withN3DSNews just above, which reuses a real
// captured file's own existing serial rather than inventing one. The
// previous time.Now().Unix() here reset on every account-proxy restart even
// when the active notifications hadn't changed at all (n3dsNewsCache is
// in-memory, so a restart always misses it once) - a plausible cause of
// "the same message arrives over and over" on 3DS, the exact same class of
// bug as encodeWiiUSysMsgFile's DataId (see its comment: a real console
// silently skipped a low/stale-looking value, implying the reverse also
// holds - an unstable one looks perpetually new). Combining the highest
// active message's own NsDataID (grows only when a genuinely new message
// appears, never on a mere restart) with the content hash's own bits keeps
// this both stable across restarts and distinct per actual active message
// set.
func n3dsNewsSerial(news []badgearcade.BOSSPayload) (hash []byte, serial uint64) {
	h := sha256.New()
	var maxNsDataID uint32
	for _, p := range news {
		fmt.Fprintf(h, "|%d|%d|%x", p.ProgramID, p.NsDataID, p.Content)
		if p.NsDataID > maxNsDataID {
			maxNsDataID = p.NsDataID
		}
	}
	sum := h.Sum(nil)
	return sum, uint64(maxNsDataID)<<32 | uint64(binary.BigEndian.Uint32(sum[:4]))
}

// n3dsNewsOnlyFile is a BOSS file carrying just the notifications, for tasks
// we have no content of our own for (NZOffPg); nil when there are none.
func n3dsNewsOnlyFile(r *http.Request) []byte {
	news := n3dsNewsPayloads(r)
	if len(news) == 0 {
		return nil
	}
	sum, serial := n3dsNewsSerial(news)
	key := "only" + string(sum)
	if v, ok := n3dsNewsCache.Load(key); ok {
		return v.([]byte)
	}
	k, err := loadBoss3DSKey()
	if err != nil {
		log.Printf("3ds news: %v", err)
		return nil
	}
	out, err := badgearcade.BuildBOSS(k, serial, news, nil)
	if err != nil {
		log.Printf("3ds news: build: %v", err)
		return nil
	}
	n3dsNewsCache.Store(key, out)
	return out
}
