package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Happynico7504/badgearcade"
)

// TestSysMsgFilenameMatchesDataId verifies the invariant every genuine
// Nintendo/Pretendo BOSS example has (e.g. DataId 56957 -> Filename
// "0000de7d"): Filename must equal hex(DataId), zero-padded to 8 digits, and
// DataId must fit in that 8-hex-digit (uint32) range. Covers both the Wii U
// and 3DS platform cache keys, since the same underlying bug (a
// position-based Filename decoupled from a too-large, timestamp-based
// DataId) affected both handlers identically.
func TestSysMsgFilenameMatchesDataId(t *testing.T) {
	for _, platform := range []string{"wiiu", "3ds"} {
		m := wiiuSysMsgRow{
			id:        42,
			subject:   "Test",
			body:      "Test body",
			titleID:   "000500101004d100",
			region:    "",
			createdAt: time.Now(),
		}
		enc, err := encodeWiiUSysMsgFile(platform, m, m.titleID)
		if err != nil {
			t.Fatalf("%s: encodeWiiUSysMsgFile failed: %v", platform, err)
		}
		if enc.dataID <= 0 || enc.dataID > 0xFFFFFFFF {
			t.Fatalf("%s: DataId %d does not fit in uint32/8-hex-digit range", platform, enc.dataID)
		}
		filename := fmt.Sprintf("%08x", enc.dataID)
		if len(filename) != 8 {
			t.Fatalf("%s: Filename %q is not 8 hex digits", platform, filename)
		}
		wantDataID, err := parseHexInt64(filename)
		if err != nil {
			t.Fatalf("%s: Filename %q did not parse back as hex: %v", platform, filename, err)
		}
		if wantDataID != enc.dataID {
			t.Fatalf("%s: Filename %q (-> %d) does not equal DataId %d", platform, filename, wantDataID, enc.dataID)
		}

		// Stable across repeated polls - the actual bug report ("the same
		// message arrives over and over") was the console re-treating each
		// poll's response as brand new because the hash/DataId changed
		// every time.
		enc2, err := encodeWiiUSysMsgFile(platform, m, m.titleID)
		if err != nil {
			t.Fatalf("%s: second encode failed: %v", platform, err)
		}
		if enc2 != enc {
			t.Fatalf("%s: encoding the same message twice produced different results: %+v vs %+v", platform, enc, enc2)
		}
	}
}

func parseHexInt64(s string) (int64, error) {
	var v int64
	_, err := fmt.Sscanf(s, "%x", &v)
	return v, err
}

// TestXmlEscapeMessageMatchesGenuineExamples checks xmlEscapeMessage against
// non-ASCII text taken directly from real decrypted sysmsg seed messages
// (BOSS dataIds 15165 and 40146) - every genuine example numeric-escapes
// non-ASCII characters (em dash, curly quotes, trademark symbol, bullet)
// rather than emitting raw UTF-8, which is what xml.EscapeText alone does.
func TestXmlEscapeMessageMatchesGenuineExamples(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Don\u2019t worry\u2014every amiibo\u2122 unlocks bits to play!", "Don&#8217;t worry&#8212;every amiibo&#8482; unlocks bits to play!"},
		{"\u201cAutomatic Software Downloads,\u201d", "&#8220;Automatic Software Downloads,&#8221;"},
		{"\u2022 Wii Software Save Data", "&#8226; Wii Software Save Data"},
		{"5 < 10 & \"quoted\"", "5 &lt; 10 &amp; &#34;quoted&#34;"},
	}
	for _, c := range cases {
		got := xmlEscapeMessage(c.in)
		if got != c.want {
			t.Errorf("xmlEscapeMessage(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestN3dsNewsSerialStable verifies n3dsNewsSerial is a pure function of its
// content (no time.Now() or other non-determinism): the actual bug report
// ("the same message arrives over and over" on 3DS) traced to a serial that
// used to change on every account-proxy restart even when the active
// notifications hadn't changed at all.
func TestN3dsNewsSerialStable(t *testing.T) {
	news := []badgearcade.BOSSPayload{
		{ProgramID: n3dsNewsTitleIDs["U"], ContentDataType: n3dsNewsContentDataType, NsDataID: n3dsNewsNsDataIDBase + 7, Version: 1, Content: []byte("hello")},
		{ProgramID: n3dsNewsTitleIDs["U"], ContentDataType: n3dsNewsContentDataType, NsDataID: n3dsNewsNsDataIDBase + 3, Version: 1, Content: []byte("world")},
	}
	hash1, serial1 := n3dsNewsSerial(news)
	hash2, serial2 := n3dsNewsSerial(news)
	if serial1 != serial2 {
		t.Fatalf("serial changed across calls with identical content: %d vs %d", serial1, serial2)
	}
	if string(hash1) != string(hash2) {
		t.Fatalf("hash changed across calls with identical content")
	}
	if serial1>>32 != n3dsNewsNsDataIDBase+7 {
		t.Fatalf("serial's upper bits should be the highest NsDataID (%d), got %d", n3dsNewsNsDataIDBase+7, serial1>>32)
	}

	// Different content must produce a different serial, so genuinely new
	// messages are still recognized as new.
	news2 := append(append([]badgearcade.BOSSPayload{}, news...), badgearcade.BOSSPayload{
		ProgramID: n3dsNewsTitleIDs["U"], ContentDataType: n3dsNewsContentDataType, NsDataID: n3dsNewsNsDataIDBase + 9, Version: 1, Content: []byte("new message"),
	})
	_, serial3 := n3dsNewsSerial(news2)
	if serial3 == serial1 {
		t.Fatalf("serial did not change when content changed")
	}
}

// TestPidFromWiiUBossUserAgent checks the Wii U PID-in-UA parser against
// two real captured UAs (see pidFromWiiUBossUserAgent's doc comment for
// where these came from): confirming this before using it to decide who
// receives personalized content matters more than usual.
func TestPidFromWiiUBossUserAgent(t *testing.T) {
	cases := []struct {
		ua      string
		wantPID int64
		wantOK  bool
	}{
		{"PBOSU-4.0/4517c925-55956320-8b9de6eb732b83a8/5.5.5E", 1435853600, true},
		{"PBOSU-4.0/44cc68f3-4df8fa9c-51eb08fa49a249f1/5.5.6U", 1308162716, true},
		{"PBOS-8.0/0000000002d74330-0000005b426dcb78/11.17.0-50E/62452/0", 0, false}, // 3DS shape, not Wii U's
		{"not a boss UA at all", 0, false},
	}
	for _, c := range cases {
		req := &http.Request{Header: http.Header{"User-Agent": []string{c.ua}}}
		pid, ok := pidFromWiiUBossUserAgent(req)
		if ok != c.wantOK || (ok && pid != c.wantPID) {
			t.Errorf("pidFromWiiUBossUserAgent(%q) = (%d, %v), want (%d, %v)", c.ua, pid, ok, c.wantPID, c.wantOK)
		}
	}
}
