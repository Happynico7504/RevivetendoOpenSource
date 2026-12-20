package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/pires/go-proxyproto"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// pidCache maps remote IP → Pretendo PID, populated from any passing nex_token response.
var pidCache sync.Map

// redirectCache maps uppercased game_server_id → activeRedirect, refreshed from DB every 30s.
var redirectCache sync.Map

// bannedPIDs is a set of globally banned PIDs, refreshed every 30s alongside redirects.
var bannedPIDs sync.Map

// mk8WhitelistedPIDs backs MK8's redirect access_mode = "whitelist" (see
// handleMK8NexToken): only these PIDs get redirected to our own mk8-secure instance,
// everyone else falls through to real Pretendo servers - rebuilt from scratch for MK8
// specifically per explicit request 2026-11-08, after the shared whitelist/review
// system (user_access/review_queue) was removed network-wide on 2026-09-15 (see
// feedback_open_access_policy). This one is scoped to MK8 only and does not revive
// that old table or any other title's access control.
var mk8WhitelistedPIDs sync.Map

type activeRedirect struct {
	ToHost     string
	Port       uint16
	AccessMode string
}

var mongoDB *mongo.Database
var wscMongoDB *mongo.Database

type nexToken struct {
	XMLName     xml.Name `xml:"nex_token"`
	Host        string   `xml:"host"`
	NexPassword string   `xml:"nex_password"`
	PID         uint32   `xml:"pid"`
	Port        uint16   `xml:"port"`
	Token       string   `xml:"token"`
}

type profilePersonMii struct {
	Name     string `xml:"name"`
	Data     string `xml:"data"`
	ImageURL string `xml:"mii_images>mii_image>cached_url"`
}

type profilePerson struct {
	XMLName xml.Name         `xml:"person"`
	PID     uint32           `xml:"pid"`
	PNID    string           `xml:"user_id"`
	Mii     profilePersonMii `xml:"mii"`
}

type serviceTokenResp struct {
	XMLName xml.Name `xml:"service_token"`
	Token   string   `xml:"token"`
}

const juxtAESKeyHex = "6014b79d9a50f090f4b7342d00d33a53cd97760ee3e50c35ad40ab7e01dbddcc"

var db *sql.DB

// swapdoodleDB is a separate connection to swapdoodle-server's own Postgres
// DB (not wiiuchat) - needed by handleNpdlCDN's RNG_EC1 stub to look up
// whether the requesting recipient has a real pending note. Same approach
// relay-admin already uses for its own swapdoodleDB.
var swapdoodleDB *sql.DB

// handshakeStaggerState/staggerHandshakePerIP are shared by every TLS
// listener that wants the same per-remote-IP handshake desync used by the
// OLV/HPP listener (port 7443, see is3DSSensitiveHost's doc comment for the
// original 2026-08-27 finding: a real 3DS's ssl:C module throwing genuine
// "tls: unexpected message" alerts when multiple handshakes to us land in
// the same second). Extracted to package scope 2026-08-27 so the ACT/account
// listener (port 6666) can reuse the exact same throttle - the 3DS's act
// module hits that listener too (see nimbus's account_url.s patch), and
// unlike the OLV listener there's no per-hostname SNI signal there to gate
// on (Wii U and 3DS both present the same "act.nicochristmann.net" SNI), so
// this applies unconditionally per remote IP rather than being 3DS-gated.
// Low risk: account/OAuth traffic on 6666 is not bursty the way Swap
// Doodle's HPP/BOSS calls are, so a real Wii U will essentially never see
// more than one connection per 300ms window from the same IP anyway.
var handshakeStaggerState = struct {
	mu   sync.Mutex
	next map[string]time.Time
}{next: make(map[string]time.Time)}

func staggerHandshakePerIP(remoteAddr net.Addr) {
	remote := "unknown"
	if remoteAddr != nil {
		if host, _, err := net.SplitHostPort(remoteAddr.String()); err == nil {
			remote = host
		}
	}
	const minGap = 300 * time.Millisecond
	// Caps how far a burst of rapid retries can push a single connection's wait.
	// Without this, N connections from one IP arriving faster than minGap apart
	// each wait longer than the last (0, 300ms, 600ms, 900ms, ...) - fine for a
	// couple of genuinely-concurrent handshakes, but once a client starts
	// retry-storming after an unrelated first failure, the growing artificial
	// delay can itself exceed the client's own handshake timeout, turning one
	// transient failure into a multi-minute cascade of new ones. Confirmed
	// 2026-09-15: real WSC players' Wii Us hit "tls: unexpected message" in
	// tight same-second bursts of 3-5 retries on this account listener (6666),
	// which the console likely surfaces as "disconnected from the Internet".
	// Capping at one minGap keeps the per-IP desync for the common case while
	// preventing the cascade.
	const maxWait = minGap
	handshakeStaggerState.mu.Lock()
	now := time.Now()
	next := handshakeStaggerState.next[remote]
	if next.Before(now) {
		next = now
	}
	wait := next.Sub(now)
	if wait > maxWait {
		wait = maxWait
		next = now.Add(maxWait)
	}
	handshakeStaggerState.next[remote] = next.Add(minGap)
	handshakeStaggerState.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}
}

// handshakeDiag/recordClientHello/tlsHandshakeErrorWriter give the generic
// "http: TLS handshake error from <addr>: <err>" line Go's net/http logs
// internally (server.go calls srv.logf, with no hook to attach extra context)
// some actual TLS detail to go with it. See feedback_wsc_disconnected_from_internet
// memory: real WSC/3DS clients hit bare "tls: unexpected message"/EOF errors
// here with no way to tell what protocol version, ciphers, or SNI they'd sent,
// so the root cause of the *first* failure in a retry burst stayed a mystery.
// Populated from GetConfigForClient (called for every ClientHello, before the
// rest of the handshake - success or failure), keyed by remote addr, and
// consumed (or expired) by the log-line rewriter below so a follow-up failure
// on the same addr can't be attributed to a stale entry.
var handshakeDiag = struct {
	mu     sync.Mutex
	byAddr map[string]handshakeDiagEntry
}{byAddr: make(map[string]handshakeDiagEntry)}

type handshakeDiagEntry struct {
	summary string
	at      time.Time
}

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionSSL30:
		return "SSL3.0"
	case tls.VersionTLS10:
		return "TLS1.0"
	case tls.VersionTLS11:
		return "TLS1.1"
	case tls.VersionTLS12:
		return "TLS1.2"
	case tls.VersionTLS13:
		return "TLS1.3"
	default:
		return fmt.Sprintf("0x%04x", v)
	}
}

// recordClientHello snapshots the handshake-relevant fields of a ClientHello
// for later attachment to a same-address handshake-error log line. Call this
// unconditionally from every GetConfigForClient on both TLS listeners (6666
// and 7443) - cheap, and we don't know in advance which handshakes will fail.
func recordClientHello(chi *tls.ClientHelloInfo) {
	if chi.Conn == nil {
		return
	}
	versions := make([]string, len(chi.SupportedVersions))
	for i, v := range chi.SupportedVersions {
		versions[i] = tlsVersionName(v)
	}
	ciphers := make([]string, len(chi.CipherSuites))
	for i, c := range chi.CipherSuites {
		ciphers[i] = tls.CipherSuiteName(c)
	}
	summary := fmt.Sprintf("sni=%q tlsVersions=%v ciphers=%v alpn=%v",
		chi.ServerName, versions, ciphers, chi.SupportedProtos)

	remote := chi.Conn.RemoteAddr().String()
	handshakeDiag.mu.Lock()
	handshakeDiag.byAddr[remote] = handshakeDiagEntry{summary: summary, at: time.Now()}
	handshakeDiag.mu.Unlock()
}

// tlsHandshakeErrorRe matches net/http's internal "http: TLS handshake error
// from 1.2.3.4:5678: <reason>" log line so tlsHandshakeErrorWriter can pull
// the remote addr back out and look up its recorded ClientHello.
var tlsHandshakeErrorRe = regexp.MustCompile(`TLS handshake error from ([0-9a-fA-F.:\[\]]+:\d+):`)

// tlsHandshakeErrorWriter is installed as an http.Server's ErrorLog output so
// every "TLS handshake error" line gets the matching recordClientHello
// summary appended before being written through, and passes every other log
// line (there are no others from net/http's ErrorLog in practice) through
// unchanged.
type tlsHandshakeErrorWriter struct{}

func (tlsHandshakeErrorWriter) Write(p []byte) (int, error) {
	line := string(p)
	if m := tlsHandshakeErrorRe.FindStringSubmatch(line); m != nil {
		addr := m[1]
		handshakeDiag.mu.Lock()
		entry, ok := handshakeDiag.byAddr[addr]
		if ok {
			delete(handshakeDiag.byAddr, addr)
		}
		handshakeDiag.mu.Unlock()
		if ok {
			line = strings.TrimRight(line, "\n") + " clientHello=[" + entry.summary + "]\n"
		} else {
			line = strings.TrimRight(line, "\n") + " clientHello=[no ClientHello recorded]\n"
		}
	}
	return os.Stderr.Write([]byte(line))
}

func init() {
	go func() {
		for range time.Tick(30 * time.Second) {
			cutoff := time.Now().Add(-30 * time.Second)
			handshakeDiag.mu.Lock()
			for addr, entry := range handshakeDiag.byAddr {
				if entry.at.Before(cutoff) {
					delete(handshakeDiag.byAddr, addr)
				}
			}
			handshakeDiag.mu.Unlock()
		}
	}()
}

func main() {
	adoptKeepAlives()
	godotenv.Load("/nico-pretendo-bridge/wiiu-chat-secure/.env")
	// Prefixed load (godotenv.Load does not override already-set vars) so
	// this can't collide with wiiu-chat-secure's own env - see
	// swapdoodleS3Client's doc comment for why account-proxy needs these.
	if env, err := godotenv.Read("/nico-pretendo-bridge/swapdoodle/.env"); err == nil {
		for _, k := range []string{"PN_SD_CONFIG_S3_ENDPOINT", "PN_SD_CONFIG_S3_ACCESS_KEY", "PN_SD_CONFIG_S3_ACCESS_SECRET", "PN_SD_CONFIG_S3_BUCKET", "PN_SD_POSTGRES_URI"} {
			if os.Getenv(k) == "" {
				os.Setenv(k, env[k])
			}
		}
	}
	if sdDB, err := sql.Open("postgres", os.Getenv("PN_SD_POSTGRES_URI")); err != nil {
		log.Printf("swapdoodle db: %v", err)
	} else {
		swapdoodleDB = sdDB
	}

	var err error
	db, err = sql.Open("postgres", os.Getenv("PN_WUC_POSTGRES_URI"))
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer db.Close()

	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS relay_requests (
		id             BIGSERIAL   PRIMARY KEY,
		pid            BIGINT      NOT NULL,
		game_server_id TEXT        NOT NULL,
		requested_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	// NEX tokens for servers that validate logins through account-grpc's
	// ExchangeNEXTokenForUserData (stock Pretendo ConfigurePNValidation): Disney Infinity 3.0.
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS nex_tokens (
		token          TEXT        PRIMARY KEY,
		pid            BIGINT      NOT NULL,
		game_server_id TEXT        NOT NULL,
		system_type    SMALLINT    NOT NULL DEFAULT 1,
		issued_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		expires_at     TIMESTAMPTZ NOT NULL
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS pid_cache (
		auth_hash TEXT        PRIMARY KEY,
		pid       BIGINT      NOT NULL,
		cached_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS wiiu_system_messages (
		id             SERIAL      PRIMARY KEY,
		subject        TEXT        NOT NULL,
		body           TEXT        NOT NULL,
		title_id       TEXT        NOT NULL DEFAULT '000500101004d100',
		high_priority  BOOLEAN     NOT NULL DEFAULT false,
		active         BOOLEAN     NOT NULL DEFAULT true,
		region         TEXT        NOT NULL DEFAULT '',
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`ALTER TABLE wiiu_system_messages ADD COLUMN IF NOT EXISTS region TEXT NOT NULL DEFAULT ''`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS n3ds_system_messages (
		id             SERIAL      PRIMARY KEY,
		subject        TEXT        NOT NULL,
		body           TEXT        NOT NULL,
		title_id       TEXT        NOT NULL DEFAULT '000400300000a102',
		high_priority  BOOLEAN     NOT NULL DEFAULT false,
		active         BOOLEAN     NOT NULL DEFAULT true,
		region         TEXT        NOT NULL DEFAULT '',
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`ALTER TABLE n3ds_system_messages ADD COLUMN IF NOT EXISTS region TEXT NOT NULL DEFAULT ''`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS banned_users (
		pid            BIGINT      PRIMARY KEY,
		reason         TEXT,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS pnid_cache (
		pid        BIGINT      PRIMARY KEY,
		pnid       TEXT        NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	// account_profiles: the account's own profile fields (from Pretendo's
	// profile response at login), served to Juxt by account-grpc.
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS account_profiles (
		pid        BIGINT      PRIMARY KEY,
		birth_date TEXT        NOT NULL DEFAULT '',
		gender     TEXT        NOT NULL DEFAULT '',
		country    TEXT        NOT NULL DEFAULT '',
		language   TEXT        NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS wii_devices (
		username          TEXT        PRIMARY KEY,
		device_id         TEXT        NOT NULL DEFAULT '',
		serial            TEXT        NOT NULL DEFAULT '',
		device_cert       TEXT        NOT NULL DEFAULT '',
		pw_hash           TEXT        NOT NULL DEFAULT '',
		web_password_hash TEXT        NOT NULL DEFAULT '',
		updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		log.Fatalf("schema: %v", err)
	}
	db.Exec(`ALTER TABLE wii_devices ADD COLUMN IF NOT EXISTS pw_hash TEXT NOT NULL DEFAULT ''`)
	db.Exec(`ALTER TABLE wii_devices ADD COLUMN IF NOT EXISTS web_password_hash TEXT NOT NULL DEFAULT ''`)
	db.Exec(`ALTER TABLE wii_devices ADD COLUMN IF NOT EXISTS mii_synced_at TIMESTAMPTZ`)
	db.Exec(`ALTER TABLE wii_devices ADD COLUMN IF NOT EXISTS mii_sync_failed_at TIMESTAMPTZ`)
	// ds_devices caches raw Mii bytes per 3DS PID, keyed the way wii_devices
	// keys Wii U accounts - see cacheDsMii's doc comment for why this exists
	// separately (wii_devices/uploadMiiImages only ever gets populated by
	// Wii-U-shaped flows - /people/@me/profile interception and the
	// wii_devices backfill - which Swapdoodle's PIDs never go through, since
	// Swapdoodle authenticates entirely through its own NASC/locator path).
	// mii_data is nullable and stays NULL until extractMiiFromSwapdoodleNote
	// actually works - see project_swapdoodle_note_format_moderation memory.
	db.Exec(`CREATE TABLE IF NOT EXISTS coin_ledger (
		id BIGSERIAL PRIMARY KEY,
		pid BIGINT NOT NULL,
		delta INTEGER NOT NULL,
		balance_after INTEGER NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		ref TEXT UNIQUE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	// wii_weight_log is diagnostic/experimental (see samurai.go's
	// handleWiiUShopWeight): the exact JS property the Wii U eShop browser's
	// "wood" WebKit port (Wood-API) puts the Balance Board reading under is
	// not confirmed from the WiiU_NWF_1.9.5_OSS source alone (only the DOM
	// event *type* strings - "BALANCEBOARD_READ" etc. - and the generic
	// target/timestamp/type properties every WiiUExtensions event gets are
	// confirmed; JSObjectAddGenericEventData doesn't show the per-type
	// numeric fields). raw stores the whole captured event object as JSON
	// exactly as the page's own for-in dump sent it, so nothing is lost
	// while the real field name is being found on real hardware.
	db.Exec(`CREATE TABLE IF NOT EXISTS wii_weight_log (
		id         BIGSERIAL PRIMARY KEY,
		pid        BIGINT NOT NULL,
		raw        JSONB NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS ip_pid_cache (
		ip        TEXT        PRIMARY KEY,
		pid       BIGINT      NOT NULL,
		cached_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS coin_wallets (
		pid BIGINT PRIMARY KEY,
		balance INTEGER NOT NULL,
		last_grant DATE NOT NULL
	)`)
	// PayPal-bought gift codes (see giftcodes.go), redeemed on a console as a
	// prepaid card code or on the web at relay-admin's /my/redeem.
	db.Exec(`CREATE TABLE IF NOT EXISTS coin_gift_codes (
		code         TEXT        PRIMARY KEY,
		coins        INTEGER     NOT NULL,
		order_id     TEXT        NOT NULL UNIQUE,
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		redeemed_pid BIGINT,
		redeemed_at  TIMESTAMPTZ
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS ds_devices (
		pid              BIGINT      PRIMARY KEY,
		mii_data         BYTEA,
		mii_rendered_at  TIMESTAMPTZ,
		updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS n3ds_devices (
		username    TEXT        PRIMARY KEY,
		device_id   TEXT        NOT NULL DEFAULT '',
		serial      TEXT        NOT NULL DEFAULT '',
		device_cert TEXT        NOT NULL DEFAULT '',
		pw_hash     TEXT        NOT NULL DEFAULT '',
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`ALTER TABLE n3ds_devices ADD COLUMN IF NOT EXISTS web_password_hash TEXT NOT NULL DEFAULT ''`)
	db.Exec(`ALTER TABLE n3ds_devices ADD COLUMN IF NOT EXISTS discord_id TEXT`)
	db.Exec(`ALTER TABLE n3ds_devices ADD COLUMN IF NOT EXISTS mii_synced_at TIMESTAMPTZ`)
	db.Exec(`ALTER TABLE n3ds_devices ADD COLUMN IF NOT EXISTS mii_sync_failed_at TIMESTAMPTZ`)
	migrateCTRDevices()
	db.Exec(`CREATE TABLE IF NOT EXISTS web_logins (id BIGSERIAL PRIMARY KEY, pid BIGINT NOT NULL, ip TEXT NOT NULL, logged_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), success BOOLEAN NOT NULL)`)
	db.Exec(`ALTER TABLE redirects ADD COLUMN IF NOT EXISTS game_server_id TEXT`)
	db.Exec(`ALTER TABLE redirects ADD COLUMN IF NOT EXISTS port INTEGER`)
	db.Exec(`ALTER TABLE redirects ADD COLUMN IF NOT EXISTS access_mode TEXT NOT NULL DEFAULT 'open'`)
	db.Exec(`ALTER TABLE redirects ALTER COLUMN access_mode SET DEFAULT 'open'`)
	db.Exec(`CREATE TABLE IF NOT EXISTS mk8_whitelist (
		pid        BIGINT PRIMARY KEY,
		note       TEXT NOT NULL DEFAULT '',
		added_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	// community_apps: developer-submitted 3DS homebrew via the Revivetendo
	// SDK (see community_apps_*.go). status: draft -> pending_review ->
	// live (in the Apps/community eShop channel) or rejected; a live app
	// can be sent back to disabled by staff if it stops meeting
	// requirements, and returns to pending_review once the dev re-submits.
	// approved_at is set the first time ANY of a developer's apps goes
	// live - that pid's later submissions auto-approve (see
	// developerIsVerified) instead of queuing for review.
	db.Exec(`CREATE TABLE IF NOT EXISTS community_apps (
		id             BIGSERIAL PRIMARY KEY,
		pid            BIGINT NOT NULL,
		name           TEXT NOT NULL DEFAULT '',
		description    TEXT NOT NULL DEFAULT '',
		price          INTEGER NOT NULL DEFAULT 0,
		git_url        TEXT NOT NULL DEFAULT '',
		unique_id      INTEGER NOT NULL,
		title_id       TEXT NOT NULL UNIQUE,
		ns_uid         BIGINT NOT NULL UNIQUE,
		update_ns_uid  BIGINT NOT NULL UNIQUE,
		status         TEXT NOT NULL DEFAULT 'draft',
		review_note    TEXT NOT NULL DEFAULT '',
		approved_at    TIMESTAMPTZ,
		cia_key        TEXT NOT NULL DEFAULT '',
		update_cia_key TEXT NOT NULL DEFAULT '',
		dev_build_key  TEXT NOT NULL DEFAULT '',
		icon_key       TEXT NOT NULL DEFAULT '',
		banner_key     TEXT NOT NULL DEFAULT '',
		last_commit    TEXT NOT NULL DEFAULT '',
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE INDEX IF NOT EXISTS community_apps_pid_idx ON community_apps (pid)`)
	db.Exec(`CREATE INDEX IF NOT EXISTS community_apps_status_idx ON community_apps (status)`)
	// release_micro: how many update CIAs this app has shipped (TMD
	// version = 1024 + release_micro, matching our own apps' convention);
	// 0 means the next release build produces the BASE title instead.
	db.Exec(`ALTER TABLE community_apps ADD COLUMN IF NOT EXISTS release_micro INTEGER NOT NULL DEFAULT 0`)
	// community_app_builds: one row per sync/build run, for staff
	// moderation history. source_snapshot_key/output_key are S3 object
	// keys (see communityAppsBucket); kind dev builds are raw downloads,
	// release builds are what a submission/update sends for review.
	db.Exec(`CREATE TABLE IF NOT EXISTS community_app_builds (
		id                   BIGSERIAL PRIMARY KEY,
		app_id               BIGINT NOT NULL REFERENCES community_apps(id),
		kind                 TEXT NOT NULL,
		status               TEXT NOT NULL DEFAULT 'queued',
		log                  TEXT NOT NULL DEFAULT '',
		git_commit           TEXT NOT NULL DEFAULT '',
		source_snapshot_key  TEXT NOT NULL DEFAULT '',
		output_key           TEXT NOT NULL DEFAULT '',
		created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		finished_at          TIMESTAMPTZ
	)`)
	db.Exec(`CREATE INDEX IF NOT EXISTS community_app_builds_app_idx ON community_app_builds (app_id, created_at DESC)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS user_photos (
		id         BIGSERIAL PRIMARY KEY,
		pid        BIGINT NOT NULL,
		key        TEXT NOT NULL DEFAULT '',
		thumb_key  TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE INDEX IF NOT EXISTS user_photos_pid_idx ON user_photos (pid)`)
	db.Exec(`ALTER TABLE nex_accounts ADD COLUMN IF NOT EXISTS friends_nex_password TEXT`)
	db.Exec(`CREATE TABLE IF NOT EXISTS pretendo_friends (
		owner_pid      BIGINT      NOT NULL,
		friend_pid     BIGINT      NOT NULL,
		friend_nnid    TEXT        NOT NULL DEFAULT '',
		mii_name       TEXT        NOT NULL DEFAULT '',
		mii_data       BYTEA,
		is_online      BOOLEAN     NOT NULL DEFAULT FALSE,
		game_server_id BIGINT      NOT NULL DEFAULT 0,
		befriended_at  TIMESTAMPTZ,
		last_online    TIMESTAMPTZ,
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (owner_pid, friend_pid)
	)`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS is_online BOOLEAN NOT NULL DEFAULT FALSE`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS game_server_id BIGINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS befriended_at TIMESTAMPTZ`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS last_online TIMESTAMPTZ`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS title_id BIGINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS title_version SMALLINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_flags INT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_pid BIGINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_gathering_id INT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk5 SMALLINT NOT NULL DEFAULT 3`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk6 SMALLINT NOT NULL DEFAULT 3`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk7 SMALLINT NOT NULL DEFAULT 3`)
	// The rest of the friend's presence (application data = in-game activity like
	// MK8's "Worldwide Race"), so the console's friend list shows it.
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk1 SMALLINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_message TEXT NOT NULL DEFAULT ''`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk2 BIGINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk3 SMALLINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_unk4 BIGINT NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE pretendo_friends ADD COLUMN IF NOT EXISTS presence_app_data BYTEA`)
	db.Exec(`CREATE TABLE IF NOT EXISTS mii_cache (
		pid        BIGINT PRIMARY KEY,
		pnid       TEXT NOT NULL DEFAULT '',
		mii_name   TEXT NOT NULL DEFAULT '',
		mii_data   BYTEA NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	ensureRvtaTables()

	mongoClient, err := mongo.NewClient(options.Client().ApplyURI("mongodb://localhost:27017/"))
	if err != nil {
		log.Fatalf("mongo client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = mongoClient.Connect(ctx); err != nil {
		log.Fatalf("mongo connect: %v", err)
	}
	mongoDB = mongoClient.Database("pretendo")
	wscMongoDB = mongoClient.Database("wsc")
	go badgeArcadeGalleryLoop()
	go discordPresenceLoop()
	log.Printf("connected to MongoDB")

	refreshRedirects()
	refreshBans()
	refreshMK8Whitelist()
	go func() {
		for range time.Tick(30 * time.Second) {
			refreshRedirects()
			refreshBans()
			refreshMK8Whitelist()
		}
	}()

	go func() {
		for range time.Tick(6 * time.Hour) {
			periodicFriendSync()
		}
	}()

	http.HandleFunc("/", handle)

	// Internal listener: gRPC stub auth + web password setup page (proxied via nginx)
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/internal/auth", handleInternalAuth)
		mux.HandleFunc("/internal/badge-arcade/rebuild", handleBadgeArcadeRebuild)
		mux.HandleFunc("/internal/coins/add", handleInternalCoinsAdd)
		mux.HandleFunc("/internal/coins/spend", handleInternalCoinsSpend)
		mux.HandleFunc("/internal/coins/giftcode/create", handleInternalGiftCodeCreate)
		mux.HandleFunc("/internal/coins/giftcode/redeem", handleInternalGiftCodeRedeem)
		mux.HandleFunc("/internal/debug/giftcode/create", handleDebugGiftCodeCreate)
		mux.HandleFunc("/internal/mii", handleInternalMii)
		mux.HandleFunc("/internal/web/status", handleWebStatus)
		mux.HandleFunc("/internal/web/set-password", handleWebSetPassword)
		mux.HandleFunc("/internal/friends/", handleInternalFriends)
		mux.HandleFunc("/internal/lookup/", handleInternalLookup)
		mux.HandleFunc("/internal/sync/", handleInternalSync)
		mux.HandleFunc("/internal/presence/start/", handlePresenceStart)
		mux.HandleFunc("/internal/presence/stop/", handlePresenceStop)
		mux.HandleFunc("/internal/presence/command/", handlePresenceCommand)
		mux.HandleFunc("/internal/swapdoodle-note-detail/", handleInternalSwapdoodleNoteDetail)
		mux.HandleFunc("/internal/swapdoodle-thumbnail/", handleInternalSwapdoodleThumbnail)
		mux.HandleFunc("/internal/community-apps/", handleInternalCommunityApps)
		mux.HandleFunc("/internal/photos/", handleInternalUserPhotos)
		log.Printf("account proxy internal listener on 127.0.0.1:9191")
		if err := http.ListenAndServe("127.0.0.1:9191", mux); err != nil {
			log.Fatalf("internal listener: %v", err)
		}
	}()

	go startOLVProxy()
	go initMiiImages()
	go backfillDsMiiImages()

	addr := "0.0.0.0:6666"
	log.Printf("account proxy listening on %s (TLS)", addr)

	cert, err := tls.LoadX509KeyPair("certs/nicochristmann-nn-cert.crt", "certs/nicochristmann-nn-cert.key")
	if err != nil {
		log.Fatalf("load cert: %v", err)
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS10,
		Certificates: []tls.Certificate{cert},
		// Shares the OLV/HPP listener's per-remote-IP handshake stagger (see
		// its doc comment on is3DSSensitiveHost/staggerHandshakePerIP) - the
		// 3DS's act module hits this same port (act.nicochristmann.net:6666,
		// see nimbus's account_url.s patch), and unlike the OLV listener
		// there's no per-hostname SNI split between Wii U and 3DS here to
		// gate on, so this applies unconditionally. Returning nil, nil keeps
		// the original tlsCfg for the handshake, per tls.Config's own
		// documented GetConfigForClient behavior.
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			recordClientHello(chi)
			if chi.Conn != nil {
				staggerHandshakePerIP(chi.Conn.RemoteAddr())
			}
			return nil, nil
		},
	}

	tcpLn, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	tlsLn := tls.NewListener(tcpLn, tlsCfg)

	srv := &http.Server{
		TLSConfig: tlsCfg,
		ErrorLog:  log.New(tlsHandshakeErrorWriter{}, "", log.LstdFlags),
		ConnState: func(conn net.Conn, state http.ConnState) {
			log.Printf("conn %s → %s", conn.RemoteAddr(), state)
		},
	}
	log.Fatal(srv.Serve(tlsLn))
}

func refreshRedirects() {
	rows, err := db.Query(`
		SELECT UPPER(game_server_id), to_host, port, COALESCE(access_mode, 'whitelist')
		FROM redirects
		WHERE enabled = true AND game_server_id IS NOT NULL AND port IS NOT NULL`)
	if err != nil {
		log.Printf("refreshRedirects: %v", err)
		return
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var gameID, host, accessMode string
		var port uint16
		if err := rows.Scan(&gameID, &host, &port, &accessMode); err != nil {
			continue
		}
		redirectCache.Store(gameID, activeRedirect{host, port, accessMode})
		seen[gameID] = true
	}
	redirectCache.Range(func(k, _ interface{}) bool {
		if !seen[k.(string)] {
			redirectCache.Delete(k)
		}
		return true
	})
	log.Printf("redirects refreshed: %d active", len(seen))
}

func refreshBans() {
	rows, err := db.Query(`SELECT pid FROM banned_users`)
	if err != nil {
		log.Printf("refreshBans: %v", err)
		return
	}
	defer rows.Close()
	seen := map[uint32]bool{}
	for rows.Next() {
		var pid uint32
		if err := rows.Scan(&pid); err != nil {
			continue
		}
		bannedPIDs.Store(pid, struct{}{})
		seen[pid] = true
	}
	bannedPIDs.Range(func(k, _ interface{}) bool {
		if !seen[k.(uint32)] {
			bannedPIDs.Delete(k)
		}
		return true
	})
}

func checkBanned(pid uint32) bool {
	_, ok := bannedPIDs.Load(pid)
	return ok
}

func refreshMK8Whitelist() {
	rows, err := db.Query(`SELECT pid FROM mk8_whitelist`)
	if err != nil {
		log.Printf("refreshMK8Whitelist: %v", err)
		return
	}
	defer rows.Close()
	seen := map[uint32]bool{}
	for rows.Next() {
		var pid uint32
		if err := rows.Scan(&pid); err != nil {
			continue
		}
		mk8WhitelistedPIDs.Store(pid, struct{}{})
		seen[pid] = true
	}
	mk8WhitelistedPIDs.Range(func(k, _ interface{}) bool {
		if !seen[k.(uint32)] {
			mk8WhitelistedPIDs.Delete(k)
		}
		return true
	})
}

func isMK8Whitelisted(pid uint32) bool {
	_, ok := mk8WhitelistedPIDs.Load(pid)
	return ok
}

func generateJuxtServiceToken(pid uint32) (string, error) {
	aesKey, err := hex.DecodeString(juxtAESKeyHex)
	if err != nil {
		return "", err
	}
	// system_type(1) + token_type(1) + pid(4 LE) + issue_time(8 LE) + title_id(8 LE) + access_level(1)
	plaintext := make([]byte, 23)
	plaintext[0] = 0x01 // WUP (Wii U)
	plaintext[1] = 0x04 // IndependentService
	binary.LittleEndian.PutUint32(plaintext[2:6], pid)
	binary.LittleEndian.PutUint64(plaintext[6:14], uint64(time.Now().UnixMilli()))
	// title_id[14:22] and access_level[22] stay zero
	checksum := crc32.ChecksumIEEE(plaintext)
	checksumBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(checksumBytes, checksum)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := append(plaintext, bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, make([]byte, aes.BlockSize)).CryptBlocks(encrypted, padded)
	return base64.StdEncoding.EncodeToString(append(checksumBytes, encrypted...)), nil
}

// handleServiceToken mints a Juxt-scoped service token locally whenever we already have
// a PID for the caller, regardless of which client_id/service requested it. We used to
// proxy this to Pretendo's real account server first and only substitute our own token on
// success (see git history), but the response's only field we ever kept was the token
// itself - everything else got discarded on marshal - and Pretendo's real server outright
// rejects some client_ids it never registered (e.g. Miiverse/OLV, code 0004 "invalid
// application credentials"), which broke those flows with no working fallback to lose.
// Bans are already enforced independently at the NEX/game-token layer (checkBanned), not
// here, so skipping the upstream call entirely doesn't remove that protection.
func handleServiceToken(w http.ResponseWriter, r *http.Request) {
	pid := fetchRealPID(r)

	if pid == 0 {
		// No cached PID (e.g. never seen this device before) - we can't mint a token
		// without one, so this is the one case where asking Pretendo can still help.
		body, status, headers, err := doUpstream(r)
		if err != nil {
			log.Printf("service_token: upstream error: %v", err)
			http.Error(w, "upstream error", 502)
			return
		}
		log.Printf("service_token: no PID cached for %s, passing Pretendo token (Juxt will reject)", realIP(r))
		writeResponse(w, status, headers, body)
		return
	}

	var ourToken string
	var err error
	if r.URL.Query().Get("client_id") == wiiKaraokeClientID && wiiKaraokeTokenKey != "" {
		ourToken = generateWiiKaraokeServiceToken(pid, r)
	} else {
		ourToken, err = generateJuxtServiceToken(pid)
	}
	if err != nil {
		log.Printf("service_token: generate error for PID=%d: %v", pid, err)
		http.Error(w, "token generation error", http.StatusInternalServerError)
		return
	}
	body, err := xml.MarshalIndent(serviceTokenResp{Token: ourToken}, "", "  ")
	if err != nil {
		log.Printf("service_token: marshal error for PID=%d: %v", pid, err)
		http.Error(w, "token generation error", http.StatusInternalServerError)
		return
	}
	body = append([]byte(xml.Header), body...)
	log.Printf("service_token: minted local token for PID=%d client_id=%s (Pretendo upstream skipped)", pid, r.URL.Query().Get("client_id"))
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// canonicalPNID returns the PNID as a console stored it (our rows are keyed by
// the console's spelling; looked up case-insensitively), or pnid unchanged when
// no console has logged in with it. Web logins with a different spelling are
// refused with pnidCaseMismatchMessage.
func canonicalPNID(pnid string) string {
	var u string
	if db.QueryRow(`SELECT username FROM wii_devices WHERE lower(username) = lower($1)
		UNION ALL SELECT username FROM n3ds_devices WHERE lower(username) = lower($1) LIMIT 1`, pnid).Scan(&u) == nil && u != "" {
		return u
	}
	return pnid
}

// webPasswordHashFor returns an account's web password hash: the Wii U row's when
// it has one, otherwise the 3DS-only row's.
func webPasswordHashFor(username string) string {
	var h string
	db.QueryRow(`SELECT COALESCE(NULLIF(w.web_password_hash,''), n.web_password_hash, '')
		FROM (SELECT $1::text AS u) x
		LEFT JOIN wii_devices w ON w.username = x.u
		LEFT JOIN n3ds_devices n ON n.username = x.u`, username).Scan(&h)
	return h
}

// isCTRDeviceCert reports whether a base64 device certificate belongs to a 3DS
// ("Nintendo CA - G3_NintendoCTR2prod" issuer). Wii U certificates are issued by
// "Root-CA00000003-MS00000012". Checked against all 297 stored certificates: the
// issuer separates the two platforms exactly, unlike serial-number guesses.
func isCTRDeviceCert(cert string) bool {
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(cert), "="))
	return err == nil && bytes.Contains(raw, []byte("NintendoCTR"))
}

// migrateCTRDevices moves any 3DS credentials still sitting in wii_devices into
// n3ds_devices (idempotent). The wii_devices row stays, credentials blanked.
func migrateCTRDevices() {
	rows, err := db.Query(`SELECT username, device_id, serial, device_cert, pw_hash FROM wii_devices WHERE device_cert != ''`)
	if err != nil {
		log.Printf("migrateCTRDevices: query: %v", err)
		return
	}
	type row struct{ user, id, serial, cert, pw string }
	var ctr []row
	for rows.Next() {
		var x row
		if rows.Scan(&x.user, &x.id, &x.serial, &x.cert, &x.pw) == nil && isCTRDeviceCert(x.cert) {
			ctr = append(ctr, x)
		}
	}
	rows.Close()
	for _, x := range ctr {
		db.Exec(`INSERT INTO n3ds_devices (username, device_id, serial, device_cert, pw_hash) VALUES ($1,$2,$3,$4,$5) ON CONFLICT (username) DO NOTHING`, x.user, x.id, x.serial, x.cert, x.pw)
		db.Exec(`UPDATE wii_devices SET device_id = '', serial = '', device_cert = '', pw_hash = '' WHERE username = $1`, x.user)
		log.Printf("migrateCTRDevices: moved 3DS credentials for %q to n3ds_devices", x.user)
	}
}

// loadConsoleCreds returns the console credentials for a PNID: the Wii U's when it
// has any, otherwise the 3DS's. Both are replayed the same way (wiiUHeaders works
// for 3DS credentials too - Pretendo accepted them, e.g. Mii sync for 3DS accounts).
func loadConsoleCreds(username string) (deviceID, serial, cert, pwHash string, ok bool) {
	db.QueryRow(`SELECT device_id, serial, device_cert, pw_hash FROM wii_devices WHERE username = $1 AND device_cert != '' AND pw_hash != ''`, username).
		Scan(&deviceID, &serial, &cert, &pwHash)
	if cert == "" {
		db.QueryRow(`SELECT device_id, serial, device_cert, pw_hash FROM n3ds_devices WHERE username = $1 AND device_cert != '' AND pw_hash != ''`, username).
			Scan(&deviceID, &serial, &cert, &pwHash)
	}
	return deviceID, serial, cert, pwHash, cert != "" && pwHash != ""
}

func storeDeviceHeaders(username, pwHash string, r *http.Request) {
	deviceID := r.Header.Get("X-Nintendo-Device-Id")
	serial := r.Header.Get("X-Nintendo-Serial-Number")
	cert := r.Header.Get("X-Nintendo-Device-Cert")
	if username == "" || (deviceID == "" && cert == "") {
		return
	}
	if isCTRDeviceCert(cert) {
		// A 3DS console. Its credentials live in n3ds_devices so a 3DS login can never
		// overwrite the Wii U credentials of the same PNID (and vice versa). wii_devices
		// only ever holds accounts that have actually connected a Wii U; a 3DS-only
		// account keeps its web password in n3ds_devices.web_password_hash.
		db.Exec(`INSERT INTO n3ds_devices (username, device_id, serial, device_cert, pw_hash, updated_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
			ON CONFLICT (username) DO UPDATE SET
				device_id   = EXCLUDED.device_id,
				serial      = EXCLUDED.serial,
				device_cert = EXCLUDED.device_cert,
				pw_hash     = EXCLUDED.pw_hash,
				updated_at  = NOW()`,
			username, deviceID, serial, cert, pwHash)
		return
	}
	db.Exec(`INSERT INTO wii_devices (username, device_id, serial, device_cert, pw_hash, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (username) DO UPDATE SET
			device_id   = EXCLUDED.device_id,
			serial      = EXCLUDED.serial,
			device_cert = EXCLUDED.device_cert,
			pw_hash     = EXCLUDED.pw_hash,
			updated_at  = NOW()`,
		username, deviceID, serial, cert, pwHash)
	// A PNID that linked Discord back when it only had a 3DS keeps that link once its
	// Wii U connects (WiiU Chat call DMs look the link up on the Wii U row).
	db.Exec(`UPDATE wii_devices SET discord_id = n.discord_id FROM n3ds_devices n
		WHERE wii_devices.username = $1 AND n.username = $1
		AND wii_devices.discord_id IS NULL AND n.discord_id IS NOT NULL`, username)
}

// statusRecorder remembers the status a handler wrote, for logAuthFail.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// handle serves the console account server (port 6666) and logs every request
// whose authentication failed for fail2ban (see logAuthFail).
func handle(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w}
	handleAccount(rec, r)
	if authFailed(r, rec.status) {
		logAuthFail(r, rec.status)
	}
}

// authFailed: any 401 or 403 (Pretendo answers requests that don't look like a
// console's with 403 "An anomaly was detected"), or a login
// (access_token/generate) refused with 400 (wrong password or unknown account).
func authFailed(r *http.Request, status int) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	return status == http.StatusBadRequest && strings.HasSuffix(r.URL.Path, "/access_token/generate")
}

// logAuthFail writes the line fail2ban's "account-auth" jail counts
// (/etc/fail2ban/filter.d/account-auth.conf: 5 within 15 minutes bans the address
// for 30 minutes). Port 6666 is reached directly, so peer is the real TCP peer
// (the relay's address for relayed players, which the jail ignores);
// X-Forwarded-For can be forged and is logged for reference only.
func logAuthFail(r *http.Request, status int) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	log.Printf("auth-fail peer=%s client=%s status=%d %s %s", peer, realIP(r), status, r.Method, r.URL.Path)
}

func handleAccount(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %s", r.Method, r.RequestURI)
	gameServerID := r.URL.Query().Get("game_server_id")

	// Intercept OAuth to cache device headers for web login.
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_token/generate") {
		var bodyBuf []byte
		if r.Body != nil {
			bodyBuf, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(bodyBuf))
		}
		// 2026-09-22: the per-request file dump that used to live here (every access_token/generate
		// request, headers + form body including the password hash, written to
		// /nico-pretendo-bridge/act-capture/) was marked TEMPORARY for one 2026-08-22 debugging
		// session and never removed - it ran for a month, capturing 159 distinct accounts' password
		// hashes across 3121 files before being found and removed. Do not reintroduce logging of
		// this request's headers or body anywhere; the password hash is a real, replayable
		// credential, not a display-only value.
		if vals, err := url.ParseQuery(string(bodyBuf)); err == nil {
			if uid := vals.Get("user_id"); uid != "" {
				storeDeviceHeaders(uid, vals.Get("password"), r)
			}
		}
	}

	// 2026-09-21: the 3DS's act uploads its device attributes (uuid_account, ctr_nex_*, ...)
	// right after the OAuth token on every full login. Pretendo has no such endpoint and
	// answered 404 every time (83 of 83 in the logs); 60 of the 84 full logins were then
	// followed ~2 minutes later (median 114 s) by a second, token-only login: Badge Arcade's
	// "double load". Accept the upload locally instead of forwarding it.
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/people/@me/devices/@current/attributes") {
		if r.Body != nil {
			io.Copy(io.Discard, r.Body)
		}
		log.Printf("device attributes from %s: accepted locally (Pretendo would 404)", realIP(r))
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}

	if strings.HasSuffix(r.URL.Path, "/service_token/@me") {
		handleServiceToken(w, r)
		return
	}

	if strings.HasSuffix(r.URL.Path, "/nex_token/@me") {
		if v, ok := redirectCache.Load(strings.ToUpper(gameServerID)); ok {
			rd := v.(activeRedirect)
			switch strings.ToUpper(gameServerID) {
			case "1005A000":
				handleNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case "101AC900":
				handleDisneyInfinityNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case wiiKaraokeGameServerID:
				handleWiiKaraokeNexToken(w, r, rd.ToHost, rd.Port)
			case "1010EB00":
				handleMK8NexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case "1012F100":
				handleWSCNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case "10145E00":
				handleABSWNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case "00003200":
				handleFriendsNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case "101D9D00":
				handleMinecraftNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			case "00134600":
				handleBadgeArcadeNexToken(w, r, rd.ToHost, rd.Port, rd.AccessMode)
			default:
				proxyAndCachePID(w, r)
			}
		} else {
			proxyAndCachePID(w, r)
		}
		return
	}

	// Intercept profile responses to capture PID early and queue new users.
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/people/@me/profile") {
		body, status, headers, err := doUpstream(r)
		if err != nil {
			http.Error(w, "upstream error", 502)
			return
		}
		if status == http.StatusOK {
			var p profilePerson
			if xml.Unmarshal(body, &p) == nil && p.PID != 0 {
				ip := realIP(r)
				pidCache.Store(ip, p.PID)
				if hash := authHash(r); hash != "" {
					storePIDInDB(hash, p.PID)
					storeMiiName(p.PID, p.Mii.Name)
					go uploadMiiImages(p.PID, p.Mii.Data)
				}
				if p.PNID != "" {
					db.Exec(`INSERT INTO pnid_cache (pid, pnid)
					         VALUES ($1, $2)
					         ON CONFLICT (pid) DO UPDATE SET pnid = EXCLUDED.pnid, updated_at = NOW()`,
						p.PID, p.PNID)
					cachePNIDMapping(p.PID, p.PNID)
				}
				log.Printf("profile: captured PID=%d PNID=%q for %s (%s; console %s)", p.PID, p.PNID, ip, profileLocaleSummary(body), consoleLocaleHeaders(r))
				storeAccountProfile(p.PID, body) // before the region correction below: the account's own values
				storeFriendsNNA(p.PID, p.PNID, p.Mii.Name, p.Mii.Data)
				if b, changed := matchProfileToConsoleRegion(r, body); changed {
					body = b
					log.Printf("profile: PID=%d account region doesn't fit the console, reporting -> %s", p.PID, profileLocaleSummary(body))
				}
				if b := applyProfileLocaleOverride(p.PID, body); !bytes.Equal(b, body) {
					body = b
					log.Printf("profile: PID=%d locale overridden for testing -> %s", p.PID, profileLocaleSummary(body))
				}
			}
			body = fixProfileUTCOffset(body)
		}
		writeResponse(w, status, headers, body)
		return
	}

	proxy(w, r, nil)
}

func handleNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 {
		if checkBanned(pid) {
			log.Printf("WiiUChat: PID=%d is banned, proxying to Pretendo", pid)
			proxyAndCachePID(w, r)
			return
		}
	}

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "token error", 500)
		return
	}
	sessionToken := fmt.Sprintf("%x", b)

	if _, err := db.Exec(`
		INSERT INTO nex_sessions (token, ip, expires_at)
		VALUES ($1, $2, NOW() + INTERVAL '5 minutes')
	`, sessionToken, ip); err != nil {
		log.Printf("insert session: %v", err)
		http.Error(w, "db error", 500)
		return
	}

	if pid == 0 {
		db.QueryRow(`
			SELECT pid FROM nex_sessions
			WHERE ip = $1 AND pid IS NOT NULL
			ORDER BY expires_at DESC LIMIT 1
		`, ip).Scan(&pid)
	}

	// Pre-populate nex_accounts so PasswordFromPID works when the Wii U connects
	// to the NEX auth server. The nex-go framework calls AccountDetailsByPID before
	// our LoginEx handler runs, so the account must already exist in the DB.
	if pid != 0 {
		if _, err := db.Exec(`
			INSERT INTO nex_accounts (pid, username, nex_password)
			VALUES ($1, $2, $3)
			ON CONFLICT (pid) DO UPDATE SET nex_password = EXCLUDED.nex_password
		`, pid, fmt.Sprintf("%d", pid), sessionToken); err != nil {
			log.Printf("upsert nex_account: %v", err)
		}
	}

	if pid != 0 {
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "1005A000")
	}
	// Regional auth: if the hub can serve this console from a relay it stages the credential there
	// and we send the console to that relay's Wii U Chat auth server instead of the main's (the
	// same mechanism as WSC / MK8 / Badge Arcade). Anything else falls back to the main.
	if pid != 0 {
		if rh, rp, ok := relayAssign("wiiu-chat", pid, sessionToken, ip); ok {
			host, port = rh, rp
		}
	}
	log.Printf("nex_token for %s: PID=%d token=%s…", ip, pid, sessionToken[:8])

	tkn := nexToken{
		Host:        host,
		NexPassword: sessionToken,
		PID:         pid,
		Port:        port,
		Token:       sessionToken,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func upsertMK8Account(pid uint32, password string) {
	col := mongoDB.Collection("nexaccounts")
	_, err := col.UpdateOne(
		context.Background(),
		bson.D{{Key: "pid", Value: pid}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "pid", Value: pid},
			{Key: "password", Value: password},
		}}},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		log.Printf("mongo upsert: %v", err)
	}
}

// handleDisneyInfinityNexToken serves Disney Infinity 3.0 (101AC900). It used to go through
// handleNexToken, which is Wii U Chat's: NA consoles were sent to us-1's Wii U Chat auth server
// (106-0502). The Disney Infinity server checks passwords via account-grpc GetNEXPassword, which
// returns COALESCE(friends_nex_password, nex_password), so the token must be exactly that value.
// There is no Disney Infinity server on the regional relays: always the main.
func handleDisneyInfinityNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 {
		if checkBanned(pid) {
			log.Printf("DisneyInfinity: PID=%d is banned, proxying to Pretendo", pid)
			proxyAndCachePID(w, r)
			return
		}
	}

	var password string
	if pid != 0 {
		db.QueryRow(`SELECT COALESCE(NULLIF(friends_nex_password, ''), nex_password, '') FROM nex_accounts WHERE pid = $1`, pid).Scan(&password)
	}
	if password == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			http.Error(w, "token error", 500)
			return
		}
		password = fmt.Sprintf("%x", b)
		if pid != 0 {
			if _, err := db.Exec(`
				INSERT INTO nex_accounts (pid, username, nex_password)
				VALUES ($1, $2, $3)
				ON CONFLICT (pid) DO UPDATE SET nex_password = EXCLUDED.nex_password
			`, pid, fmt.Sprintf("%d", pid), password); err != nil {
				log.Printf("upsert nex_account: %v", err)
			}
		}
	}

	// The server's LoginEx swaps this token for the account via account-grpc
	// ExchangeNEXTokenForUserData (nex_tokens). A day, so reconnects within a session still validate.
	tb := make([]byte, 32)
	if _, err := rand.Read(tb); err != nil {
		http.Error(w, "token error", 500)
		return
	}
	token := base64.StdEncoding.EncodeToString(tb)
	if pid != 0 {
		db.Exec(`DELETE FROM nex_tokens WHERE expires_at < NOW()`)
		if _, err := db.Exec(`
			INSERT INTO nex_tokens (token, pid, game_server_id, system_type, expires_at)
			VALUES ($1, $2, '101AC900', 1, NOW() + INTERVAL '1 day')
		`, token, pid); err != nil {
			log.Printf("insert nex_token: %v", err)
		}
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "101AC900")
	}
	log.Printf("disney_infinity_token for %s: PID=%d -> %s:%d", ip, pid, host, port)

	tkn := nexToken{
		Host:        host,
		NexPassword: password,
		PID:         pid,
		Port:        port,
		Token:       token,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func handleMK8NexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 {
		if checkBanned(pid) {
			log.Printf("MK8: PID=%d is banned, proxying to Pretendo", pid)
			proxyAndCachePID(w, r)
			return
		}
	}

	// access_mode = "whitelist": only explicitly-approved PIDs reach this instance -
	// everyone else (including an unresolved pid == 0) falls through to real
	// Pretendo servers, same as a ban. See mk8_whitelist's doc comment for why.
	if strings.EqualFold(accessMode, "whitelist") && !isMK8Whitelisted(pid) {
		log.Printf("MK8: PID=%d not whitelisted, proxying to Pretendo", pid)
		proxyAndCachePID(w, r)
		return
	}

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "token error", 500)
		return
	}
	sessionToken := fmt.Sprintf("%x", b)

	if pid != 0 {
		upsertMK8Account(pid, sessionToken)
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "1010EB00")
	}
	if pid != 0 {
		if rh, rp, ok := relayAssign("mk8", pid, sessionToken, ip); ok {
			host, port = rh, rp
		}
	}
	log.Printf("mk8_token for %s: PID=%d token=%s…", ip, pid, sessionToken[:8])

	tkn := nexToken{
		Host:        host,
		NexPassword: sessionToken,
		PID:         pid,
		Port:        port,
		Token:       sessionToken,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func upsertWSCAccount(pid uint32, password string) {
	col := mongoDB.Collection("wsc_nexaccounts")
	_, err := col.UpdateOne(
		context.Background(),
		bson.D{{Key: "pid", Value: pid}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "pid", Value: pid},
			{Key: "password", Value: password},
		}}},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		log.Printf("mongo upsert wsc: %v", err)
	}
}

func handleWSCNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 {
		if checkBanned(pid) {
			log.Printf("WSC: PID=%d is banned, proxying to Pretendo", pid)
			proxyAndCachePID(w, r)
			return
		}
	}

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "token error", 500)
		return
	}
	sessionToken := fmt.Sprintf("%x", b)

	if pid != 0 {
		upsertWSCAccount(pid, sessionToken)
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "1012F100")
	}
	if pid != 0 {
		if rh, rp, ok := relayAssign("wsc", pid, sessionToken, ip); ok {
			host, port = rh, rp
		}
	}
	log.Printf("wsc_token for %s: PID=%d token=%s…", ip, pid, sessionToken[:8])

	tkn := nexToken{
		Host:        host,
		NexPassword: sessionToken,
		PID:         pid,
		Port:        port,
		Token:       sessionToken,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func upsertBadgeArcadeAccount(pid uint32, password string) {
	col := mongoDB.Collection("badge_arcade_nexaccounts")
	_, err := col.UpdateOne(
		context.Background(),
		bson.D{{Key: "pid", Value: pid}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "pid", Value: pid},
			{Key: "password", Value: password},
		}}},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		log.Printf("mongo upsert badge arcade: %v", err)
	}
}

// existingBadgeArcadeAccountPassword returns the already-stored password for
// this PID, if any. Unlike Wii U titles' nex_token flow (called fresh on every
// connection attempt), Badge Arcade's 3DS account cache can hold onto a
// nex_token response across full app relaunches - confirmed 2026-09-16 when a
// relaunch never re-hit this endpoint at all. Minting a brand-new random
// password on every call (the pattern every other handleXXXNexToken uses)
// silently invalidates whatever the console has cached the moment ANY other
// nex_token call for this PID happens for an unrelated reason, with no way for
// the console to know to refresh. Keeping the password stable per-PID once
// issued avoids that class of staleness.
func existingBadgeArcadeAccountPassword(pid uint32) (string, bool) {
	col := mongoDB.Collection("badge_arcade_nexaccounts")
	var result struct {
		Password string `bson:"password"`
	}
	err := col.FindOne(context.Background(), bson.D{{Key: "pid", Value: pid}}).Decode(&result)
	if err != nil {
		return "", false
	}
	return result.Password, true
}

func handleBadgeArcadeNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 {
		if checkBanned(pid) {
			log.Printf("BadgeArcade: PID=%d is banned, proxying to Pretendo", pid)
			proxyAndCachePID(w, r)
			return
		}
	}

	var sessionToken string
	if pid != 0 {
		if existing, ok := existingBadgeArcadeAccountPassword(pid); ok {
			sessionToken = existing
		}
	}
	if sessionToken == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			http.Error(w, "token error", 500)
			return
		}
		sessionToken = fmt.Sprintf("%x", b)
	}

	if pid != 0 {
		upsertBadgeArcadeAccount(pid, sessionToken)
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "00134600")
	}
	if pid != 0 {
		if rh, rp, ok := relayAssign("badge-arcade", pid, sessionToken, ip); ok {
			host, port = rh, rp
		}
	}
	log.Printf("badge_arcade_token for %s: PID=%d token=%s…", ip, pid, sessionToken[:8])

	tkn := nexToken{
		Host:        host,
		NexPassword: sessionToken,
		PID:         pid,
		Port:        port,
		Token:       sessionToken,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func handleFriendsNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)

	// Forward to Pretendo to obtain the stable nex_password for this PNID.
	// The Wii U Friends module caches this password across boots, so it must match
	// whatever Pretendo gave this console when the user first set up their account.
	// We rewrite host/port to point at our server but keep the original nex_password.
	upBody, upStatus, _, upErr := doUpstream(r)
	var pretendoPID uint32
	var nexPassword string
	var sessionToken string
	if upErr == nil && upStatus == http.StatusOK && len(upBody) > 0 {
		var upstream nexToken
		if xmlErr := xml.Unmarshal(upBody, &upstream); xmlErr == nil && upstream.NexPassword != "" {
			nexPassword = upstream.NexPassword
			sessionToken = upstream.Token
			pretendoPID = upstream.PID
			// Launch PRUDP friends sync in background using Pretendo's real server address.
			if upstream.Host != "" && upstream.Port != 0 {
				go fetchFriendsPRUDP(pretendoPID, nexPassword, upstream.Host, upstream.Port)
			}
			log.Printf("friends_token: got Pretendo pw for PID=%d from %s", pretendoPID, ip)
		} else {
			log.Printf("friends_token: upstream parse failed (err=%v pw=%q) for %s", xmlErr, upstream.NexPassword, ip)
		}
	} else {
		log.Printf("friends_token: upstream failed (err=%v status=%d) for %s — using fallback", upErr, upStatus, ip)
	}

	// Fallback: generate a stable local password if Pretendo is unreachable or unknown.
	if nexPassword == "" {
		b := make([]byte, 16)
		rand.Read(b)
		sessionToken = fmt.Sprintf("%x", b)
		nexPassword = sessionToken
	}
	if sessionToken == "" {
		b := make([]byte, 16)
		rand.Read(b)
		sessionToken = fmt.Sprintf("%x", b)
	}

	// Store the session token for method-2 auth validation.
	db.Exec(`INSERT INTO nex_sessions (token, ip, expires_at) VALUES ($1, $2, NOW() + INTERVAL '5 minutes')`,
		sessionToken, ip)

	// Pre-seed the PID cache so fetchRealPID avoids a redundant Pretendo round-trip.
	if pretendoPID != 0 {
		pidCache.Store(ip, pretendoPID)
	}
	pid := fetchRealPID(r)
	if pid == 0 {
		pid = pretendoPID
	}
	if pid == 0 {
		db.QueryRow(`SELECT pid FROM nex_sessions WHERE ip = $1 AND pid IS NOT NULL ORDER BY expires_at DESC LIMIT 1`, ip).Scan(&pid)
	}

	if pid != 0 {
		pidCache.Store(ip, pid)
		if hash := authHash(r); hash != "" {
			storePIDInDB(hash, pid)
		}
		// Always update the password with whatever Pretendo says (it's stable on their side).
		// For the fallback case, use COALESCE so we don't overwrite an existing local password.
		var coalesceNexPw string
		if nexPassword != sessionToken {
			// Pretendo password: always authoritative, always write it.
			coalesceNexPw = nexPassword
		} else {
			// Fallback: only write if no existing password.
			var existing string
			db.QueryRow(`SELECT friends_nex_password FROM nex_accounts WHERE pid = $1 AND friends_nex_password IS NOT NULL`, pid).Scan(&existing)
			if existing != "" {
				nexPassword = existing
			}
			coalesceNexPw = nexPassword
		}
		if _, err := db.Exec(`
			INSERT INTO nex_accounts (pid, username, nex_password, friends_nex_password)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (pid) DO UPDATE SET
				nex_password = EXCLUDED.nex_password,
				friends_nex_password = EXCLUDED.friends_nex_password
		`, pid, fmt.Sprintf("%d", pid), sessionToken, coalesceNexPw); err != nil {
			log.Printf("upsert friends nex_account: %v", err)
		}
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "00003200")
		go fetchAndStoreFriends(pid, r.Header)
	}

	pwPreview := nexPassword
	if len(pwPreview) > 8 {
		pwPreview = pwPreview[:8] + "…"
	}
	log.Printf("friends_token for %s: PID=%d token=%s… nexpw=%s", ip, pid, sessionToken[:8], pwPreview)

	tkn := nexToken{
		Host:        host,
		NexPassword: nexPassword,
		PID:         pid,
		Port:        port,
		Token:       sessionToken,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func handleABSWNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 {
		if checkBanned(pid) {
			log.Printf("ABSW: PID=%d is banned, proxying to Pretendo", pid)
			proxyAndCachePID(w, r)
			return
		}
	}

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "token error", 500)
		return
	}
	sessionToken := fmt.Sprintf("%x", b)

	if _, err := db.Exec(`
		INSERT INTO nex_sessions (token, ip, expires_at)
		VALUES ($1, $2, NOW() + INTERVAL '5 minutes')
	`, sessionToken, ip); err != nil {
		log.Printf("insert absw session: %v", err)
		http.Error(w, "db error", 500)
		return
	}

	if pid == 0 {
		db.QueryRow(`
			SELECT pid FROM nex_sessions
			WHERE ip = $1 AND pid IS NOT NULL
			ORDER BY expires_at DESC LIMIT 1
		`, ip).Scan(&pid)
	}

	if pid != 0 {
		pidCache.Store(ip, pid)
		if hash := authHash(r); hash != "" {
			storePIDInDB(hash, pid)
		}
		if _, err := db.Exec(`
			INSERT INTO nex_accounts (pid, username, nex_password)
			VALUES ($1, $2, $3)
			ON CONFLICT (pid) DO UPDATE SET nex_password = EXCLUDED.nex_password
		`, pid, fmt.Sprintf("%d", pid), sessionToken); err != nil {
			log.Printf("upsert absw nex_account: %v", err)
		}
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "10145E00")
	}
	log.Printf("absw_token for %s: PID=%d token=%s…", ip, pid, sessionToken[:8])

	tkn := nexToken{
		Host:        host,
		NexPassword: sessionToken,
		PID:         pid,
		Port:        port,
		Token:       sessionToken,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

func upsertMinecraftAccount(pretendoPID uint32, token string) {
	col := wscMongoDB.Collection("minecraft_nexaccounts")
	username := fmt.Sprintf("%d", pretendoPID)
	_, err := col.UpdateOne(
		context.Background(),
		bson.D{{Key: "username", Value: username}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "username", Value: username},
			{Key: "pid", Value: int32(pretendoPID)},
			{Key: "nex_password", Value: token},
		}}},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		log.Printf("upsert minecraft account: %v", err)
	}
}

// handleMinecraftNexToken serves the real PretendoNetwork/minecraft-wiiu server (now in
// place of our old custom one). Like handleDisneyInfinityNexToken, its LoginEx validates the
// account's password via account-grpc GetNEXPassword (nex_accounts) and the NEX token itself
// via account-grpc ExchangeNEXTokenForUserData (nex_tokens, game_server_id must match the
// server's ConfigurePNValidation("101D9D00")) - the old Mongo-only token issued below never
// populated either Postgres table, so LoginEx always failed with "unknown or expired NEX token".
func handleMinecraftNexToken(w http.ResponseWriter, r *http.Request, host string, port uint16, accessMode string) {
	ip := realIP(r)
	pid := fetchRealPID(r)

	if pid != 0 && checkBanned(pid) {
		log.Printf("Minecraft: PID=%d is banned, proxying to Pretendo", pid)
		proxyAndCachePID(w, r)
		return
	}

	var password string
	if pid != 0 {
		db.QueryRow(`SELECT COALESCE(NULLIF(friends_nex_password, ''), nex_password, '') FROM nex_accounts WHERE pid = $1`, pid).Scan(&password)
	}
	if password == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			http.Error(w, "token error", 500)
			return
		}
		password = fmt.Sprintf("%x", b)
		if pid != 0 {
			if _, err := db.Exec(`
				INSERT INTO nex_accounts (pid, username, nex_password)
				VALUES ($1, $2, $3)
				ON CONFLICT (pid) DO UPDATE SET nex_password = EXCLUDED.nex_password
			`, pid, fmt.Sprintf("%d", pid), password); err != nil {
				log.Printf("upsert nex_account: %v", err)
			}
		}
	}
	token := password

	if pid != 0 {
		upsertMinecraftAccount(pid, token)
		db.Exec(`DELETE FROM nex_tokens WHERE expires_at < NOW()`)
		if _, err := db.Exec(`
			INSERT INTO nex_tokens (token, pid, game_server_id, system_type, expires_at)
			VALUES ($1, $2, '101D9D00', 1, NOW() + INTERVAL '1 day')
		`, token, pid); err != nil {
			log.Printf("insert nex_token: %v", err)
		}
		db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, pid, "101D9D00")
	}
	log.Printf("mc_token for %s: PID=%d token=%s…", ip, pid, token[:8])

	tkn := nexToken{
		Host:        host,
		NexPassword: token,
		PID:         pid,
		Port:        port,
		Token:       token,
	}
	body, err := xml.MarshalIndent(tkn, "", "  ")
	if err != nil {
		http.Error(w, "encode error", 500)
		return
	}
	body = append([]byte(xml.Header), body...)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// proxyAndCachePID forwards any non-WiiU-Chat nex_token request to Pretendo and
// caches the returned PID so handleNexToken can use it for the same client IP.
func proxyAndCachePID(w http.ResponseWriter, r *http.Request) {
	body, statusCode, headers, err := doUpstream(r)
	if err == nil && statusCode == http.StatusOK && len(body) > 0 {
		var tkn nexToken
		if xmlErr := xml.Unmarshal(body, &tkn); xmlErr == nil && tkn.PID != 0 {
			ip := realIP(r)
			pidCache.Store(ip, tkn.PID)
			if hash := authHash(r); hash != "" {
				storePIDInDB(hash, tkn.PID)
			}
			gameID := r.URL.Query().Get("game_server_id")
			log.Printf("cached PID=%d for %s (game %s)", tkn.PID, ip, gameID)
			db.Exec(`INSERT INTO relay_requests (pid, game_server_id) VALUES ($1, $2)`, tkn.PID, gameID)
		}
	}
	if err != nil {
		log.Printf("upstream error: %v", err)
		http.Error(w, "upstream error", 502)
		return
	}
	writeResponse(w, statusCode, headers, body)
}

func authHash(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return ""
	}
	h := sha256.Sum256([]byte(auth))
	return hex.EncodeToString(h[:])
}

func lookupPIDFromDB(hash string) uint32 {
	var pid uint32
	db.QueryRow(`SELECT pid FROM pid_cache WHERE auth_hash = $1`, hash).Scan(&pid)
	return pid
}

func storePIDInDB(hash string, pid uint32) {
	db.Exec(`INSERT INTO pid_cache (auth_hash, pid)
	         VALUES ($1, $2)
	         ON CONFLICT (auth_hash) DO UPDATE SET pid = EXCLUDED.pid, cached_at = NOW()`,
		hash, pid)
}

// storeIPPID persists an IP -> PID resolution so a service restart (which wipes
// the in-memory pidCache) doesn't strand a ninja/badge-arcade session that has
// no other way to re-resolve its PID. See fetchRealPID's doc comment.
func storeIPPID(ip string, pid uint32) {
	db.Exec(`INSERT INTO ip_pid_cache (ip, pid)
	         VALUES ($1, $2)
	         ON CONFLICT (ip) DO UPDATE SET pid = EXCLUDED.pid, cached_at = NOW()`,
		ip, pid)
}

func storeMiiName(pid uint32, name string) {
	if name == "" {
		return
	}
	db.Exec(`INSERT INTO mii_names (pid, mii_name)
	         VALUES ($1, $2)
	         ON CONFLICT (pid) DO UPDATE SET mii_name = EXCLUDED.mii_name`,
		pid, name)
	invalidateLookupCache(pid)
}

var (
	s3Endpoint  = os.Getenv("S3_ENDPOINT")
	s3AccessKey = os.Getenv("S3_ACCESS_KEY")
	s3SecretKey = os.Getenv("S3_SECRET_KEY")
	s3Bucket    = os.Getenv("S3_BUCKET")
	s3Region    = os.Getenv("S3_REGION")
)

var miiExpressions = map[string]string{
	"normal_face.png":         "normal",
	"smile_open_mouth.png":    "smile",
	"wink_left.png":           "wink_left",
	"surprise_open_mouth.png": "surprise_open_mouth",
	"frustrated.png":          "frustrated",
	"sorrow.png":              "sorrow",
}

// revivetendoDataBucket holds generic, non-Wii-U-account-specific project
// data - starting with 3DS Mii renders (see uploadDsMiiImages). Deliberately
// separate from s3Bucket (olv-data, the Wii U account/Mii bucket): even
// though a PID can only ever belong to one real account (Swapdoodle's NEX
// auth requires proving that account's real password - see
// extractMiiFromSwapdoodleNote's neighbors), a 3DS account and a Wii U
// account are still two independent registrations that can each hold any
// PID value (confirmed live: the user's own 3DS PID and Wii U PID are two
// different numbers - see user_identity memory). Writing 3DS-derived images
// into the same bucket/key scheme as Wii U's relies on that never
// coinciding by chance across two unrelated real accounts; a dedicated
// bucket removes that dependency entirely instead of trusting it.
const revivetendoDataBucket = "revivetendo-data"

var revivetendoBucketOnce sync.Once

// ensureBucketExists is idempotent - MakeBucket on a bucket that's already
// there returns a "you already own this" error on every S3-compatible
// provider, so that specific failure is expected and silently ignored.
func ensureBucketExists(s3c *minio.Client, bucket string) {
	exists, err := s3c.BucketExists(context.Background(), bucket)
	if err == nil && exists {
		return
	}
	if err := s3c.MakeBucket(context.Background(), bucket, minio.MakeBucketOptions{Region: s3Region}); err != nil {
		log.Printf("ensureBucketExists: MakeBucket %s: %v", bucket, err)
	} else {
		log.Printf("ensureBucketExists: created bucket %s", bucket)
	}
}

// uploadMiiImages renders each expression in miiExpressions from the user's raw
// FFLStoreData and uploads them to S3. Pretendo's own CDN only ever serves a single
// static "standard" face render (no per-expression endpoint exists there), so all
// expressions are rendered via mii-unsecure.ariankordi.net — the same public render
// backend the Discord /mii command uses — passing the expression names as its
// `expression` query param (confirmed against its own render form: values like
// smile_open_mouth/wink_left/surprise_open_mouth/frustrated/sorrow match exactly).
// Skips if the images are already present in S3 to avoid redundant re-rendering.
func uploadMiiImages(pid uint32, miiDataB64 string) {
	renderAndUploadMii(pid, miiDataB64, s3Bucket)
}

// uploadDsMiiImages is uploadMiiImages' 3DS counterpart - same render
// pipeline, but targets revivetendoDataBucket instead of the Wii U account
// bucket. See revivetendoDataBucket's doc comment for why they're kept
// separate.
func uploadDsMiiImages(pid uint32, miiDataB64 string) {
	if s3Endpoint != "" && s3AccessKey != "" {
		if s3c, err := minio.New(s3Endpoint, &minio.Options{
			Creds: credentials.NewStaticV4(s3AccessKey, s3SecretKey, ""), Region: s3Region, Secure: true,
		}); err == nil {
			revivetendoBucketOnce.Do(func() { ensureBucketExists(s3c, revivetendoDataBucket) })
		}
	}
	renderAndUploadMii(pid, miiDataB64, revivetendoDataBucket)
}

func renderAndUploadMii(pid uint32, miiDataB64 string, bucket string) {
	if s3Endpoint == "" || s3AccessKey == "" || miiDataB64 == "" {
		return
	}
	s3c, err := minio.New(s3Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(s3AccessKey, s3SecretKey, ""),
		Region: s3Region,
		Secure: true,
	})
	if err != nil {
		log.Printf("renderAndUploadMii: s3 init: %v", err)
		return
	}
	checkKey := fmt.Sprintf("mii/%d/normal_face.png", pid)
	if info, statErr := s3c.StatObject(context.Background(), bucket, checkKey, minio.StatObjectOptions{}); statErr == nil {
		if time.Since(info.LastModified) < 3*24*time.Hour {
			return // already uploaded and fresh
		}
	}

	miiBytes, err := base64.StdEncoding.DecodeString(miiDataB64)
	if err != nil {
		log.Printf("renderAndUploadMii: decode mii data pid=%d: %v", pid, err)
		return
	}
	renderDataParam := base64.RawURLEncoding.EncodeToString(miiBytes)

	for filename, expression := range miiExpressions {
		renderURL := fmt.Sprintf(
			"https://mii-unsecure.ariankordi.net/miis/image.png?data=%s&width=128&type=face&expression=%s&api_id=1",
			renderDataParam, expression,
		)
		resp, err := http.Get(renderURL)
		if err != nil {
			log.Printf("renderAndUploadMii: render fetch pid=%d expression=%s: %v", pid, expression, err)
			continue
		}
		if resp.StatusCode != 200 {
			log.Printf("renderAndUploadMii: render fetch pid=%d expression=%s status=%d", pid, expression, resp.StatusCode)
			resp.Body.Close()
			continue
		}
		pngData, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			log.Printf("renderAndUploadMii: read render pid=%d expression=%s: %v", pid, expression, readErr)
			continue
		}

		key := fmt.Sprintf("mii/%d/%s", pid, filename)
		_, err = s3c.PutObject(
			context.Background(), bucket, key,
			bytes.NewReader(pngData), int64(len(pngData)),
			minio.PutObjectOptions{
				ContentType:  "image/png",
				UserMetadata: map[string]string{"x-amz-acl": "public-read"},
			},
		)
		if err != nil {
			log.Printf("renderAndUploadMii: s3 put %s/%s: %v", bucket, key, err)
		} else {
			log.Printf("renderAndUploadMii: uploaded %s/%s for PID %d", bucket, key, pid)
		}
	}
}

// errNotLZ10 is the specific, EXPECTED case - this data's type byte isn't
// 0x10 at all, meaning it was never LZ10 to begin with. Distinct from a
// genuine parse failure partway through an actual LZ10 stream (truncated/
// corrupt input below), which would indicate a real bug. Confirmed live
// 2026-08-28: a real minority of Swapdoodle notes (including one of the
// user's own, data_id 38) have first bytes (0x30/0x66/0x60/0xa6/... -
// scattered across the byte range, no pattern) that are neither LZ10 nor
// the standard-Nintendo RLE type (0x30) - both hypotheses tested and
// falsified against real captures (RLE's declared size came out to 9MB
// from an 18KB input; the content shows maximum byte-value entropy in the
// first 4KB, characteristic of real encryption, not compression). Some of
// these are even byte-for-byte identical across unrelated data_ids/days
// (same object appearing under 7 different notes), suggesting a fixed
// default/placeholder asset rather than unique note content. No further
// investigation without the real 3DS BOSS AES key (keyslot 0x38, not
// obtainable in this environment - see
// project_swapdoodle_note_format_moderation memory). Callers use this
// sentinel to skip these quietly instead of logging them as errors.
var errNotLZ10 = errors.New("not LZ10")

// lz10Decompress implements Nintendo's standard LZ10 compression (the GBA/DS/
// 3DS LZSS variant used across many first-party formats): a 4-byte header
// (type byte 0x10, then a 3-byte little-endian decompressed size), followed
// by 1-byte flag groups where each bit selects a literal byte (0) or a
// back-reference (1, encoded as 2 bytes: high nibble of the first byte is
// length-3, the rest is displacement-1). Confirmed 2026-08-28 by decompressing
// a real captured Swapdoodle note object byte-for-byte (see
// extractMiiFromSwapdoodleNote's doc comment) - not used anywhere else yet.
func lz10Decompress(data []byte) ([]byte, error) {
	if len(data) < 4 || data[0] != 0x10 {
		return nil, errNotLZ10
	}
	size := int(data[1]) | int(data[2])<<8 | int(data[3])<<16
	out := make([]byte, 0, size)
	pos := 4
	for len(out) < size {
		if pos >= len(data) {
			return nil, fmt.Errorf("lz10: truncated input")
		}
		flags := data[pos]
		pos++
		for bit := 7; bit >= 0 && len(out) < size; bit-- {
			if (flags>>uint(bit))&1 == 1 {
				if pos+1 >= len(data) {
					return nil, fmt.Errorf("lz10: truncated back-reference")
				}
				b1, b2 := data[pos], data[pos+1]
				pos += 2
				length := int(b1>>4) + 3
				disp := (int(b1&0x0F)<<8 | int(b2)) + 1
				start := len(out) - disp
				if start < 0 {
					return nil, fmt.Errorf("lz10: invalid back-reference")
				}
				for i := 0; i < length; i++ {
					out = append(out, out[start+i])
				}
			} else {
				if pos >= len(data) {
					return nil, fmt.Errorf("lz10: truncated literal")
				}
				out = append(out, data[pos])
				pos++
			}
		}
	}
	return out, nil
}

// parseBPK1Blocks parses Swapdoodle's BPK1 container format (documented on
// 3dbrew's Swapdoodle page, credited to community researchers Miles and
// MrNbaYoh) - a 0x40-byte header (magic "BPK1", block count, then fields not
// needed here) followed by one 0x14-byte entry per block (4-byte data
// offset, 4-byte size, 4-byte checksum, 8-byte NUL-padded name), then the
// blocks' own data. Confirmed live 2026-08-28 against a real captured note:
// every block's offset+size exactly matches the next block's start, ending
// exactly at EOF - real block names found: SHEET1, COLSLT1, THUMB2 (a real
// JPEG thumbnail), STATIN1, COMMON1, MIISTD1 (the sender's Mii), DSTINF1,
// RCVINF1.
// parseBPK1Blocks returns []byte per block NAME, in block-table order - a
// slice, not a single value, because block names repeat for multi-page
// notes (confirmed live 2026-08-28: a real 4-page note has 4 SHEET1 + 4
// THUMB2 blocks, one pair per page). A plain map[string][]byte would
// silently keep only the last page and drop the rest.
func parseBPK1Blocks(data []byte) (map[string][][]byte, error) {
	if len(data) < 0x40 || string(data[0:4]) != "BPK1" {
		return nil, fmt.Errorf("not a BPK1 structure")
	}
	numBlocks := binary.LittleEndian.Uint32(data[4:8])
	blocks := make(map[string][][]byte, numBlocks)
	off := 0x40
	for i := uint32(0); i < numBlocks; i++ {
		if off+0x14 > len(data) {
			return nil, fmt.Errorf("bpk1: truncated block table")
		}
		dataOffset := binary.LittleEndian.Uint32(data[off : off+4])
		blockSize := binary.LittleEndian.Uint32(data[off+4 : off+8])
		name := strings.TrimRight(string(data[off+0xC:off+0x14]), "\x00")
		if uint64(dataOffset)+uint64(blockSize) > uint64(len(data)) {
			return nil, fmt.Errorf("bpk1: block %q out of range", name)
		}
		blocks[name] = append(blocks[name], data[dataOffset:dataOffset+blockSize])
		off += 0x14
	}
	return blocks, nil
}

// decodeSwapdoodleNote is the shared LZ10-decompress + BPK1-parse preamble
// for every extractXFromSwapdoodleNote function below. Quietly skips (no
// log) notes that are errNotLZ10 - a real, expected minority of notes are
// encrypted with a scheme we don't have the key for, not a bug (see
// errNotLZ10's doc comment) - but still logs anything else, since a parse
// failure partway through an actual LZ10/BPK1 stream (truncated input,
// checksum-range errors, etc.) would indicate a genuine problem worth
// noticing.
func decodeSwapdoodleNote(noteBytes []byte, caller string) (map[string][][]byte, bool) {
	decompressed, err := lz10Decompress(noteBytes)
	if err != nil {
		if !errors.Is(err, errNotLZ10) {
			log.Printf("%s: lz10: %v", caller, err)
		}
		return nil, false
	}
	blocks, err := parseBPK1Blocks(decompressed)
	if err != nil {
		log.Printf("%s: bpk1: %v", caller, err)
		return nil, false
	}
	return blocks, true
}

// extractMiiFromSwapdoodleNote decodes a real Swapdoodle note object
// (LZ10-compressed BPK1 container - see lz10Decompress/parseBPK1Blocks) and
// returns its MIISTD1 block, the sender's embedded Mii. Confirmed live
// 2026-08-28 against a real captured note by finding the sender's own PNID
// name UTF-16LE-encoded inside the extracted bytes.
func extractMiiFromSwapdoodleNote(noteBytes []byte) (miiData []byte, ok bool) {
	blocks, ok := decodeSwapdoodleNote(noteBytes, "extractMiiFromSwapdoodleNote")
	if !ok {
		return nil, false
	}
	miiPages, found := blocks["MIISTD1"]
	if !found || len(miiPages) == 0 || len(miiPages[0]) == 0 {
		return nil, false
	}
	// MIISTD1 is sender-level, not per-page - always exactly one block even
	// on multi-page notes (unlike SHEET1/THUMB2). It's 128 bytes, but the
	// real Mii structure (the same shape the mii-unsecure.ariankordi.net
	// renderer already used elsewhere in this file expects, which rejects
	// anything over 96 bytes with "data length should be between 46-96
	// bytes") is only the first 96 - the trailing 32 are padding. Confirmed
	// live 2026-08-28: the first 96 bytes render a real PNG (200, valid
	// image); every other 96-byte slice tried (offsets 16, 32) 500s.
	mii := miiPages[0]
	if len(mii) > 96 {
		mii = mii[:96]
	}
	return mii, true
}

// extractThumbnailsFromSwapdoodleNote decodes a real Swapdoodle note object
// and returns every page's THUMB2 block (each one a genuine, standalone
// JPEG - confirmed live 2026-08-28 via real file magic + a Nintendo 3DS
// Exif tag) in page order. A single-page note returns a 1-element slice.
func extractThumbnailsFromSwapdoodleNote(noteBytes []byte) (thumbnails [][]byte, ok bool) {
	blocks, ok := decodeSwapdoodleNote(noteBytes, "extractThumbnailsFromSwapdoodleNote")
	if !ok {
		return nil, false
	}
	thumbs, found := blocks["THUMB2"]
	if !found || len(thumbs) == 0 {
		return nil, false
	}
	return thumbs, true
}

// extractRecipientsFromSwapdoodleNote decodes DSTINF1 - sender-level, not
// per-page, like MIISTD1 - into the note's real recipient PID list:
// [count: 4-byte LE][count x 4-byte LE recipient PID]. Confirmed live
// 2026-08-28 by decoding embedded PIDs from several real captures and
// matching them exactly against known real accounts from this session
// (including the user's own Azahar test PID). This is the note's own
// authoritative recipient list - independent of, and a broadcast note may
// list more recipients than, datastore.notifications' rows (which only
// exist per-recipient once that recipient's own client has interacted).
func extractRecipientsFromSwapdoodleNote(noteBytes []byte) (recipientPIDs []uint32, ok bool) {
	blocks, ok := decodeSwapdoodleNote(noteBytes, "extractRecipientsFromSwapdoodleNote")
	if !ok {
		return nil, false
	}
	dstPages, found := blocks["DSTINF1"]
	if !found || len(dstPages) == 0 {
		return nil, false
	}
	dst := dstPages[0]
	if len(dst) < 4 {
		return nil, false
	}
	count := binary.LittleEndian.Uint32(dst[0:4])
	needed := 4 + int(count)*4
	if needed > len(dst) {
		return nil, false
	}
	recipientPIDs = make([]uint32, count)
	for i := uint32(0); i < count; i++ {
		recipientPIDs[i] = binary.LittleEndian.Uint32(dst[4+i*4 : 8+i*4])
	}
	return recipientPIDs, true
}

// fetchSwapdoodleNoteBytes downloads a note object straight from
// swapdoodle-data by data_id, using the deterministic key shape confirmed
// live across every real capture (ds/objects/%020d_%010d.bin, version
// always 1 in every sample seen).
func fetchSwapdoodleNoteBytes(dataID int64) ([]byte, error) {
	client, err := swapdoodleS3()
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("ds/objects/%020d_%010d.bin", dataID, 1)
	obj, err := client.GetObject(context.Background(), "swapdoodle-data", key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	return io.ReadAll(obj)
}

// handleInternalSwapdoodleNoteDetail returns per-page stroke-point counts
// (SHEET1's field1, confirmed live to equal (blockSize-64)/4 across every
// real sample checked) for relay-admin's "more info" panel - not the
// stroke geometry itself (still not decoded, see
// project_swapdoodle_note_format_moderation memory), just how much was
// drawn on each page.
func handleInternalSwapdoodleNoteDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	dataID, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/internal/swapdoodle-note-detail/"), 10, 64)
	if err != nil {
		http.Error(w, `{"error":"invalid data_id"}`, 400)
		return
	}
	noteBytes, err := fetchSwapdoodleNoteBytes(dataID)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), 502)
		return
	}
	decompressed, err := lz10Decompress(noteBytes)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), 500)
		return
	}
	blocks, err := parseBPK1Blocks(decompressed)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), 500)
		return
	}
	sheets := blocks["SHEET1"]
	pointCounts := make([]int, len(sheets))
	for i, sheet := range sheets {
		if len(sheet) >= 8 {
			pointCounts[i] = int(binary.LittleEndian.Uint32(sheet[4:8]))
		}
	}
	pageCount := len(blocks["THUMB2"])
	pointCountsJSON, _ := json.Marshal(pointCounts)
	recipients, _ := extractRecipientsFromSwapdoodleNote(noteBytes)
	recipientsJSON, _ := json.Marshal(recipients)
	fmt.Fprintf(w, `{"page_count":%d,"points_per_page":%s,"total_size":%d,"recipient_pids":%s}`,
		pageCount, pointCountsJSON, len(noteBytes), recipientsJSON)
}

// handleInternalSwapdoodleThumbnail serves one page's real THUMB2 JPEG
// (path shape /internal/swapdoodle-thumbnail/{data_id}/{page}).
func handleInternalSwapdoodleThumbnail(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/internal/swapdoodle-thumbnail/"), "/")
	if len(parts) != 2 {
		http.Error(w, "expected /internal/swapdoodle-thumbnail/{data_id}/{page}", 400)
		return
	}
	dataID, err1 := strconv.ParseInt(parts[0], 10, 64)
	page, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || page < 0 {
		http.Error(w, "invalid data_id/page", 400)
		return
	}
	noteBytes, err := fetchSwapdoodleNoteBytes(dataID)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	thumbs, ok := extractThumbnailsFromSwapdoodleNote(noteBytes)
	if !ok || page >= len(thumbs) {
		http.Error(w, "thumbnail not available", 404)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(thumbs[page])
}

// cacheDsMii is ds_devices' write path - the 3DS-PID-keyed equivalent of
// wii_devices for Mii caching, since Swapdoodle's own NASC/locator auth flow
// never touches the Wii-U-shaped code that populates wii_devices (see
// ds_devices' schema comment in main()). Stores the raw bytes AND pushes
// them through the same render pipeline as uploadMiiImages, but into the
// dedicated revivetendoDataBucket (mii/{pid}/normal_face.png etc. there,
// not in the Wii U account bucket) - see revivetendoDataBucket's doc
// comment for why. relay-admin's Swapdoodle notes page template must point
// at this bucket for sender/recipient avatars, not the Wii U one.
func cacheDsMii(pid int64, rawMiiData []byte) {
	if db == nil || len(rawMiiData) == 0 {
		return
	}
	if _, err := db.Exec(`
		INSERT INTO ds_devices (pid, mii_data, mii_rendered_at, updated_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (pid) DO UPDATE SET mii_data = EXCLUDED.mii_data, mii_rendered_at = NOW(), updated_at = NOW()`,
		pid, rawMiiData); err != nil {
		log.Printf("cacheDsMii: db upsert pid=%d: %v", pid, err)
		return
	}
	uploadDsMiiImages(uint32(pid), base64.StdEncoding.EncodeToString(rawMiiData))
}

// backfillDsMiiImages scans Swapdoodle's own note objects for owner PIDs
// that ds_devices hasn't cached yet, fetches one of their notes from S3
// (any note works - MIISTD1 is the sender's own Mii, identical across every
// note they've sent, not per-note content), and extracts+caches it via
// extractMiiFromSwapdoodleNote/cacheDsMii. Run once at startup (see
// go backfillDsMiiImages() in main()), same pattern as initMiiImages.
func backfillDsMiiImages() {
	if swapdoodleDB == nil || db == nil {
		return
	}
	rows, err := swapdoodleDB.Query(`
		SELECT DISTINCT o.owner, o.data_id
		FROM datastore.objects o
		WHERE o.owner IS NOT NULL AND o.data_id != 0
		ORDER BY o.owner`)
	if err != nil {
		log.Printf("backfillDsMiiImages: query: %v", err)
		return
	}
	defer rows.Close()

	client, err := swapdoodleS3()
	if err != nil {
		log.Printf("backfillDsMiiImages: s3 init: %v", err)
		return
	}

	for rows.Next() {
		var pid, dataID int64
		if err := rows.Scan(&pid, &dataID); err != nil {
			continue
		}
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ds_devices WHERE pid = $1)`, pid).Scan(&exists); err == nil && exists {
			continue
		}
		key := fmt.Sprintf("ds/objects/%020d_%010d.bin", dataID, 1)
		obj, err := client.GetObject(context.Background(), "swapdoodle-data", key, minio.GetObjectOptions{})
		if err != nil {
			continue
		}
		noteBytes, err := io.ReadAll(obj)
		obj.Close()
		if err != nil {
			continue
		}
		if miiData, ok := extractMiiFromSwapdoodleNote(noteBytes); ok {
			cacheDsMii(pid, miiData)
		}
	}
}

// fetchRealPID returns the Pretendo PID for the requesting client.
// Check order: in-memory cache → DB (keyed by auth token hash) → Pretendo pivot.
// MK8 (1010EB00) is intentionally excluded from the pivot list so it can be
// redirected to our own server without being consumed here.
func realIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		return r.RemoteAddr
	}
	return ip
}

func fetchRealPID(r *http.Request) uint32 {
	ip := realIP(r)

	if v, ok := pidCache.Load(ip); ok {
		pid := v.(uint32)
		log.Printf("fetchRealPID: memory cache hit PID=%d for %s", pid, ip)
		return pid
	}

	// Ninja/badge-arcade shop calls carry no header authHash or the upstream
	// nex_token/profile fallbacks below can use (X-Nintendo-Servicetoken isn't
	// Authorization, and Pretendo's real API doesn't recognize it) - the ONLY way
	// they ever resolve a PID is inheriting an in-memory hit from an earlier,
	// differently-authenticated request on the same IP. That memory is wiped on
	// every restart, silently breaking coin tracking for whoever's mid-session at
	// the time (confirmed 2026-09-24: it fell back to the default balance and
	// stopped debiting real coins, with no error visible on either end). This
	// persisted twin survives restarts.
	var dbPID uint32
	if err := db.QueryRow(`SELECT pid FROM ip_pid_cache WHERE ip = $1`, ip).Scan(&dbPID); err == nil && dbPID != 0 {
		pidCache.Store(ip, dbPID)
		log.Printf("fetchRealPID: persisted ip cache hit PID=%d for %s", dbPID, ip)
		return dbPID
	}

	hash := authHash(r)
	if hash != "" {
		if pid := lookupPIDFromDB(hash); pid != 0 {
			pidCache.Store(ip, pid)
			storeIPPID(ip, pid)
			log.Printf("fetchRealPID: db cache hit PID=%d for %s", pid, ip)
			return pid
		}
	}

	for _, gameID := range []string{"1018DB00", "10176A00"} {
		uri := "/v1/api/provider/nex_token/@me?game_server_id=" + gameID
		synth, _ := http.NewRequest("GET", uri, nil)
		synth.RequestURI = uri
		synth.Header = r.Header.Clone()

		body, statusCode, _, err := doUpstream(synth)
		if err != nil || statusCode != http.StatusOK || len(body) == 0 {
			continue
		}
		var tkn nexToken
		if err := xml.Unmarshal(body, &tkn); err != nil || tkn.PID == 0 {
			continue
		}
		pidCache.Store(ip, tkn.PID)
		storeIPPID(ip, tkn.PID)
		if hash != "" {
			storePIDInDB(hash, tkn.PID)
		}
		log.Printf("fetchRealPID: PID=%d via game %s (stored in db)", tkn.PID, gameID)
		return tkn.PID
	}

	// Fallback: directly fetch the profile using the Wii U's auth credentials
	profReq, _ := http.NewRequest("GET", "/v1/api/people/@me/profile", nil)
	profReq.RequestURI = "/v1/api/people/@me/profile"
	profReq.Header = r.Header.Clone()
	body, statusCode, _, err := doUpstream(profReq)
	if err == nil && statusCode == http.StatusOK {
		var p profilePerson
		if xml.Unmarshal(body, &p) == nil && p.PID != 0 {
			pidCache.Store(ip, p.PID)
			storeIPPID(ip, p.PID)
			if hash != "" {
				storePIDInDB(hash, p.PID)
				storeMiiName(p.PID, p.Mii.Name)
				go uploadMiiImages(p.PID, p.Mii.Data)
			}
			log.Printf("fetchRealPID: PID=%d via profile fetch (stored)", p.PID)
			return p.PID
		}
	}

	log.Printf("fetchRealPID: could not determine PID for %s", ip)
	return 0
}

func proxy(w http.ResponseWriter, r *http.Request, body []byte) {
	b, statusCode, headers, err := doUpstream(r)
	if err != nil {
		log.Printf("upstream error: %v", err)
		http.Error(w, "upstream error", 502)
		return
	}
	log.Printf("upstream %d (%d bytes)", statusCode, len(b))
	if statusCode != http.StatusOK {
		// 2026-09-22: this used to log the raw body unconditionally, which for a non-text
		// response (seen for real: a 403 with a compressed/binary body, presumably a scanner
		// hitting some odd path and getting a WAF/challenge response back through this same
		// fallback, not Pretendo itself) put a NUL byte into the log file. That's harmless to
		// the file itself, but it makes tools that treat the presence of any NUL as "this is a
		// binary file" (e.g. grep -I, which the wrapped `grep` in this shell uses) skip the
		// whole file silently. Keep the diagnostic value for the common case (Pretendo's real
		// error bodies are JSON/XML) but don't dump raw bytes when it isn't text.
		if utf8.Valid(b) && !bytes.ContainsRune(b, 0) {
			log.Printf("upstream body: %s", b)
		} else {
			log.Printf("upstream body: %d bytes, not valid text - not logging raw", len(b))
		}
	}
	if body != nil {
		b = body
	}
	writeResponse(w, statusCode, headers, b)
}

// wiiUTLSConfig mimics the Wii U TLS fingerprint so Cloudflare accepts the connection.
var wiiUTLSConfig = &tls.Config{
	MinVersion: tls.VersionTLS10,
	MaxVersion: tls.VersionTLS11,
	CipherSuites: []uint16{
		tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
		tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA,
		tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		tls.TLS_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_RSA_WITH_RC4_128_SHA,
	},
	NextProtos: []string{"http/1.1"},
}

// threeDSTLSConfig mimics a real 3DS's TLS fingerprint, captured from an actual
// console's ClientHello (empty SNI, versions=[TLS1.1,TLS1.0], ciphers=[57 53 51
// 47 22 10 5 4] - i.e. RSA/DHE-RSA key exchange only, no ECDHE at all, unlike
// wiiUTLSConfig). Go's crypto/tls has no DHE (non-ephemeral-EC) cipher suites,
// so only the plain-RSA subset of that list is reproducible here, but that's
// still meaningfully different from wiiUTLSConfig's ECDHE-heavy profile.
// Used for doUpstream calls whose original request came from a 3DS, not a Wii
// U - proxying through with the wrong platform's fingerprint means Pretendo's
// real server sees a 3DS-shaped HTTP request arrive over a Wii-U-shaped TLS
// handshake, a combination a real direct 3DS connection would never produce,
// which is suspected to cause the intermittent 022-2932 login failures.
var threeDSTLSConfig = &tls.Config{
	MinVersion: tls.VersionTLS10,
	MaxVersion: tls.VersionTLS11,
	CipherSuites: []uint16{
		tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
		tls.TLS_RSA_WITH_RC4_128_SHA,
	},
	NextProtos: []string{"http/1.1"},
}

// realConsoleDeviceModels: genuine Nintendo hardware model codes sent in
// X-Nintendo-Device-Model (CTR=old 3DS, SPR=3DS XL, KTR=New 3DS, FTR=New 3DS
// XL, WUP=Wii U). Confirmed via a real captured request/response comparison
// (see feedback_azahar_device_model memory) that Azahar sends "RED" here -
// not a real Nintendo code - and that this exact request/response pair
// deterministically succeeds or fails 1:1 with which of these two values is
// present, nothing else differing between the captures.
var realConsoleDeviceModels = map[string]bool{
	"CTR": true, "SPR": true, "KTR": true, "FTR": true, "WUP": true,
}

// upstreamTLSConfig picks the outbound TLS fingerprint for a proxied request
// to Pretendo's real account server based on X-Nintendo-Device-Model. A real,
// direct console-to-Pretendo connection's TLS handshake and its claimed
// device model are always consistent (real hardware fingerprint + real model
// code, or a plain app/emulator fingerprint + an emulator's own model
// string). Since we sit in the middle and re-originate the connection
// ourselves, forcing a console-shaped fingerprint onto a request that
// honestly identifies as non-hardware (like Azahar's "RED") creates exactly
// the mismatch a real direct connection would never produce - suspected
// cause of the 022-2932 failures unique to that device model. For anything
// that isn't a real, known console model, fall back to Go's own default TLS
// behavior (nil CipherSuites/version pins) rather than spoofing any specific
// hardware at all.
func upstreamTLSConfig(headers http.Header) *tls.Config {
	model := headers.Get("X-Nintendo-Device-Model")
	if !realConsoleDeviceModels[model] {
		return &tls.Config{}
	}
	if model == "WUP" {
		return wiiUTLSConfig
	}
	return threeDSTLSConfig
}

// headers that must not be forwarded to the upstream
var stripUpstream = map[string]bool{
	"Content-Length":    true,
	"Transfer-Encoding": true,
	"Connection":        true,
	"Keep-Alive":        true,
	"Te":                true,
	"Trailer":           true,
	"Upgrade":           true,
	"Host":              true,
}

func doUpstreamGetPath(path string, headers http.Header) ([]byte, int, error) {
	rawConn, err := net.DialTimeout("tcp", "account.pretendo.cc:443", 15*time.Second)
	if err != nil {
		return nil, 0, err
	}
	cfg := upstreamTLSConfig(headers).Clone()
	cfg.ServerName = "account.pretendo.cc"
	tlsConn := tls.Client(rawConn, cfg)
	defer tlsConn.Close()
	tlsConn.SetDeadline(time.Now().Add(15 * time.Second))

	bw := bufio.NewWriter(tlsConn)
	fmt.Fprintf(bw, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(bw, "Host: account.pretendo.cc\r\n")
	fmt.Fprintf(bw, "Connection: close\r\n")
	for k, vs := range headers {
		if stripUpstream[k] {
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(bw, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(bw, "\r\n")
	if err := bw.Flush(); err != nil {
		return nil, 0, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), nil)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, err
}

func periodicFriendSync() {
	rows, err := db.Query(`
		SELECT pid, friends_nex_password, last_auth_host, last_auth_port
		FROM nex_accounts
		WHERE friends_nex_password IS NOT NULL
		  AND last_auth_host IS NOT NULL
		  AND last_auth_port IS NOT NULL`)
	if err != nil {
		log.Printf("periodicFriendSync: query failed: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var pid uint32
		var nexPassword, authHost string
		var authPort uint16
		if err := rows.Scan(&pid, &nexPassword, &authHost, &authPort); err != nil {
			continue
		}
		go fetchFriendsPRUDP(pid, nexPassword, authHost, authPort)
	}
}

// syncViaKeepAlive runs a friend sync on the player's running keep-alive
// connection instead of a second Pretendo login. Pretendo keeps one connection
// per PID: when another one ends it drops the PID from its notification list
// (live presence updates stop reaching the keep-alive) and tells every friend
// the player went offline. False if there is no keep-alive or the sync failed.
func syncViaKeepAlive(pid uint32) bool {
	conn, err := net.DialTimeout("unix", fmt.Sprintf("/tmp/pretendo-presence-%d.sock", pid), 2*time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(90 * time.Second))
	if _, err := conn.Write([]byte(`{"cmd":"sync"}` + "\n")); err != nil {
		return false
	}
	resp, _ := io.ReadAll(conn)
	if !bytes.Contains(resp, []byte(`"ok":true`)) {
		log.Printf("fetchFriendsPRUDP PID=%d: keep-alive sync failed (%s)", pid, bytes.TrimSpace(resp))
		return false
	}
	log.Printf("fetchFriendsPRUDP PID=%d: synced on the keep-alive connection", pid)
	return true
}

func fetchFriendsPRUDP(ownerPID uint32, nexPassword, authHost string, authPort uint16) {
	if syncViaKeepAlive(ownerPID) {
		return
	}
	if keepAliveRunning(uint64(ownerPID)) {
		// A second login would take over the keep-alive's place at Pretendo and, when it ends,
		// leave the player "offline" there. Restart the keep-alive instead; it syncs on login.
		log.Printf("fetchFriendsPRUDP PID=%d: keep-alive did not sync, restarting it instead of a separate login", ownerPID)
		launchKeepAlive(ownerPID, nexPassword, authHost, authPort)
		return
	}
	if _, already := oneShotSyncInProgress.LoadOrStore(ownerPID, struct{}{}); already {
		log.Printf("fetchFriendsPRUDP PID=%d: a sync is already in flight, skipping", ownerPID)
		return
	}
	defer oneShotSyncInProgress.Delete(ownerPID)

	script := "/nico-pretendo-bridge/account-proxy/fetch_friends.py"
	dbURI := os.Getenv("PN_WUC_POSTGRES_URI")
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", script,
		"--pid", fmt.Sprintf("%d", ownerPID),
		"--nex-password", nexPassword,
		"--auth-host", authHost,
		"--auth-port", fmt.Sprintf("%d", authPort),
		"--db-uri", dbURI,
	)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		log.Printf("fetchFriendsPRUDP PID=%d: timed out after 45s, killed\n%s", ownerPID, out)
	} else if err != nil {
		log.Printf("fetchFriendsPRUDP PID=%d: %v\n%s", ownerPID, err, out)
	} else {
		log.Printf("fetchFriendsPRUDP PID=%d: ok\n%s", ownerPID, out)
	}
}

type friendsXMLPersons struct {
	Persons []profilePerson `xml:"person"`
}

func fetchAndStoreFriends(ownerPID uint32, headers http.Header) {
	body, status, err := doUpstreamGetPath("/v1/api/people/@me/friends", headers)
	if err != nil || status != http.StatusOK {
		log.Printf("friends fetch PID=%d: status=%d err=%v body=%s", ownerPID, status, err, body)
		return
	}
	var persons friendsXMLPersons
	if err := xml.Unmarshal(body, &persons); err != nil {
		log.Printf("friends parse PID=%d: %v body=%s", ownerPID, err, body)
		return
	}
	for _, p := range persons.Persons {
		var miiData []byte
		if p.Mii.Data != "" {
			miiData, _ = base64.StdEncoding.DecodeString(p.Mii.Data)
		}
		db.Exec(`
			INSERT INTO pretendo_friends (owner_pid, friend_pid, friend_nnid, mii_name, mii_data, updated_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
			ON CONFLICT (owner_pid, friend_pid) DO UPDATE SET
				friend_nnid = EXCLUDED.friend_nnid,
				mii_name    = EXCLUDED.mii_name,
				mii_data    = EXCLUDED.mii_data,
				updated_at  = NOW()
		`, ownerPID, p.PID, p.PNID, p.Mii.Name, miiData)
	}
	log.Printf("friends stored PID=%d: %d friends", ownerPID, len(persons.Persons))
}

func doUpstream(r *http.Request) ([]byte, int, http.Header, error) {
	var reqBody []byte
	if r.Body != nil && r.Body != http.NoBody {
		var err error
		reqBody, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, 0, nil, err
		}
	}

	// Dial raw TLS so we can write headers with non-RFC-7230 names unmodified.
	rawConn, err := net.DialTimeout("tcp", "account.pretendo.cc:443", 15*time.Second)
	if err != nil {
		return nil, 0, nil, err
	}
	cfg := upstreamTLSConfig(r.Header).Clone()
	cfg.ServerName = "account.pretendo.cc"
	tlsConn := tls.Client(rawConn, cfg)
	defer tlsConn.Close()
	tlsConn.SetDeadline(time.Now().Add(15 * time.Second))

	bw := bufio.NewWriter(tlsConn)
	fmt.Fprintf(bw, "%s %s HTTP/1.1\r\n", r.Method, r.RequestURI)
	fmt.Fprintf(bw, "Host: account.pretendo.cc\r\n")
	fmt.Fprintf(bw, "Connection: close\r\n")
	for k, vs := range r.Header {
		if stripUpstream[k] {
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(bw, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(bw, "Content-Length: %d\r\n", len(reqBody))
	fmt.Fprintf(bw, "\r\n")
	bw.Write(reqBody)
	if err := bw.Flush(); err != nil {
		return nil, 0, nil, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), nil)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, resp.Header, err
}

var hopByHop = map[string]bool{
	"Transfer-Encoding":   true,
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Upgrade":             true,
}

func writeResponse(w http.ResponseWriter, status int, headers http.Header, body []byte) {
	for k, vs := range headers {
		if hopByHop[k] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

// ── Internal auth endpoint (localhost only) ────────────────────
// Used by the gRPC stub to authenticate Pretendo credentials via
// doUpstream, which uses wiiUTLSConfig to pass Cloudflare's check.

type internalAuthResp struct {
	PID   uint32 `json:"pid"`
	PNID  string `json:"pnid"`
	Error string `json:"error,omitempty"`
}

func wiiUHeaders(deviceID, serial, deviceCert string) http.Header {
	h := http.Header{}
	h.Set("X-Nintendo-Client-Id", "a2efa818a34fa16b8afbc8a74eba3eda")
	h.Set("X-Nintendo-Client-Secret", "c91cdb5658bd4954ade78533a339cf9a")
	h.Set("X-Nintendo-Platform-Id", "1")
	h.Set("X-Nintendo-Device-Type", "2")
	h.Set("X-Nintendo-System-Version", "0260")
	h.Set("X-Nintendo-Environment", "L1")
	h.Set("X-Nintendo-Region", "4")
	h.Set("X-Nintendo-Country", "DE")
	h.Set("X-Nintendo-Fpd-Version", "0000")
	h.Set("Accept", "*/*")
	if deviceID != "" {
		h.Set("X-Nintendo-Device-Id", deviceID)
	}
	if serial != "" {
		h.Set("X-Nintendo-Serial-Number", serial)
	}
	if deviceCert != "" {
		h.Set("X-Nintendo-Device-Cert", deviceCert)
	}
	return h
}

// pretendoOAuthToken authenticates against Pretendo using the stored Wii U hash + device cert.
// Returns the short-lived OAuth access token on success.
func pretendoOAuthToken(userID, deviceID, serial, deviceCert, pwHash string) (string, error) {
	body := fmt.Sprintf(
		"grant_type=password&user_id=%s&password=%s&password_type=hash",
		url.QueryEscape(userID), url.QueryEscape(pwHash),
	)
	req, _ := http.NewRequest("POST", "/v1/api/oauth20/access_token/generate", strings.NewReader(body))
	req.RequestURI = "/v1/api/oauth20/access_token/generate"
	req.Header = wiiUHeaders(deviceID, serial, deviceCert)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, status, _, err := doUpstream(req)
	if err != nil {
		return "", fmt.Errorf("upstream: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("pretendo %d: %s", status, resp)
	}
	type oauthXML struct {
		XMLName     xml.Name `xml:"OAuth20"`
		AccessToken struct {
			Token string `xml:"token"`
		} `xml:"access_token"`
	}
	var oa oauthXML
	if err := xml.Unmarshal(resp, &oa); err != nil || oa.AccessToken.Token == "" {
		return "", fmt.Errorf("parse token response")
	}
	return oa.AccessToken.Token, nil
}

func pretendoFetchProfile(deviceID, serial, deviceCert, token string) (profilePerson, error) {
	req, _ := http.NewRequest("GET", "/v1/api/people/@me/profile", nil)
	req.RequestURI = "/v1/api/people/@me/profile"
	req.Header = wiiUHeaders(deviceID, serial, deviceCert)
	req.Header.Set("Authorization", "Bearer "+token)
	body, _, _, err := doUpstream(req)
	if err != nil {
		return profilePerson{}, fmt.Errorf("profile fetch: %w", err)
	}
	os.WriteFile("/tmp/profile_raw.xml", body, 0644)
	var prof profilePerson
	if err := xml.Unmarshal(body, &prof); err != nil || prof.PID == 0 {
		return profilePerson{}, fmt.Errorf("parse profile")
	}
	log.Printf("profile parsed: PID=%d MiiName=%q ImageURL=%s", prof.PID, prof.Mii.Name, prof.Mii.ImageURL)
	return prof, nil
}

// initMiiImages uploads Mii images for registered users that aren't synced yet.
// Paced at one user/minute — even a 2s delay between users still hit Pretendo's OAuth
// rate limit (confirmed 2026-08-20: 186 devices, 126-135 hit 429 Too Many Requests
// across two attempts). Runs fully in the background (go initMiiImages() in main()).
//
// It used to re-scan every device with no progress tracking at all, so every bridge
// restart (several a day) started the backfill over from row 1: with 500+ devices at
// 1/minute a full pass takes ~9h, longer than the gap between restarts, so it never
// finished a pass, and the ~1 in 4 accounts whose cached pw_hash is permanently stale
// ("Invalid account ID or password" - the real Pretendo password changed since their
// Wii U/3DS last connected) got retried on every single restart forever, forever
// burning OAuth attempts against Pretendo for logins that can never succeed. Fixed by
// recording mii_synced_at on success (skip for good) and mii_sync_failed_at on failure
// (skip for 24h, then retry once in case the device reconnects and refreshes pw_hash).
func initMiiImages() {
	rows, err := db.Query(`SELECT username, device_id, serial, device_cert, pw_hash, 'wii' AS src FROM wii_devices
		WHERE device_cert != '' AND pw_hash != '' AND mii_synced_at IS NULL
		AND (mii_sync_failed_at IS NULL OR mii_sync_failed_at < NOW() - INTERVAL '24 hours')
		UNION ALL
		SELECT n.username, n.device_id, n.serial, n.device_cert, n.pw_hash, 'n3ds' AS src FROM n3ds_devices n
		WHERE n.device_cert != '' AND n.pw_hash != '' AND n.mii_synced_at IS NULL
		AND (n.mii_sync_failed_at IS NULL OR n.mii_sync_failed_at < NOW() - INTERVAL '24 hours')
		AND NOT EXISTS (SELECT 1 FROM wii_devices w WHERE w.username = n.username AND w.device_cert != '' AND w.pw_hash != '')`)
	if err != nil {
		log.Printf("initMiiImages: db query: %v", err)
		return
	}
	defer rows.Close()
	first := true
	for rows.Next() {
		if !first {
			time.Sleep(1 * time.Minute)
		}
		first = false
		var username, deviceID, serial, deviceCert, pwHash, src string
		if err := rows.Scan(&username, &deviceID, &serial, &deviceCert, &pwHash, &src); err != nil {
			continue
		}
		table := "wii_devices"
		if src == "n3ds" {
			table = "n3ds_devices"
		}
		token, err := pretendoOAuthToken(username, deviceID, serial, deviceCert, pwHash)
		if err != nil {
			log.Printf("initMiiImages: oauth %s: %v", username, err)
			db.Exec(`UPDATE `+table+` SET mii_sync_failed_at = NOW() WHERE username = $1`, username)
			continue
		}
		prof, err := pretendoFetchProfile(deviceID, serial, deviceCert, token)
		if err != nil {
			log.Printf("initMiiImages: profile %s: %v", username, err)
			db.Exec(`UPDATE `+table+` SET mii_sync_failed_at = NOW() WHERE username = $1`, username)
			continue
		}
		storeMiiName(prof.PID, prof.Mii.Name)
		uploadMiiImages(prof.PID, prof.Mii.Data)
		db.Exec(`UPDATE `+table+` SET mii_synced_at = NOW(), mii_sync_failed_at = NULL WHERE username = $1`, username)
		log.Printf("initMiiImages: done for %s (PID=%d)", username, prof.PID)
	}
}

func handleInternalFriends(w http.ResponseWriter, r *http.Request) {
	pidStr := strings.TrimPrefix(r.URL.Path, "/internal/friends/")
	if pidStr == "" {
		http.Error(w, "missing pid", http.StatusBadRequest)
		return
	}
	pid, err := strconv.ParseUint(pidStr, 10, 64)
	if err != nil {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	rows, err := db.Query(`SELECT friend_pid, friend_nnid FROM pretendo_friends WHERE owner_pid = $1`, pid)
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type friendEntry struct {
		PID  uint64 `json:"pid"`
		NNID string `json:"nnid"`
	}
	var out []friendEntry
	for rows.Next() {
		var e friendEntry
		if err := rows.Scan(&e.PID, &e.NNID); err == nil {
			out = append(out, e)
		}
	}
	if out == nil {
		out = []friendEntry{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

type lookupResult struct {
	PID     uint64 `json:"pid"`
	PNID    string `json:"pnid"`
	MiiName string `json:"mii_name"`
}

// PNID <-> PID mappings never change, so they are cached with a long TTL and
// no invalidation: "pnid:<pid>" -> PNID and "pidof:<pnid>" -> PID (both also
// read by relay-admin). Only real, non-empty mappings are ever stored.
const pnidMappingTTL = 30 * 24 * time.Hour

func cachePNIDMapping(pid uint32, pnid string) {
	if pid == 0 || pnid == "" {
		return
	}
	p := strconv.FormatUint(uint64(pid), 10)
	ctx := context.Background()
	// Only a NEW or CHANGED mapping is announced to relays (this runs on every
	// profile capture; re-announcing an unchanged permanent mapping would just
	// churn every relay's cache).
	if prev, ok := runtimeCacheGet(ctx, "pnid:"+p); !ok || prev != pnid {
		announceInvalidation("pid:"+p, "pnid:"+strings.ToLower(pnid))
	}
	runtimeCacheSet(ctx, "pnid:"+p, pnid, pnidMappingTTL)
	runtimeCacheSet(ctx, "pidof:"+pnid, p, pnidMappingTTL)
	// A new PNID for this PID changes what /internal/lookup would answer.
	invalidateLookupCache(pid)
}

// relayAssignURL is relayhub's local endpoint (see relayhub's /assign).
var relayAssignURL = "http://127.0.0.1:9401/assign"

// relayAssign asks relayhub whether this console should authenticate its NEX
// login at a regional relay near it. relayhub pushes the console's credential to
// that relay (and waits for its acknowledgement) BEFORE answering, so the console
// is only ever sent somewhere that can already authenticate it. Any failure at
// all (hub down, no relay in the console's region, relay unable to store the
// credential, a bad answer) returns ok=false and the caller keeps using the
// main's own address, exactly as before relays existed.
func relayAssign(game string, pid uint32, password, clientIP string) (host string, port uint16, ok bool) {
	body, _ := json.Marshal(map[string]any{"game": game, "pid": pid, "password": password, "client_ip": clientIP})
	c := &http.Client{Timeout: 1200 * time.Millisecond}
	resp, err := c.Post(relayAssignURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, false
	}
	var res struct {
		Relay string `json:"relay"`
		Host  string `json:"host"`
		Port  int    `json:"port"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&res) != nil {
		return "", 0, false
	}
	if v4 := net.ParseIP(res.Host); v4 == nil || v4.To4() == nil || res.Port < 1 || res.Port > 65535 {
		return "", 0, false // only ever hand consoles a plain IPv4 address and a valid port
	}
	log.Printf("nex_token %s pid=%d: authenticating at relay %s (%s:%d)", game, pid, res.Relay, res.Host, res.Port)
	return res.Host, uint16(res.Port), true
}

// announceInvalidation tells relayhub (local, fire-and-forget) that data the
// relays may have cached has changed. Tag names must match relayhub's:
// "pid:<n>", "pnid:<lowercase>", "config:redirects", "bans". A hub that is
// down or absent is not an error: relays also expire entries by TTL.
func announceInvalidation(tags ...string) {
	go func() {
		body, _ := json.Marshal(map[string][]string{"tags": tags})
		c := &http.Client{Timeout: time.Second}
		if resp, err := c.Post("http://127.0.0.1:9401/invalidate", "application/json", bytes.NewReader(body)); err == nil {
			resp.Body.Close()
		}
	}()
}

// invalidateLookupCache drops the cached /internal/lookup response, which also
// embeds the (mutable) Mii name.
func invalidateLookupCache(pid uint32) {
	runtimeCacheClient.Del(context.Background(), "lookup:"+strconv.FormatUint(uint64(pid), 10))
}

// pidForPNID resolves PNID -> PID via pnid_cache behind the Redis mapping cache.
// Returns 0 if unknown.
func pidForPNID(pnid string) uint32 {
	if pnid == "" {
		return 0
	}
	if v, ok := runtimeCacheGet(context.Background(), "pidof:"+pnid); ok {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil && n != 0 {
			return uint32(n)
		}
	}
	var pid uint32
	db.QueryRow(`SELECT pid FROM pnid_cache WHERE pnid = $1`, pnid).Scan(&pid)
	cachePNIDMapping(pid, pnid)
	return pid
}

func handleInternalLookup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fail := func(msg string, code int) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"error":%q}`, msg)
	}

	targetStr := strings.TrimPrefix(r.URL.Path, "/internal/lookup/")
	targetPID, err := strconv.ParseUint(targetStr, 10, 64)
	if err != nil || targetPID == 0 {
		fail("bad pid", http.StatusBadRequest)
		return
	}

	lookupKey := "lookup:" + strconv.FormatUint(targetPID, 10)
	if cached, ok := runtimeCacheGet(r.Context(), lookupKey); ok {
		io.WriteString(w, cached)
		return
	}

	// 1. nex_accounts (skip if username is the numeric PID — bridge users have PID as username)
	var pnid string
	db.QueryRow(`SELECT username FROM nex_accounts WHERE pid = $1 AND username IS NOT NULL`, targetPID).Scan(&pnid)
	if pnid == strconv.FormatUint(targetPID, 10) {
		pnid = ""
	}

	// 2. pnid_cache
	if pnid == "" {
		db.QueryRow(`SELECT pnid FROM pnid_cache WHERE pid = $1`, targetPID).Scan(&pnid)
	}

	// 3. pretendo_friends nnid column
	if pnid == "" {
		db.QueryRow(`SELECT friend_nnid FROM pretendo_friends WHERE friend_pid = $1 AND friend_nnid != '' LIMIT 1`, targetPID).Scan(&pnid)
		if pnid != "" {
			db.Exec(`INSERT INTO pnid_cache (pid, pnid) VALUES ($1, $2) ON CONFLICT (pid) DO UPDATE SET pnid = EXCLUDED.pnid, updated_at = NOW()`, targetPID, pnid)
			cachePNIDMapping(uint32(targetPID), pnid)
		}
	}

	if pnid != "" {
		var miiName string
		db.QueryRow(`SELECT mii_name FROM mii_names WHERE pid = $1`, targetPID).Scan(&miiName)
		out, _ := json.Marshal(lookupResult{PID: targetPID, PNID: pnid, MiiName: miiName})
		out = append(out, '\n')
		w.Write(out)
		if miiName != "" {
			runtimeCacheSet(r.Context(), lookupKey, string(out), 3*time.Hour)
		}
		return
	}

	// 4. NEX GetBasicInfo via Pretendo — pick caller credentials.
	callerStr := r.URL.Query().Get("caller")
	callerPID, _ := strconv.ParseUint(callerStr, 10, 64)

	var nexPassword, authHost string
	var authPort uint16
	if callerPID != 0 {
		db.QueryRow(`SELECT friends_nex_password, last_auth_host, last_auth_port FROM nex_accounts WHERE pid = $1 AND friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL`, callerPID).Scan(&nexPassword, &authHost, &authPort)
	}
	if nexPassword == "" {
		db.QueryRow(`SELECT pid, friends_nex_password, last_auth_host, last_auth_port FROM nex_accounts WHERE friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL ORDER BY RANDOM() LIMIT 1`).Scan(&callerPID, &nexPassword, &authHost, &authPort)
	}
	if nexPassword == "" {
		fail("no NEX credentials available", http.StatusNotFound)
		return
	}

	script := "/nico-pretendo-bridge/account-proxy/lookup_pnid.py"
	dbURI := os.Getenv("PN_WUC_POSTGRES_URI")
	out, err := exec.Command("python3", script,
		"--target-pid", fmt.Sprintf("%d", targetPID),
		"--caller-pid", fmt.Sprintf("%d", callerPID),
		"--nex-password", nexPassword,
		"--auth-host", authHost,
		"--auth-port", fmt.Sprintf("%d", authPort),
		"--db-uri", dbURI,
	).Output()
	if err != nil {
		log.Printf("lookup_pnid PID=%d: %v", targetPID, err)
		fail("NEX lookup failed", http.StatusNotFound)
		return
	}

	w.Write(out)
}

// keepAliveProcs tracks long-running fetch_friends.py --keep-alive processes (pid → *keepAliveProc).
var keepAliveProcs sync.Map

// oneShotSyncInProgress tracks PIDs with an in-flight non-keep-alive fetch_friends.py run.
// handleFriendsNexToken fires fetchFriendsPRUDP on every Friends-module login, with no limit on
// how often a given console retries - if a run is slow (e.g. Postgres under load, or the PRUDP
// handshake stalling against an unresponsive Pretendo server) nothing stopped the next one for
// the same PID from starting anyway, and the resulting pile-up of processes exhausted swap and
// required a server reboot (2026-11-06, ~15:00).
var oneShotSyncInProgress sync.Map

type keepAliveProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when the process has exited
}

// keepAliveRunning reports whether a keep-alive process is running for the PID.
func keepAliveRunning(pid uint64) bool {
	v, ok := keepAliveProcs.Load(pid)
	if !ok {
		return false
	}
	select {
	case <-v.(*keepAliveProc).done:
		return false
	default:
		return true
	}
}

// killKeepAlive stops a keep-alive and waits for it: SIGTERM makes it log out of Pretendo
// properly (see fetch_friends.py _run_until_stopped), SIGKILL only if it does not finish in 5s.
// Pretendo forgets a PID's connection whenever ANY connection of that PID ends; an old one that
// was just killed is only noticed later, by timeout - after its replacement logged in - and then
// the replacement is the one forgotten: friends see the player offline and its notifications stop.
func killKeepAlive(pid uint64) {
	v, ok := keepAliveProcs.LoadAndDelete(pid)
	if !ok {
		return
	}
	p := v.(*keepAliveProc)
	if p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// adoptKeepAlives takes over keep-alives that outlived a previous account-proxy (found by command
// line in /proc), so they are reused or stopped properly instead of running next to a new one for
// the same PID - two connections of one PID push each other out at Pretendo.
func adoptKeepAlives() {
	dirs, _ := os.ReadDir("/proc")
	for _, d := range dirs {
		procPID, err := strconv.Atoi(d.Name())
		if err != nil || procPID == os.Getpid() {
			continue
		}
		raw, err := os.ReadFile("/proc/" + d.Name() + "/cmdline")
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if len(args) < 2 || !strings.HasSuffix(args[1], "fetch_friends.py") || !slices.Contains(args, "--keep-alive") {
			continue
		}
		i := slices.Index(args, "--pid")
		if i < 0 || i+1 >= len(args) {
			continue
		}
		pid, err := strconv.ParseUint(args[i+1], 10, 32)
		if err != nil {
			continue
		}
		proc, err := os.FindProcess(procPID)
		if err != nil {
			continue
		}
		ka := &keepAliveProc{cmd: &exec.Cmd{Process: proc}, done: make(chan struct{})}
		if old, loaded := keepAliveProcs.LoadOrStore(pid, ka); loaded {
			// Two for one PID already: keep the first, stop this one properly.
			log.Printf("adoptKeepAlives: PID=%d has a second keep-alive (process %d), stopping it", pid, procPID)
			_ = proc.Signal(syscall.SIGTERM)
			_ = old
			continue
		}
		go func(pid uint64, procPID int, ka *keepAliveProc) {
			for syscall.Kill(procPID, 0) == nil { // not our child: poll until it is gone
				time.Sleep(2 * time.Second)
			}
			close(ka.done)
			keepAliveProcs.CompareAndDelete(pid, ka)
			log.Printf("keepAlive PID=%d: adopted process %d exited", pid, procPID)
		}(pid, procPID, ka)
		log.Printf("adoptKeepAlives: PID=%d keep-alive process %d adopted", pid, procPID)
	}
}

func launchKeepAlive(pid uint32, nexPassword, authHost string, authPort uint16) {
	killKeepAlive(uint64(pid))
	script := "/nico-pretendo-bridge/account-proxy/fetch_friends.py"
	cmd := exec.Command("python3", script,
		"--pid", fmt.Sprintf("%d", pid),
		"--nex-password", nexPassword,
		"--auth-host", authHost,
		"--auth-port", fmt.Sprintf("%d", authPort),
		"--db-uri", os.Getenv("PN_WUC_POSTGRES_URI"),
		"--keep-alive",
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Printf("launchKeepAlive PID=%d: %v", pid, err)
		return
	}
	proc := &keepAliveProc{cmd: cmd, done: make(chan struct{})}
	keepAliveProcs.Store(uint64(pid), proc)
	go func() {
		_ = cmd.Wait()
		close(proc.done)
		keepAliveProcs.CompareAndDelete(uint64(pid), proc)
		log.Printf("keepAlive PID=%d: process exited", pid)
	}()
}

func handlePresenceStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	pidStr := strings.TrimPrefix(r.URL.Path, "/internal/presence/start/")
	pid, err := strconv.ParseUint(pidStr, 10, 64)
	if err != nil || pid == 0 {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	var nexPassword, authHost string
	var portInt int
	if err := db.QueryRow(`SELECT friends_nex_password, last_auth_host, last_auth_port
		FROM nex_accounts WHERE pid = $1 AND friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL`, pid).
		Scan(&nexPassword, &authHost, &portInt); err != nil {
		http.Error(w, "no credentials for pid", http.StatusNotFound)
		return
	}
	if keepAliveRunning(pid) {
		// The console logged in again (Friends reconnect): keep the existing Pretendo connection -
		// replacing it is what races Pretendo's one-connection-per-PID bookkeeping - and resync it.
		go func() {
			if !syncViaKeepAlive(uint32(pid)) {
				launchKeepAlive(uint32(pid), nexPassword, authHost, uint16(portInt))
			}
		}()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	go launchKeepAlive(uint32(pid), nexPassword, authHost, uint16(portInt))
	w.WriteHeader(http.StatusAccepted)
}

func handlePresenceCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	pidStr := strings.TrimPrefix(r.URL.Path, "/internal/presence/command/")
	pid, err := strconv.ParseUint(pidStr, 10, 64)
	if err != nil || pid == 0 {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	socketPath := fmt.Sprintf("/tmp/pretendo-presence-%d.sock", pid)
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		http.Error(w, "no keep-alive socket", http.StatusServiceUnavailable)
		return
	}
	defer conn.Close()
	body, _ := io.ReadAll(r.Body)
	conn.Write(append(bytes.TrimRight(body, "\n"), '\n'))
	resp, _ := io.ReadAll(conn)
	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

func handlePresenceStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	pidStr := strings.TrimPrefix(r.URL.Path, "/internal/presence/stop/")
	pid, err := strconv.ParseUint(pidStr, 10, 64)
	if err != nil || pid == 0 {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}
	killKeepAlive(pid)
	// Run a one-shot sync to flush pending commands (Pretendo marks us offline via TCP drop).
	var nexPassword, authHost string
	var portInt int
	if err := db.QueryRow(`SELECT friends_nex_password, last_auth_host, last_auth_port
		FROM nex_accounts WHERE pid = $1 AND friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL`, pid).
		Scan(&nexPassword, &authHost, &portInt); err == nil {
		go fetchFriendsPRUDP(uint32(pid), nexPassword, authHost, uint16(portInt))
	}
	w.WriteHeader(http.StatusOK)
}

func handleInternalSync(w http.ResponseWriter, r *http.Request) {
	pidStr := strings.TrimPrefix(r.URL.Path, "/internal/sync/")
	pid, err := strconv.ParseUint(pidStr, 10, 64)
	if err != nil || pid == 0 {
		http.Error(w, "bad pid", http.StatusBadRequest)
		return
	}

	var nexPassword, authHost string
	var authPort uint16
	var portInt int
	err = db.QueryRow(`SELECT friends_nex_password, last_auth_host, last_auth_port
		FROM nex_accounts WHERE pid = $1 AND friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL`, pid).
		Scan(&nexPassword, &authHost, &portInt)
	if err != nil {
		http.Error(w, "no credentials for pid", http.StatusNotFound)
		return
	}
	authPort = uint16(portInt)

	go fetchFriendsPRUDP(uint32(pid), nexPassword, authHost, authPort)
	w.WriteHeader(http.StatusAccepted)
}

func handleInternalAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fail := func(msg string, code int) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"error":%q}`, msg)
	}

	if r.Method != http.MethodPost {
		fail("method not allowed", 405)
		return
	}
	r.ParseForm()
	userID := r.FormValue("user_id")
	password := r.FormValue("password")
	if userID == "" || password == "" {
		fail("user_id and password required", 400)
		return
	}

	if left := webPasswordLocked(userID); left > 0 {
		log.Printf("internal/auth: web login for %q locked (%s left)", userID, left.Round(time.Second))
		fail(webLockoutMessage(left), http.StatusTooManyRequests)
		return
	}

	if c := canonicalPNID(userID); c != userID {
		log.Printf("internal/auth: %q differs in case from the stored PNID", userID)
		fail(pnidCaseMismatchMessage, 401)
		return
	}
	webPwHash := webPasswordHashFor(userID)
	// Any registered console (Wii U or 3DS) proves the account has connected before.
	if _, _, _, _, hasConsole := loadConsoleCreds(userID); !hasConsole {
		log.Printf("internal/auth: no console credentials for %q", userID)
		fail(pnidNotOnRevivetendoMessage+" See "+revivetendoGuideURL+" to connect your console.", 401)
		return
	}
	if webPwHash == "" {
		log.Printf("internal/auth: no web password set for %q", userID)
		fail(webPasswordMissingMessage, 401)
		return
	}

	ip := realIP(r)

	entered := sha256.Sum256([]byte(password))
	if hex.EncodeToString(entered[:]) != webPwHash {
		log.Printf("internal/auth: wrong web password for %q", userID)
		pid := pidForPNID(userID)
		db.Exec(`INSERT INTO web_logins (pid, ip, success) VALUES ($1, $2, FALSE)`, pid, ip)
		if webPasswordFailed(userID) {
			log.Printf("internal/auth: %q locked for %s after %d wrong web passwords", userID, webPasswordLockout, webPasswordMaxFails)
			fail(webLockoutMessage(webPasswordLockout), http.StatusTooManyRequests)
			return
		}
		fail("invalid username or password", 401)
		return
	}
	webPasswordSucceeded(userID)

	// Password matched locally - derive the PID from cache instead of asking Pretendo.
	// The only thing this endpoint's caller (grpc-stubs' apiLogin) reads from our response
	// is pid/pnid (access_token is discarded), so there's nothing Pretendo-specific left to
	// fetch here. This matters because the whole point of web_password_hash is to grant
	// Juxt access independent of Pretendo account state - a banned-from-Pretendo user (who
	// may get unbanned later but still wants Juxt access now) would otherwise pass the
	// local check above and then get rejected anyway by a real Pretendo OAuth call.
	pid := pidForPNID(userID)
	if pid == 0 {
		log.Printf("internal/auth: no cached PID for %q, cannot authenticate locally", userID)
		fail("authentication failed", 401)
		return
	}

	db.Exec(`INSERT INTO web_logins (pid, ip, success) VALUES ($1, $2, TRUE)`, pid, ip)
	log.Printf("internal/auth: authenticated %s (PID %d) from %s (local, Pretendo skipped)", userID, pid, ip)
	fmt.Fprintf(w, `{"pid":%d,"pnid":%q,"access_token":""}`, pid, userID)
}

// ── Cached Pretendo token for internal use ─────────────────────

type cachedTokenState struct {
	token    string
	exp      time.Time
	deviceID string
	serial   string
	cert     string
}

var (
	cachedToken   cachedTokenState
	cachedTokenMu sync.Mutex
)

func ensureCachedToken() (cachedTokenState, error) {
	cachedTokenMu.Lock()
	defer cachedTokenMu.Unlock()
	if cachedToken.token != "" && time.Now().Before(cachedToken.exp) {
		return cachedToken, nil
	}
	var userID, deviceID, serial, deviceCert, pwHash string
	err := db.QueryRow(`
		SELECT username, device_id, serial, device_cert, pw_hash
		FROM wii_devices
		WHERE device_cert != '' AND pw_hash != ''
		ORDER BY RANDOM() LIMIT 1
	`).Scan(&userID, &deviceID, &serial, &deviceCert, &pwHash)
	if err != nil {
		return cachedTokenState{}, fmt.Errorf("no device with credentials: %w", err)
	}
	token, err := pretendoOAuthToken(userID, deviceID, serial, deviceCert, pwHash)
	if err != nil {
		return cachedTokenState{}, fmt.Errorf("oauth for %s: %w", userID, err)
	}
	cachedToken = cachedTokenState{
		token:    token,
		exp:      time.Now().Add(50 * time.Minute),
		deviceID: deviceID,
		serial:   serial,
		cert:     deviceCert,
	}
	log.Printf("internal/mii: cached new Pretendo token via %s", userID)
	return cachedToken, nil
}

// fetchPretendoProfile fetches /v1/api/people/@me/profile using the given credentials.
func fetchPretendoProfile(deviceID, serial, deviceCert, pwHash, userID string) (profilePerson, string, error) {
	token, err := pretendoOAuthToken(userID, deviceID, serial, deviceCert, pwHash)
	if err != nil {
		return profilePerson{}, "", fmt.Errorf("oauth: %w", err)
	}
	h := wiiUHeaders(deviceID, serial, deviceCert)
	h.Set("Authorization", "Bearer "+token)
	body, status, err := doUpstreamGetPath("/v1/api/people/@me/profile", h)
	if err != nil {
		return profilePerson{}, "", fmt.Errorf("upstream: %w", err)
	}
	if status != 200 {
		return profilePerson{}, "", fmt.Errorf("pretendo %d: %s", status, body)
	}
	var person profilePerson
	if err := xml.Unmarshal(body, &person); err != nil || person.Mii.Data == "" {
		return profilePerson{}, "", fmt.Errorf("parse or no mii data")
	}
	return person, token, nil
}

func handleInternalMii(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	pnid := r.URL.Query().Get("pnid")
	if pnid == "" {
		http.Error(w, `{"error":"pnid required"}`, 400)
		return
	}

	// 1. Local user with Pretendo device credentials — authenticate as themselves.
	deviceID, serial, deviceCert, pwHash, _ := loadConsoleCreds(pnid)
	if deviceCert != "" {
		prof, _, err := fetchPretendoProfile(deviceID, serial, deviceCert, pwHash, pnid)
		if err != nil {
			log.Printf("internal/mii: self-auth failed for %s: %v", pnid, err)
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), 502)
			return
		}
		// Store in mii_cache so the bot hits it directly next time.
		if miiBytes, err2 := base64.StdEncoding.DecodeString(prof.Mii.Data); err2 == nil {
			db.Exec(`INSERT INTO mii_cache (pid, pnid, mii_name, mii_data, updated_at)
				VALUES ($1, $2, $3, $4, NOW())
				ON CONFLICT (pid) DO UPDATE SET pnid=EXCLUDED.pnid, mii_name=EXCLUDED.mii_name, mii_data=EXCLUDED.mii_data, updated_at=NOW()`,
				prof.PID, prof.PNID, prof.Mii.Name, miiBytes)
		}
		fmt.Fprintf(w, `{"name":%q,"data":%q}`, prof.Mii.Name, prof.Mii.Data)
		return
	}

	// 2. Check mii_cache (fresh = updated within 24 h).
	var cachedPID uint64
	var cachedName string
	var cachedData []byte
	err := db.QueryRow(`SELECT pid, mii_name, mii_data FROM mii_cache
		WHERE pnid = $1 AND updated_at > NOW() - INTERVAL '15 minutes'`, pnid).
		Scan(&cachedPID, &cachedName, &cachedData)
	if err == nil && len(cachedData) > 0 {
		log.Printf("internal/mii: cache hit for pnid=%s pid=%d", pnid, cachedPID)
		fmt.Fprintf(w, `{"name":%q,"data":%q}`, cachedName, base64.StdEncoding.EncodeToString(cachedData))
		return
	}

	// 3. Look up PID from any local table: pnid_cache, pretendo_friends.
	targetPID := uint64(pidForPNID(pnid))
	if targetPID == 0 {
		db.QueryRow(`SELECT friend_pid FROM pretendo_friends WHERE friend_nnid = $1 LIMIT 1`, pnid).Scan(&targetPID)
	}

	// 3.5. PID still unknown — Pretendo has no REST endpoint that exposes PNID→PID,
	// and add_friend_by_name is NotImplemented on their server. If targetPID==0 we
	// fall through and return an error below after NEX cred lookup.

	// 4. Use a random local user's NEX credentials to call fetch_mii.py via PRUDP.
	var callerPID uint64
	var callerNexPw, authHost string
	var authPort int
	db.QueryRow(`SELECT pid, friends_nex_password, last_auth_host, last_auth_port
		FROM nex_accounts
		WHERE friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL
		ORDER BY RANDOM() LIMIT 1`).Scan(&callerPID, &callerNexPw, &authHost, &authPort)
	if callerPID == 0 {
		http.Error(w, `{"error":"no NEX credentials available"}`, 502)
		return
	}

	script := "/nico-pretendo-bridge/account-proxy/fetch_mii.py"
	var args []string
	if targetPID != 0 {
		args = []string{"python3", script,
			"--target-pid", fmt.Sprintf("%d", targetPID),
			"--caller-pid", fmt.Sprintf("%d", callerPID),
			"--nex-password", callerNexPw,
			"--auth-host", authHost,
			"--auth-port", fmt.Sprintf("%d", authPort),
		}
	} else {
		log.Printf("internal/mii: no PID for pnid=%s — using add_friend_by_name PNID mode", pnid)
		args = []string{"python3", script,
			"--target-pnid", pnid,
			"--caller-pid", fmt.Sprintf("%d", callerPID),
			"--nex-password", callerNexPw,
			"--auth-host", authHost,
			"--auth-port", fmt.Sprintf("%d", authPort),
		}
	}
	cmd := exec.Command(args[0], args[1:]...)
	var fetchStderr bytes.Buffer
	cmd.Stderr = &fetchStderr
	out, execErr := cmd.Output()
	if execErr != nil {
		log.Printf("internal/mii: fetch_mii.py failed pnid=%s pid=%d: %v — stderr: %s", pnid, targetPID, execErr, fetchStderr.String())
		http.Error(w, `{"error":"PRUDP fetch failed"}`, 502)
		return
	}

	var result struct {
		PNID    string `json:"pnid"`
		MiiName string `json:"mii_name"`
		MiiData string `json:"mii_data"` // hex
	}
	if jsonErr := json.Unmarshal(out, &result); jsonErr != nil || result.MiiData == "" {
		log.Printf("internal/mii: bad fetch_mii.py output for pid=%d: %v %s", targetPID, jsonErr, out)
		http.Error(w, `{"error":"no mii data returned"}`, 404)
		return
	}

	miiBytes, _ := hex.DecodeString(result.MiiData)
	// Store in mii_cache.
	db.Exec(`INSERT INTO mii_cache (pid, pnid, mii_name, mii_data, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (pid) DO UPDATE SET pnid=EXCLUDED.pnid, mii_name=EXCLUDED.mii_name, mii_data=EXCLUDED.mii_data, updated_at=NOW()`,
		targetPID, result.PNID, result.MiiName, miiBytes)
	// Also cache PNID if we got one.
	if result.PNID != "" {
		db.Exec(`INSERT INTO pnid_cache (pid, pnid) VALUES ($1, $2)
			ON CONFLICT (pid) DO UPDATE SET pnid=EXCLUDED.pnid, updated_at=NOW()`,
			targetPID, result.PNID)
		cachePNIDMapping(uint32(targetPID), result.PNID)
	}
	log.Printf("internal/mii: PRUDP fetched mii for pnid=%s pid=%d (%d bytes)", pnid, targetPID, len(miiBytes))

	miiB64 := base64.StdEncoding.EncodeToString(miiBytes)
	fmt.Fprintf(w, `{"name":%q,"data":%q}`, result.MiiName, miiB64)
}

// handleWebStatus returns whether a web password is set and last 10 login attempts for a PID.
func handleWebStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	pidStr := r.URL.Query().Get("pid")
	pid, err := strconv.ParseUint(pidStr, 10, 32)
	if err != nil {
		http.Error(w, `{"error":"invalid pid"}`, 400)
		return
	}
	var pnidForStatus string
	db.QueryRow(`SELECT pnid FROM pnid_cache WHERE pid = $1`, pid).Scan(&pnidForStatus)
	hasPassword := pnidForStatus != "" && webPasswordHashFor(pnidForStatus) != ""

	type loginEntry struct {
		IP       string    `json:"ip"`
		LoggedAt time.Time `json:"logged_at"`
		Success  bool      `json:"success"`
	}
	var logins []loginEntry
	rows, err := db.Query(`SELECT ip, logged_at, success FROM web_logins WHERE pid = $1 ORDER BY logged_at DESC LIMIT 10`, pid)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var e loginEntry
			rows.Scan(&e.IP, &e.LoggedAt, &e.Success)
			logins = append(logins, e)
		}
	}
	if logins == nil {
		logins = []loginEntry{}
	}
	type statusResp struct {
		HasPassword bool         `json:"has_password"`
		Logins      []loginEntry `json:"logins"`
	}
	json.NewEncoder(w).Encode(statusResp{HasPassword: hasPassword, Logins: logins})
}

// handleWebSetPassword sets a web password for a PID, called from juxt-ui console portal.
func handleWebSetPassword(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, 405)
		return
	}
	r.ParseForm()
	pidStr := r.FormValue("pid")
	password := r.FormValue("password")
	pid, err := strconv.ParseUint(pidStr, 10, 32)
	if err != nil || password == "" {
		http.Error(w, `{"error":"pid and password required"}`, 400)
		return
	}
	if len(password) < 8 {
		http.Error(w, `{"error":"password must be at least 8 characters"}`, 400)
		return
	}
	h := sha256.Sum256([]byte(password))
	hexHash := hex.EncodeToString(h[:])
	res, err := db.Exec(`UPDATE wii_devices SET web_password_hash = $1 WHERE username = (SELECT pnid FROM pnid_cache WHERE pid = $2)`, hexHash, pid)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			res, err = db.Exec(`UPDATE n3ds_devices SET web_password_hash = $1 WHERE username = (SELECT pnid FROM pnid_cache WHERE pid = $2)`, hexHash, pid)
		}
	}
	if err != nil {
		log.Printf("web/set-password: db error for PID %d: %v", pid, err)
		http.Error(w, `{"error":"db error"}`, 500)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		http.Error(w, `{"error":"no registered device found for this account"}`, 404)
		return
	}
	log.Printf("web/set-password: password set for PID %d", pid)
	fmt.Fprintf(w, `{"ok":true}`)
}

// cdnPrefixes are paths that should be proxied directly to S3 (not juxt-ui).
// The Wii U can't reach the S3 host directly due to TLS CA trust issues.
var cdnPrefixes = []string{"/mii/", "/paintings/", "/screenshots/", "/icons/", "/headers/"}

// wiiUCiphers are the CBC suites the Wii U understands (no GCM, no ChaCha). Used both
// for the inbound OLV proxy TLS config (startOLVProxy) and, via wiiUHTTPClient, for
// outbound requests we make pretending to be a Wii U — Pretendo's edge blocks BOSS
// requests by TLS fingerprint, not headers (confirmed 2026-08-20: forwarding a real
// console's exact User-Agent still got "only meant to be accessed by a Wii U or 3DS",
// but restricting our own outbound handshake to this cipher/version range is what
// actually matters to whatever's doing the fingerprinting).
var wiiUCiphers = []uint16{
	tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
	tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
	tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	tls.TLS_RSA_WITH_AES_256_CBC_SHA,
	tls.TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA,
	tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
}

// wiiUHTTPClient makes outbound requests with a TLS ClientHello that looks like a Wii U
// (TLS 1.0-1.2, CBC-only ciphers) rather than Go's default modern/AEAD profile.
// Timeout matters here specifically because this client is also used to reverse-proxy
// arbitrary unrecognized *.pretendo.cc/*.nicochristmann.net hosts (see
// handleGenericPretendoProxy/handleGenericNicochristmannProxy) - an unresponsive real
// Pretendo endpoint (confirmed: onl-npns.app.pretendo.cc just hangs, no response at
// all) would otherwise hold the console's request open indefinitely instead of
// failing fast.
var wiiUHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS10,
			MaxVersion:   tls.VersionTLS12,
			CipherSuites: wiiUCiphers,
		},
	},
}

// realNintendoHTTPClient is wiiUHTTPClient's config plus InsecureSkipVerify: real
// Nintendo BOSS servers (npts.app.nintendo.net) still serve legacy certs with only a
// CommonName and no SANs, which Go's crypto/x509 rejects outright since ~Go 1.15
// ("certificate relies on legacy Common Name field, use SANs instead") - curl has no
// such check and connects fine. We're intentionally querying Nintendo's own real,
// known infrastructure read-only here, so skipping verification is acceptable.
var realNintendoHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS10,
			MaxVersion:         tls.VersionTLS12,
			CipherSuites:       wiiUCiphers,
			InsecureSkipVerify: true,
		},
	},
}

// wiiuTaskSheetTitleIDRe matches the outer <TaskSheet><TitleId> real Nintendo returns.
var wiiuTaskSheetTitleIDRe = regexp.MustCompile(`<TitleId>([0-9a-fA-F]{16})</TitleId>`)

// realTaskSheetTitleIDCache caches the outer <TaskSheet><TitleId> real Nintendo
// returns per bossAppId - confirmed live 2026-08-24 this is fixed per-bossAppId
// (i.e. per-console/region) and does NOT depend on any request attribute we
// control (UA firmware-region letter, c=/l= query params all had no effect) -
// it's whatever region Nintendo registered that specific console/bossAppId
// under. Different real consoles genuinely differ here (confirmed: a EUR
// console's bossAppId got 000500101004d200, a NA one got ...d100) - this used
// to be hardcoded to a single default, which was silently wrong for any
// console not matching that one guess. Cached forever per bossAppId since
// this is a fixed identity, not something that changes over time.
var realTaskSheetTitleIDCache sync.Map

// Failed lookups are remembered briefly in Redis so an unreachable or
// unregistered bossAppId does not hit Nintendo on every poll.
const realTitleIDNegativeTTL = 5 * time.Minute

// wiiuSysMsgDefaultTitleIDs maps the system-region letter parsed from the
// console's own BOSS User-Agent (badgeArcadeUserAgentRegionRe, confirmed by
// its own doc comment to match Wii U's ".../5.5.5E"/"5.5.6U" form too) to the
// region-specific Home Menu self-id used ONLY when
// lookupRealWiiUTaskSheetTitleID's real-Nintendo round trip fails. Previously
// this fallback was always the USA value regardless of the requesting
// console's own region, so a EUR/JPN console got the wrong self-id - and so
// the wrong <WoodLink> and the wrong wiiuRegionFromTaskSheetTitleID-derived
// filtering of region-gated messages - on every lookup failure, not just
// when Nintendo's real server happens to be unreachable.
var wiiuSysMsgDefaultTitleIDs = map[string]string{
	"J": "000500101004d000",
	"U": "000500101004d100",
	"E": "000500101004d200",
}

// wiiuSysMsgDefaultTitleID picks the fallback above for r's own system
// region, defaulting to USA when the User-Agent doesn't carry a recognized
// region letter.
func wiiuSysMsgDefaultTitleID(r *http.Request) string {
	if m := badgeArcadeUserAgentRegionRe.FindStringSubmatch(r.Header.Get("User-Agent")); m != nil {
		if id, ok := wiiuSysMsgDefaultTitleIDs[m[1]]; ok {
			return id
		}
	}
	return wiiuSysMsgDefaultTitleIDs["U"]
}

// lookupRealWiiUTaskSheetTitleID queries the real Nintendo BOSS server for the
// outer TaskSheet TitleId a given bossAppId is really registered under, so we
// echo back the same value the console already expects instead of a guessed
// default. Best-effort: on any failure (network, parse, timeout) ok is false
// and the caller should fall back to its own default - sysmsg1/2/3 are
// stateless/unauthenticated tasks (confirmed live: real Nintendo answers them
// with no device identity needed), so this lookup is safe and typically fast,
// but must never block or break serving our own content if it fails.
func lookupRealWiiUTaskSheetTitleID(bossAppID, taskID string) (string, bool) {
	if v, ok := realTaskSheetTitleIDCache.Load(bossAppID); ok {
		return v.(string), true
	}
	if v, ok := runtimeCacheGet(context.Background(), "tasksheet-titleid:"+bossAppID); ok {
		if v == "" {
			return "", false // negative-cached recent failure
		}
		realTaskSheetTitleIDCache.Store(bossAppID, v)
		return v, true
	}
	url := fmt.Sprintf("https://npts.app.nintendo.net/p01/tasksheet/1/%s/%s?c=US&l=en", bossAppID, taskID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("User-Agent", "PBOSU-4.0/00000000-00000000-0000000000000000/5.5.6U")
	req.Header.Set("Accept", "*/*")
	resp, err := realNintendoHTTPClient.Do(req)
	if err != nil {
		runtimeCacheSet(context.Background(), "tasksheet-titleid:"+bossAppID, "", realTitleIDNegativeTTL)
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		runtimeCacheSet(context.Background(), "tasksheet-titleid:"+bossAppID, "", realTitleIDNegativeTTL)
		return "", false
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", false
	}
	m := wiiuTaskSheetTitleIDRe.FindSubmatch(body)
	if m == nil {
		return "", false
	}
	titleID := string(m[1])
	realTaskSheetTitleIDCache.Store(bossAppID, titleID)
	runtimeCacheSet(context.Background(), "tasksheet-titleid:"+bossAppID, titleID, 90*24*time.Hour)
	return titleID, true
}

// clientTag identifies the console/device behind a request for the
// lightweight per-request log lines below - IP (via realIP, which already
// unwraps X-Forwarded-For from a regional relay) plus User-Agent, which
// alone usually identifies platform, firmware, and often a per-console
// fingerprint (e.g. Wii U's PBOSU-4.0/<fingerprint>/<firmware>). Replaces
// the old per-request raw-dump-to-disk capture functions (logOLV3DSExchange,
// logBossRequest, handleHPPCapture et al.) that used to write a pair of
// .request.txt/.response.txt files per request into boss-capture/,
// hpp-capture/, and olv-capture-3ds/ - those were only ever meant to be
// TEMPORARY bring-up aids for WSC/HPP/3DS-OLV, all long since resolved, and
// the per-request file dumps had grown to hundreds of thousands of files and
// double-digit gigabytes with no one reading most of them. A one-line log
// entry per request is enough to debug a specific device/IP after the fact
// via the normal account-proxy.log, without the disk cost.
func clientTag(r *http.Request) string {
	return fmt.Sprintf("ip=%s ua=%q", realIP(r), r.Header.Get("User-Agent"))
}

// logOLV3DSExchange logs one line per real 3DS OLV exchange (see clientTag's
// doc comment for why this replaced a per-request file dump).
func logOLV3DSExchange(r *http.Request, reqBody []byte, status int, respHeader http.Header, respBody []byte) {
	log.Printf("OLV 3DS: %s %s %s status=%d reqBytes=%d respBytes=%d", clientTag(r), r.Method, r.URL.Path, status, len(reqBody), len(respBody))
}

// logBossRequest logs one line per incoming BOSS request (see clientTag's
// doc comment for why this replaced a per-request file dump). Still
// restores r.Body so callers can read it afterwards, matching the old
// behavior.
func logBossRequest(r *http.Request) {
	reqBody, _ := io.ReadAll(r.Body)
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(reqBody))

	log.Printf("BOSS request: %s %s %s Query=%s bodyBytes=%d", clientTag(r), r.Method, r.URL.Path, r.URL.RawQuery, len(reqBody))
}

// handleBossCapture dispatches to our own synthetic BOSS handlers (WSC
// SpotPass, Wii U/3DS sysmsg) first, then transparently proxies everything
// else to the REAL Pretendo BOSS servers (nppl.app.pretendo.cc/
// npts.app.pretendo.cc, which Inkay-NicoChristmann v3.0.0-9 redirects
// nppl/npts lookups to boss.nicochristmann.net instead of) - so nothing
// about the console's plaza experience changes - applying the real
// PolicyList <UpdateTime> fixup below along the way. The response's
// <TaskSheet><File> Url still points at the real npdi.cdn.pretendo.cc
// (untouched, unpatched), so the actual encrypted file download isn't
// proxied here, only the policylist + tasksheet legs. Despite the name
// (kept to avoid touching every comment that references it), this no
// longer captures anything to disk - see clientTag's doc comment.
// wscSpotPassTasks: WSC's own SpotPass tasks (sp1_ans, sp1_rnk) that Pretendo's
// real BOSS server has never implemented (404 on the task itself, not just a
// missing file) — this is different from olvinfo-style "task exists but is
// empty". We inject a valid, empty, open TaskSheet ourselves so the console
// treats it as "no new content" instead of "task unavailable". Matched by
// taskID alone - bossAppId is per-registration, not a fixed constant (the
// same sp1_rnk task has been seen with multiple different bossAppId values).
var wscSpotPassTasks = map[string]bool{
	"sp1_ans": true,
	"sp1_rnk": true,
}

// handleWSCSpotPassTasksheet serves a synthetic empty TaskSheet for WSC's own
// SpotPass tasks at the task level (no filename in the URL). Returns true if
// it handled the request.
func handleWSCSpotPassTasksheet(w http.ResponseWriter, r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// /p01/tasksheet/:id/:bossAppId/:taskId  (exactly 5 parts, no filename)
	if len(parts) != 5 || parts[0] != "p01" || parts[1] != "tasksheet" {
		return false
	}
	taskID := parts[4]
	// bossAppId is per-registration, not a fixed constant - confirmed 2026-08-21:
	// the same sp1_rnk task has been seen with both "4m8Xme1wKgzwslTJ" and
	// "pO72Hi5uqf5yuNd8" (the latter matching the real Nintendo capture too).
	// Match on taskID alone.
	if !wscSpotPassTasks[taskID] {
		return false
	}
	logBossRequest(r)
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<TaskSheet>
  <TitleId>%s</TitleId>
  <TaskId>%s</TaskId>
  <ServiceStatus>open</ServiceStatus>
  <Files>
  </Files>
</TaskSheet>
`, wscTitleIDForCountry(r.URL.Query().Get("c")), taskID)
	log.Printf("BOSS capture: %s %s -> injected empty TaskSheet (Pretendo doesn't implement WSC SpotPass)", r.Method, r.URL.Path)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	// nn::boss's HTTP client caps simultaneous connections per host
	// (TaskResultCode HTTP_ERROR_CONN_HOST_MAX) - several BOSS requests land
	// in quick succession during boot (policylist, task-level checks,
	// tasksheet, file download), so signal a clean close on each response
	// rather than leaving it to default keep-alive, which was likely
	// exhausting that per-host connection limit.
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(xml))
	return true
}

// wscEURCountryCodes: ISO country codes covered by Wii Sports Club's EUR-region
// release (Nintendo's PAL SKU covers all of Europe plus Australia/NZ/South
// Africa). Anything not in this set falls back to the USA TitleId.
var wscEURCountryCodes = map[string]bool{
	"GB": true, "DE": true, "FR": true, "IT": true, "ES": true, "NL": true,
	"BE": true, "AT": true, "CH": true, "PT": true, "IE": true, "SE": true,
	"NO": true, "DK": true, "FI": true, "PL": true, "RU": true, "GR": true,
	"CZ": true, "HU": true, "SK": true, "RO": true, "BG": true, "HR": true,
	"SI": true, "LT": true, "LV": true, "EE": true, "LU": true, "MT": true,
	"CY": true, "ZA": true, "AU": true, "NZ": true,
}

// wscTitleIDForCountry returns WSC's real, region-specific TitleId - confirmed
// 2026-08-22 from a real captured TaskSheet for Nico's own bossAppId
// (0005000010144e00, country=DE), which differs from the USA TitleId
// (0005000010144d00, confirmed via requests/responses that succeeded for a
// real US/CA console) only in that one byte. Serving the wrong region's
// TitleId to a console running the other region's actual game is a very
// plausible reason nn::boss would silently abort the download after
// receiving an otherwise-valid TaskSheet (see project_wsc_boss_version_diff
// memory - this supersedes the earlier firmware-version theory as the
// primary suspect).
func wscTitleIDForCountry(country string) string {
	if wscEURCountryCodes[strings.ToUpper(country)] {
		return "0005000010144e00"
	}
	return "0005000010144d00"
}

// wscSpotPassFileNames: known per-task filenames the console requests directly
// (bypassing the task-level listing entirely — confirmed 2026-08-21 from real
// console captures, it never hits handleWSCSpotPassTasksheet for WSC at all).
var wscSpotPassFileNames = map[string]string{
	"sp1_rnk": "rankingdata.dat",
}

var (
	bossKeysOnce sync.Once
	bossAESKey   []byte
	bossHMACKey  []byte
	bossKeysErr  error
)

func loadBossKeys() ([]byte, []byte, error) {
	bossKeysOnce.Do(func() {
		data, err := os.ReadFile("/home/nico/boss_keys.bin")
		if err != nil {
			bossKeysErr = err
			return
		}
		if len(data) != 96 {
			bossKeysErr = fmt.Errorf("boss_keys.bin: expected 96 bytes, got %d", len(data))
			return
		}
		bossAESKey = data[0:16]
		bossHMACKey = data[32:96]
	})
	return bossAESKey, bossHMACKey, bossKeysErr
}

// encryptBossFile implements the WiiU BOSS file format from PretendoNetwork/boss-crypto's
// encryptWiiU: a 32-byte header (magic "boss", version, flags, 12-byte random IV) followed
// by AES-128-CTR(HMAC-SHA256(content) || content), IV padded to 16 bytes with a big-endian
// counter starting at 1.
func encryptBossFile(content []byte) ([]byte, error) {
	aesKey, hmacKey, err := loadBossKeys()
	if err != nil {
		return nil, err
	}

	mac := hmac.New(sha256.New, hmacKey)
	mac.Write(content)
	plaintext := append(mac.Sum(nil), content...)

	iv := make([]byte, 12)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	ctrIV := append(append([]byte{}, iv...), 0x00, 0x00, 0x00, 0x01)

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	stream := cipher.NewCTR(block, ctrIV)
	encrypted := make([]byte, len(plaintext))
	stream.XORKeyStream(encrypted, plaintext)

	header := make([]byte, 0x20)
	copy(header[0:4], "boss")
	binary.BigEndian.PutUint32(header[4:8], 0x20001)
	binary.BigEndian.PutUint16(header[8:10], 1)
	binary.BigEndian.PutUint16(header[10:12], 2)
	copy(header[12:24], iv)

	return append(header, encrypted...), nil
}

// rankingDataTemplate is the real Wii Sports Club sp1_rnk/rankingdata.dat
// content, captured from Nintendo's still-live BOSS CDN and HMAC-verified to
// decrypt correctly with our own boss_keys.bin (confirming those are the
// genuine Nintendo keys). Used as a structural template: generateRankingData
// reuses its bytes verbatim except for each populated rank slot's first
// sub-record's embedded Mii name, which gets patched in for our own
// top-ranked players. The histogram values, the rest of the per-sub-record
// fields, and the exact meaning of "3 sub-records per slot" are not fully
// reverse-engineered yet (see plans/atomic-marinating-fog.md) so are
// preserved unmodified rather than guessed.
//
//go:embed assets/rankingdata_template.bin
var rankingDataTemplate []byte

// rankingSlotMarker is the 4-byte marker found right after every sub-record's
// 2-byte little-endian record ID in the real captured rankingdata.dat.
var rankingSlotMarker = []byte{0x1e, 0x00, 0x49, 0x06}

const (
	rankingSubRecordSize = 336
	rankingNameOffset    = 0xfa // relative to sub-record start, confirmed via real capture
	rankingNameMaxRunes  = 10   // matches the Mii nickname's own max length

	// rankingMiiStructOffset/Size: byte-level analysis of the real captured
	// template (2026-08-23) identified a complete, standard 96-byte Mii
	// structure at this offset within every sub-record - rankingNameOffset
	// (0xfa) is exactly this struct's own well-known nickname field offset
	// (0x1a), confirming the boundary. Also exactly matches the format and
	// size of our own user_settings.mii_data column (verified byte-for-byte
	// against Nico's own stored Mii: name/creator name decode correctly at
	// their expected offsets 0x1a/0x48). This means a real player's own
	// mii_data can be copied in wholesale - name, face, creator name, and its
	// own trailing CRC16 all still self-consistent - rather than patching
	// just the name text into Nintendo's original captured Mii.
	rankingMiiStructOffset = rankingNameOffset - 0x1a // 0xe0
	rankingMiiStructSize   = 96

	// rankingScoreDataOffset/Size: verified across 4 different slots in the
	// real captured template (2026-08-23) - every one has 4 little-endian
	// uint32 aggregate counters at 0x20 (e.g. games-played/total-score style
	// values, wildly different per slot: 7785/0/538/4 vs 46829/0/405349/1613)
	// immediately followed by a 24-value uint32 histogram at 0x30 that forms
	// a clean bell curve in every slot checked - unambiguously a real
	// player's own stat distribution, not structural/length data. Zeroed for
	// every slot regardless of whether that slot got one of our own players'
	// Mii (2026-08-23: "we also have to zero out their scores") - a blank
	// stat is an honest "no data", not a stale Nintendo player's real
	// numbers attributed to whichever name/Mii is now shown.
	rankingScoreDataOffset = 0x20
	rankingScoreDataSize   = 0x70 // (0x90 - 0x20): 4 aggregate u32s + 24 histogram u32s
)

// rankingTemplateSlots returns, for each rank slot found in the template
// (a run of 3 consecutive sub-records), the file offset of its first
// sub-record.
// The template is embedded and never changes, so its slot layout is computed
// once. Callers must treat the returned slice as read-only.
var (
	rankingSlotsOnce   sync.Once
	rankingSlotsCached [][3]int
)

func rankingTemplateSlots() [][3]int {
	rankingSlotsOnce.Do(func() { rankingSlotsCached = computeRankingTemplateSlots() })
	return rankingSlotsCached
}

func computeRankingTemplateSlots() [][3]int {
	var starts []int
	i := 0
	for {
		idx := bytes.Index(rankingDataTemplate[i:], rankingSlotMarker)
		if idx == -1 {
			break
		}
		abs := i + idx
		starts = append(starts, abs-2) // back up over the 2-byte record ID
		i = abs + 1
	}
	var slots [][3]int
	for i := 0; i+2 < len(starts); i += 3 {
		slots = append(slots, [3]int{starts[i], starts[i+1], starts[i+2]})
	}
	return slots
}

// patchMiiData overwrites the full 96-byte Mii structure in a cloned
// sub-record with a real player's own mii_data (see rankingMiiStructOffset) -
// replaces Nintendo's originally captured Mii entirely (name, face,
// creator name, CRC) rather than just retexting its name field. No-op if
// miiData isn't exactly 96 bytes (caller has none stored for that player).
func patchMiiData(subRecord []byte, miiData []byte) {
	if len(miiData) != rankingMiiStructSize {
		return
	}
	copy(subRecord[rankingMiiStructOffset:rankingMiiStructOffset+rankingMiiStructSize], miiData)
}

func bsonToUint32(v interface{}) uint32 {
	switch n := v.(type) {
	case int32:
		return uint32(n)
	case int64:
		return uint32(n)
	case float64:
		return uint32(n)
	}
	return 0
}

// topRankedPlayersFiltered queries wsc-secure's ranking_scores collection
// (shared Mongo database, wscMongoDB — see wsc-secure/db.go's
// dbInsertRankingScore) for the best score per player among rows matching
// the given predicate, sorted descending. groups[0] is the club code and
// groups[1] the region (2=US/3=EU) - see plans/atomic-marinating-fog.md for
// how this was confirmed (wsc-secure's own code comment mislabels groups[0]
// as a sport code).
func topRankedPlayersFiltered(limit int, matches func(clubCode, region uint32) bool) ([]uint32, error) {
	col := wscMongoDB.Collection("ranking_scores")
	cur, err := col.Find(context.Background(), bson.D{})
	if err != nil {
		return nil, err
	}
	defer cur.Close(context.Background())

	best := map[uint32]uint32{}
	seen := map[uint32]bool{}
	for cur.Next(context.Background()) {
		var doc bson.M
		if err := cur.Decode(&doc); err != nil {
			continue
		}
		groups, _ := doc["groups"].(bson.A)
		if len(groups) < 2 {
			continue
		}
		if !matches(bsonToUint32(groups[0]), bsonToUint32(groups[1])) {
			continue
		}
		pid := bsonToUint32(doc["pid"])
		score := bsonToUint32(doc["score"])
		if pid == 0 {
			continue
		}
		if !seen[pid] || score > best[pid] {
			best[pid] = score
			seen[pid] = true
		}
	}

	pids := make([]uint32, 0, len(best))
	for pid := range best {
		pids = append(pids, pid)
	}
	sort.Slice(pids, func(i, j int) bool { return best[pids[i]] > best[pids[j]] })
	if len(pids) > limit {
		pids = pids[:limit]
	}
	return pids, nil
}

// topRankedPlayers is the exact club+region match, used directly by tests.
func topRankedPlayers(clubCode, region uint32, limit int) ([]uint32, error) {
	return topRankedPlayersFiltered(limit, func(c, r uint32) bool { return c == clubCode && r == region })
}

// topRankedPlayersWithFallback tries an exact club+region match first (the
// real intent), then widens to the whole region, then to every real player
// regardless of region, returning the first non-empty result. Most of our
// ~200 seeded clubs have never had a real player upload a score for that
// exact club, so without this fallback generateRankingData would leave the
// entire response as Nintendo's original captured data whenever a request
// didn't happen to match one of the handful of clubs someone has actually
// played from (2026-08-23: "then thats still a nintendo leftover in
// spotpass data").
func topRankedPlayersWithFallback(clubCode, region uint32, limit int) ([]uint32, error) {
	pids, err := topRankedPlayersFiltered(limit, func(c, r uint32) bool { return c == clubCode && r == region })
	if err != nil {
		return nil, err
	}
	if len(pids) > 0 {
		return pids, nil
	}
	pids, err = topRankedPlayersFiltered(limit, func(_, r uint32) bool { return r == region })
	if err != nil {
		return nil, err
	}
	if len(pids) > 0 {
		return pids, nil
	}
	return topRankedPlayersFiltered(limit, func(_, _ uint32) bool { return true })
}

// miiNameForPID looks up a player's Mii nickname the same way
// handleInternalLookup does.
func miiNameForPID(pid uint32) string {
	var name string
	db.QueryRow(`SELECT mii_name FROM mii_names WHERE pid = $1`, pid).Scan(&name)
	return name
}

// miiDataForPID returns the player's real 96-byte Mii structure (the same
// format embedded in rankingDataTemplate's slots - see patchMiiData), or nil
// if they have none stored yet.
func miiDataForPID(pid uint32) []byte {
	// Redis-cached for 30 minutes (only real 96-byte structures are stored, so
	// a player whose Mii hasn't synced yet is retried on the next request).
	key := "miidata:" + strconv.FormatUint(uint64(pid), 10)
	if cached, ok := runtimeCacheGetBytes(context.Background(), key); ok && len(cached) == rankingMiiStructSize {
		return cached
	}
	var data []byte
	db.QueryRow(`SELECT mii_data FROM user_settings WHERE pid = $1`, pid).Scan(&data)
	if len(data) != rankingMiiStructSize {
		return nil
	}
	runtimeCacheSetBytes(context.Background(), key, data, 30*time.Minute)
	return data
}

// clubAndRegionForRequest determines the requesting console's own club/region
// from its most recent ranking_scores upload, resolving the PID the same way
// the rest of this file does (fetchRealPID, backed by pidCache which is
// usually already warm from the console's own NEX login moments earlier).
func clubAndRegionForRequest(r *http.Request) (uint32, uint32) {
	pid := fetchRealPID(r)
	if pid == 0 {
		return 0, 0
	}
	col := wscMongoDB.Collection("ranking_scores")
	opts := options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}})
	var doc bson.M
	if err := col.FindOne(context.Background(), bson.D{{Key: "pid", Value: pid}}, opts).Decode(&doc); err != nil {
		return 0, 0
	}
	groups, _ := doc["groups"].(bson.A)
	if len(groups) < 2 {
		return 0, 0
	}
	return bsonToUint32(groups[0]), bsonToUint32(groups[1])
}

// generateRankingData builds a real-format WSC rankingdata.dat for the given
// club/region, using rankingDataTemplate as a structural base and patching in
// our own top-ranked players' Mii names.
//
// This was briefly disabled (serving the template verbatim) after the
// community reported the generated file was "dead wrong" and a re-check
// found rankingTemplateSlots' marker misses at least one real record
// boundary (a ~2272-byte gap at content offset 6080 that is NOT all zero and
// looks like a further sub-record with a slightly different header) - so our
// understanding of the full record layout is still incomplete. Re-enabled
// because the actual, better-evidenced cause of every TaskRunNBDL failure
// tonight (including with the template served byte-for-byte unmodified) is
// most likely Pretendo's own policylist server sending a malformed
// <UpdateTime> (invalid seconds values like :85, :94 - see
// fixPolicylistUpdateTime), which would block BOSS from running any task
// regardless of content. Patching is scoped to the one region we've fully
// verified against real data: the complete 96-byte Mii structure at
// rankingMiiStructOffset (see patchMiiData) - confirmed byte-for-byte to
// match our own user_settings.mii_data format - rather than anything
// touching the rest of the not-fully-understood record internals.
// generateRankingData returns the plaintext ranking file for a club/region.
// The result only changes when scores or Miis change, so it is cached in Redis
// for 5 minutes. Only the plaintext is cached: callers still encrypt per
// request with a fresh IV (the TaskSheet hash is computed from that output).
func generateRankingData(clubCode, region uint32) ([]byte, error) {
	key := fmt.Sprintf("rankingdata:%d:%d", clubCode, region)
	if cached, ok := runtimeCacheGetBytes(context.Background(), key); ok && len(cached) == len(rankingDataTemplate) {
		return cached, nil
	}
	out, err := buildRankingData(clubCode, region)
	if err != nil {
		return nil, err
	}
	runtimeCacheSetBytes(context.Background(), key, out, 5*time.Minute)
	return out, nil
}

func buildRankingData(clubCode, region uint32) ([]byte, error) {
	slots := rankingTemplateSlots()
	if len(slots) == 0 {
		return nil, fmt.Errorf("rankingdata template: no slots found")
	}

	// Falls back to region-wide, then any real player, rather than the exact
	// club+region match alone - most of our ~200 seeded clubs have never had
	// a real score uploaded for that exact club, and without this fallback
	// every one of those requests left the whole response as Nintendo's
	// original captured data (2026-08-23: "then thats still a nintendo
	// leftover in spotpass data").
	players, err := topRankedPlayersWithFallback(clubCode, region, len(slots))
	if err != nil {
		return nil, err
	}

	out := make([]byte, len(rankingDataTemplate))
	copy(out, rankingDataTemplate)

	// Every slot gets one of our own players' complete real Mii (name, face,
	// creator name - see patchMiiData), cycling through the (usually much
	// shorter) real list rather than leaving the template's original Nintendo
	// player untouched past len(players) - otherwise most slots kept showing
	// a real Nintendo player's captured Mii, which is what we're explicitly
	// trying to not do (2026-08-23: "i want it to be ours only" / "can we
	// only include data from our server?" / "can we remove all nintendo
	// data?"). If we truly have zero real players anywhere (fresh deploy, no
	// scores uploaded yet) or a specific player has no mii_data row synced
	// yet, the slot is zeroed out instead of left as Nintendo's Mii - blank
	// is an honest "no data", not someone else's real identity.
	zeroMiiData := make([]byte, rankingMiiStructSize)
	zeroScoreData := make([]byte, rankingScoreDataSize)
	for i := range slots {
		miiData := zeroMiiData
		if len(players) > 0 {
			if real := miiDataForPID(players[i%len(players)]); real != nil {
				miiData = real
			}
		}
		firstSubStart := slots[i][0]
		sub := out[firstSubStart : firstSubStart+rankingSubRecordSize]
		patchMiiData(sub, miiData)
		copy(sub[rankingScoreDataOffset:rankingScoreDataOffset+rankingScoreDataSize], zeroScoreData)
	}

	return out, nil
}

// wscSpotPassDataCache maps the MD5 hash referenced in a TaskSheet's <Url> to
// the exact encrypted bytes that hash was computed from, so
// handleWSCSpotPassData serves the same content handleWSCSpotPassFile just
// promised — previously each handler called encryptBossFile independently
// with its own random IV, so the hash and the served bytes never matched.
var wscSpotPassDataCache sync.Map

// realNintendoDataID queries Nintendo's still-live real BOSS tasksheet server
// for the DataId it assigns a given bossAppId/task/file combination. nn::boss
// appears to track a per-bossAppId expected DataId in the console's own local
// state (confirmed: Nico's real bossAppId "4m8Xme1wKgzwslTJ" resolves to a
// real, different DataId/TitleId on Nintendo's server than a fresh/unrelated
// bossAppId does) - serving a hardcoded placeholder regardless of bossAppId
// may be why real, previously-Nintendo-registered consoles fail where a
// fresh/never-used bossAppId doesn't. Falls back to false if the real server
// can't be reached (e.g. WAF), so the caller can use a placeholder instead.
func realNintendoDataID(bossAppID, taskID, fileName, rawQuery string) (string, bool) {
	// Verified 2026-09-19: Nintendo's answer is frozen (identical on repeat
	// queries, matches the archived shutdown-era tasksheets, same for DE/US),
	// so the country/lang query string is not part of the key.
	cacheKey := "tasksheet-dataid:" + bossAppID + "/" + taskID + "/" + fileName
	if v, ok := runtimeCacheGet(context.Background(), cacheKey); ok {
		if v == "" {
			return "", false // negative-cached recent failure
		}
		return v, true
	}
	target := fmt.Sprintf("https://npts.app.nintendo.net/p01/tasksheet/1/%s/%s/%s", bossAppID, taskID, fileName)
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	resp, err := realNintendoHTTPClient.Get(target)
	if err != nil {
		log.Printf("BOSS capture: real Nintendo DataId lookup failed: %v", err)
		runtimeCacheSet(context.Background(), cacheKey, "", realTitleIDNegativeTTL)
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("BOSS capture: real Nintendo DataId lookup status=%d", resp.StatusCode)
		runtimeCacheSet(context.Background(), cacheKey, "", realTitleIDNegativeTTL)
		return "", false
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", false
	}
	var sheet struct {
		Files struct {
			File struct {
				DataId string `xml:"DataId"`
			} `xml:"File"`
		} `xml:"Files"`
	}
	if err := xml.Unmarshal(body, &sheet); err != nil {
		log.Printf("BOSS capture: real Nintendo DataId parse failed: %v", err)
		return "", false
	}
	if sheet.Files.File.DataId == "" {
		return "", false
	}
	runtimeCacheSet(context.Background(), cacheKey, sheet.Files.File.DataId, 90*24*time.Hour)
	return sheet.Files.File.DataId, true
}

// handleWSCSpotPassFile serves a real-format single-File TaskSheet for WSC's
// own SpotPass file lookups (e.g. sp1_rnk/rankingdata.dat) — the actual
// request shape the console uses, bypassing the task-level listing entirely.
// The Url points back at our own /p01/data/wsc/... path (boss.nicochristmann.net),
// since npdi.cdn.pretendo.cc isn't redirected and wouldn't have our file.
func handleWSCSpotPassFile(w http.ResponseWriter, r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// /p01/tasksheet/:id/:bossAppId/:taskId/:fileName  (exactly 6 parts)
	if len(parts) != 6 || parts[0] != "p01" || parts[1] != "tasksheet" {
		return false
	}
	bossAppID, taskID, fileName := parts[3], parts[4], parts[5]
	// bossAppId is per-registration, not a fixed constant - see
	// handleWSCSpotPassTasksheet's comment. Match on taskID/fileName alone
	// and echo back whatever bossAppId the console actually used.
	if wscSpotPassFileNames[taskID] != fileName {
		return false
	}

	logBossRequest(r)

	clubCode, region := clubAndRegionForRequest(r)
	content, err := generateRankingData(clubCode, region)
	if err != nil {
		log.Printf("BOSS capture: generateRankingData failed, falling back to empty: %v", err)
		content = []byte{}
	}

	encrypted, err := encryptBossFile(content)
	if err != nil {
		log.Printf("BOSS capture: WSC spotpass file encrypt failed: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return true
	}
	hash := fmt.Sprintf("%x", md5.Sum(encrypted))
	bossDataStore(&wscSpotPassDataCache, hash, encrypted)

	dataID := "1"
	if real, ok := realNintendoDataID(bossAppID, taskID, fileName, r.URL.RawQuery); ok {
		dataID = real
		log.Printf("BOSS capture: using real Nintendo DataId=%s for bossAppId=%s", dataID, bossAppID)
	}

	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<TaskSheet>
  <TitleId>%s</TitleId>
  <TaskId>%s</TaskId>
  <ServiceStatus>open</ServiceStatus>
  <Files>
    <File>
      <Filename>%s</Filename>
      <DataId>%s</DataId>
      <Type>AppData</Type>
      <Url>https://boss.nicochristmann.net/p01/data/wsc/%s/%s/%s</Url>
      <Size>%d</Size>
      <Notify>
        <New></New>
        <LED>false</LED>
      </Notify>
    </File>
  </Files>
</TaskSheet>
`, wscTitleIDForCountry(r.URL.Query().Get("c")), taskID, fileName, dataID, taskID, fileName, hash, len(encrypted))

	log.Printf("BOSS capture: %s %s -> generated real-format TaskSheet + %s (%d bytes encrypted, bossAppId=%s club=%d region=%d)", r.Method, r.URL.Path, fileName, len(encrypted), bossAppID, clubCode, region)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Connection", "close") // see handleWSCSpotPassTasksheet's comment
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(xmlBody))
	return true
}

// handleWSCSpotPassData serves the actual encrypted rankingdata.dat bytes
// referenced by handleWSCSpotPassFile's injected <Url>.
func handleWSCSpotPassData(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/p01/data/wsc/") {
		return false
	}
	logBossRequest(r)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	hash := parts[len(parts)-1]

	var encrypted []byte
	if data, ok := bossDataLoad(&wscSpotPassDataCache, hash); ok {
		encrypted = data
	} else {
		// No matching TaskSheet fetch happened first (shouldn't normally
		// occur) - regenerate with no club/region filter rather than fail.
		content, err := generateRankingData(0, 0)
		if err != nil {
			content = []byte{}
		}
		var encErr error
		encrypted, encErr = encryptBossFile(content)
		if encErr != nil {
			log.Printf("BOSS capture: WSC spotpass data encrypt failed: %v", encErr)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return true
		}
	}

	log.Printf("BOSS capture: %s %s -> served %d bytes", r.Method, r.URL.Path, len(encrypted))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Connection", "close") // see handleWSCSpotPassTasksheet's comment
	w.WriteHeader(http.StatusOK)
	w.Write(encrypted)
	return true
}

// wiiuSysMsgTasks: the Wii U Home Menu's own always-polled, generic system
// announcement tasks (TitleId 000500101004d100) - independent of any specific
// game, unlike WSC's own tasks above. Real format confirmed 2026-08-24 by
// decrypting a genuine 2023 Nintendo eShop-closure message recovered from
// PretendoNetwork/BOSS's own seed data with our own boss_keys.bin (valid
// HMAC). Content is admin-composed via relay-admin's wiiu_system_messages
// table (see /rvt/admin/spotpass-wiiu/), not synthesized here.
var wiiuSysMsgTasks = map[string]bool{
	"sysmsg1": true,
	"sysmsg2": true,
}

var wiiuSysMsgDataCache sync.Map

// missedCallsHashToPID maps a missedCallsSysMsgRow's own content hash to the
// player it's for, so handleWiiUSysMsgData can clear that player's
// missed_calls only once the console actually fetches the real file bytes -
// not merely lists it in the tasksheet, the same real-fetch-vs-just-listed
// distinction pendingSwapdoodleNote's own doc comment already establishes
// elsewhere in this file for exactly this reason (a premature "mark
// delivered" on the list step alone previously made a later real fetch look
// like nothing was ever new).
var missedCallsHashToPID sync.Map

// wiiuSysMsgEncodedCache memoizes the per-poll-invariant encode result
// (hash/size/DataId) for a given (message id, resolved inner-TitleId) pair -
// see encodeWiiUSysMsgFile's doc comment for why this must never be
// recomputed on every poll.
var wiiuSysMsgEncodedCache sync.Map

type wiiuSysMsgRow struct {
	id           int
	subject      string
	body         string
	titleID      string
	highPriority bool
	region       string
	createdAt    time.Time
	// personalPID is set only for a synthetic per-player row (e.g.
	// missedCallsSysMsgRow); 0 for every broadcast admin message. Lets
	// handleWiiUSysMsgTasksheet record which hash belongs to which player
	// without inferring it from the id's range.
	personalPID int64
}

func activeWiiUSysMsgs() []wiiuSysMsgRow {
	rows, err := db.Query(`SELECT id, subject, body, title_id, high_priority, region, created_at FROM wiiu_system_messages WHERE active = true ORDER BY id ASC`)
	if err != nil {
		log.Printf("wiiu sysmsg: query failed: %v", err)
		return nil
	}
	defer rows.Close()
	var out []wiiuSysMsgRow
	for rows.Next() {
		var m wiiuSysMsgRow
		if err := rows.Scan(&m.id, &m.subject, &m.body, &m.titleID, &m.highPriority, &m.region, &m.createdAt); err == nil {
			out = append(out, m)
		}
	}
	return out
}

// wiiuSysMsgEncoded is the cached, poll-invariant result of encoding one
// message's <File> entry.
type wiiuSysMsgEncoded struct {
	hash   string
	size   int
	dataID int64
}

// encodeWiiUSysMsgFile builds (and caches) the gzip+BOSS-encrypted bytes for
// one message as actually embedded in a <File> entry, plus its DataId.
// resolvedTitleID is the message's final inner <Message><TitleId> (after
// handleWiiUSysMsgTasksheet/handle3DSSysMsgTasksheet's home-menu-placeholder
// override), since that can vary the encoded bytes by requesting console
// region even for the same DB row.
//
// MUST be cached per (m.id, resolvedTitleID), not recomputed on every single
// TaskSheet poll: this task is polled every few seconds by a connected
// console, and both encryptBossFile's random IV (-> a brand-new MD5 hash/Url
// every call) and the previous time.Now()-based DataId changed on literally
// every poll even though the message's actual content never changed. Real
// Nintendo's own server returns a stable DataId/hash for unchanged content
// (confirmed by real consoles round-tripping an If-None-Match/ETag that
// matches a prior response). Presenting what looks like a brand-new,
// never-before-seen message several times a minute for the same still-active
// announcement is a far more likely cause of the Notifications app hanging
// than any inner-XML field, since the console has no reason to expect the
// same announcement to keep re-arriving as "new" - confirmed still freezing
// live 2026-11-27 even after the WoodLink src_title_id fix. DataId itself is
// derived from the message's own created_at (not time.Now()), so it's stable
// across restarts too, while still satisfying the large/ever-increasing
// constraint from handleWiiUSysMsgTasksheet's original DataId comment.
func encodeWiiUSysMsgFile(platform string, m wiiuSysMsgRow, resolvedTitleID string) (wiiuSysMsgEncoded, error) {
	// platform disambiguates wiiu_system_messages from n3ds_system_messages -
	// both tables have their own independent `id` sequence, so e.g. Wii U
	// message id=1 and 3DS message id=1 must not share a cache entry.
	key := fmt.Sprintf("%s:%d:%s", platform, m.id, resolvedTitleID)
	if v, ok := wiiuSysMsgEncodedCache.Load(key); ok {
		return v.(wiiuSysMsgEncoded), nil
	}

	msg := m
	msg.titleID = resolvedTitleID
	innerXML := buildWiiUMessageXML(msg)
	compressed, err := gzipBytes(innerXML)
	if err != nil {
		return wiiuSysMsgEncoded{}, fmt.Errorf("gzip: %w", err)
	}
	encrypted, err := encryptBossFile(compressed)
	if err != nil {
		return wiiuSysMsgEncoded{}, fmt.Errorf("encrypt: %w", err)
	}
	hash := fmt.Sprintf("%x", md5.Sum(encrypted))
	bossDataStore(&wiiuSysMsgDataCache, hash, encrypted)

	// * DataId must double as the Filename (see handleWiiUSysMsgTasksheet's
	// * comment: every genuine example, e.g. DataId 56957 -> Filename
	// * "0000de7d", has Filename = hex(DataId) exactly), so it must fit in
	// * Filename's 8 hex digits (uint32 range, < 0x100000000 ~ 4.29e9) -
	// * the previous time.Now().Unix()*1000 formula was ~13 digits, far
	// * past that range, so %08x on it produced a Filename that was NOT
	// * hex(DataId) at all once truncated/widened - exactly the mismatch
	// * from every real example, and a likely cause of the still-unresolved
	// * Notifications freeze. A fixed offset well above any DataId used
	// * during early small-id testing (see "must be large" in the git
	// * history of this line) plus the message's own ever-increasing
	// * serial id keeps this comfortably inside uint32 range for millions
	// * of messages while staying stable across restarts and distinct per
	// * (platform, id).
	enc := wiiuSysMsgEncoded{
		hash:   hash,
		size:   len(encrypted),
		dataID: 1000000 + int64(m.id),
	}
	wiiuSysMsgEncodedCache.Store(key, enc)
	return enc, nil
}

// wiiuHomeMenuTitleIDs are the known Home Menu self-referential TitleId
// variants (JPN/USA/EUR) - used to detect a message that's still at the DB
// column's generic placeholder default so its region can be corrected per
// requesting console, vs. one an admin deliberately set to reference a
// specific game (which must NOT be touched).
var wiiuHomeMenuTitleIDs = map[string]bool{
	"000500101004d000": true,
	"000500101004d100": true,
	"000500101004d200": true,
}

// wiiuRegionFromTaskSheetTitleID derives a region code from the outer
// TaskSheet TitleId real Nintendo returns for a given bossAppId - confirmed
// live 2026-08-24 that this differs by console region (a EUR console got
// ...d200, a NA one got ...d100) and is fixed per-bossAppId regardless of
// any request attribute. Only the Wii U USA/EUR split is confirmed; JPN
// (...d000) is an unconfirmed guess by the same pattern. Returns "" (unknown)
// for anything else, which callers treat as "don't filter out" rather than
// silently hiding messages because of an unrecognized/new TitleId variant.
func wiiuRegionFromTaskSheetTitleID(titleID string) string {
	switch {
	case strings.HasSuffix(titleID, "d000"):
		return "JPN"
	case strings.HasSuffix(titleID, "d100"):
		return "USA"
	case strings.HasSuffix(titleID, "d200"):
		return "EUR"
	default:
		return ""
	}
}

// regionMatches reports whether a message's configured region (empty = all
// regions) should be shown to a console detected as consoleRegion (empty =
// unknown/undetected, which matches everything rather than hiding messages
// on a failed lookup).
func regionMatches(messageRegion, consoleRegion string) bool {
	return messageRegion == "" || consoleRegion == "" || messageRegion == consoleRegion
}

// buildWiiUMessageXML builds the real <Message> inner XML format - see
// reference_wiiu_sysmsg_format memory / the genuine decrypted example this
// mirrors field-for-field.
//
// Links must NOT be left empty even when LinkType is NONE - the one genuine
// decrypted example we have (the real 2023 eShop-closure notice) also has
// LinkType NONE, but its <Links> still carries a populated <WoodLink>/
// <OliveLink> pair. Every real message we sent before this fix left <Links>
// completely empty, which is the one field that structurally diverged from
// every known genuine example - a plausible cause of the Notifications app
// hanging while loading the message list (built into an internal link
// record per-message regardless of LinkType, rather than only when a link
// is actually followed). Confirmed live 2026-08-25 that the app hangs on
// load for a message sent with these fields empty.
// wiiuWoodLinkSrcTitleID is the WoodLink "launcher_type=info" parameter's
// src_title_id - confirmed by decrypting all 5 real messages from
// PretendoNetwork/BOSS's seed data (not just the one eShop-closure example
// reference_wiiu_sysmsg_format memory was originally built from) with our
// own boss_keys.bin (all 5 HMACs valid): this value is IDENTICAL across
// every message regardless of that message's own <TitleId> (one real
// example has <TitleId>000500101004d100</TitleId> right next to
// src_title_id=000500101004d000 - a different value, not a region variant
// of the message's own title) and regardless of console region. Previously
// this code substituted m.titleID (the message's own, possibly
// region-corrected title) here instead, which diverges from every genuine
// sample and is a plausible cause of the Notifications app hanging on a
// console whose region makes m.titleID differ from this fixed sentinel.
const wiiuWoodLinkSrcTitleID = "000500101004d000"

func buildWiiUMessageXML(m wiiuSysMsgRow) []byte {
	highPriority := "false"
	if m.highPriority {
		highPriority = "true"
	}
	xmlBody := fmt.Sprintf(`<Message>
  <MajorVersion>1</MajorVersion>
  <MinorVersion>1</MinorVersion>
  <MessageId>%d</MessageId>
  <UpdateTime>%s</UpdateTime>
  <Language></Language>
  <HighPriority>%s</HighPriority>
  <TitleId>%s</TitleId>
  <Subject>%s</Subject>
  <Body>%s</Body>
  <LinkType>NONE</LinkType>
  <Links>
    <WoodLink>
      <Parameter>launcher_type=info&amp;scene=top&amp;src_title_id=%s&amp;version=1.0.0</Parameter>
    </WoodLink>
    <OliveLink>
      <Parameter>%s,FFFFFFFF</Parameter>
    </OliveLink>
  </Links>
  <OptoutType>NEVER</OptoutType>
  <ForceNotify>false</ForceNotify>
</Message>
`, m.id, time.Now().UTC().Format("2006-01-02T15:04:05-0700"), highPriority, m.titleID, xmlEscapeMessage(m.subject), xmlEscapeMessage(m.body), wiiuWoodLinkSrcTitleID, m.titleID)
	return []byte(xmlBody)
}

// xmlEscapeMessage escapes Subject/Body text the same way every genuine
// decrypted sysmsg example does: besides the usual &<>'" metacharacters,
// every non-ASCII character (em dash, curly quote, trademark symbol,
// bullet, etc.) is a decimal numeric character reference, e.g. U+2019
// (RIGHT SINGLE QUOTATION MARK) as "&#8217;", never a raw UTF-8 byte
// sequence - confirmed across multiple real BOSS-seeded messages decrypted
// with our own boss_keys.bin (e.g. "Don&#8217;t", "amiibo&#8482;",
// "&#8220;...&#8221;", "&#8226;" bullets). A message typed with a smart
// quote or em dash (common from pasted text) previously reached the console
// as raw UTF-8, a byte form Nintendo's own server never produces - a
// plausible cause of a parse/render hang if nn::boss's text pipeline
// doesn't expect raw multi-byte UTF-8 there.
func xmlEscapeMessage(s string) string {
	var buf bytes.Buffer
	for _, r := range s {
		switch r {
		case '&':
			buf.WriteString("&amp;")
		case '<':
			buf.WriteString("&lt;")
		case '>':
			buf.WriteString("&gt;")
		case '\'':
			buf.WriteString("&#39;")
		case '"':
			buf.WriteString("&#34;")
		default:
			if r < 0x80 {
				buf.WriteRune(r)
			} else {
				fmt.Fprintf(&buf, "&#%d;", r)
			}
		}
	}
	return buf.String()
}

func gzipBytes(content []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(content); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// isWiiUBossUserAgent distinguishes Wii U from 3DS BOSS requests. Confirmed
// from real captured headers: Wii U's boss sysmodule sends a User-Agent
// prefixed "PBOSU-", 3DS's sends "PBOS-" (no U). Needed because sysmsg1/
// sysmsg2 are task names shared by both platforms (see
// handle3DSSysMsgTasksheet) - without this, the Wii U handler (checked
// first) intercepts real 3DS requests too, since it previously matched on
// task name alone.
func isWiiUBossUserAgent(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("User-Agent"), "PBOSU-")
}

// missedWiiUChatCall summarizes one caller's missed Wii U Chat calls to some
// target PID.
type missedWiiUChatCall struct {
	callerPID int64
	count     int
	lastAt    time.Time
}

// missedWiiUChatCalls queries wiiu-chat-secure's own missed_calls table
// (same Postgres database, PN_WUC_POSTGRES_URI) grouped by caller, plus the
// most recent call's own timestamp across every caller.
func missedWiiUChatCalls(pid int64) ([]missedWiiUChatCall, time.Time) {
	rows, err := db.Query(`SELECT caller_pid, COUNT(*), MAX(called_at) FROM missed_calls WHERE target_pid = $1 GROUP BY caller_pid ORDER BY MAX(called_at) DESC`, pid)
	if err != nil {
		log.Printf("missed calls sysmsg: query failed: %v", err)
		return nil, time.Time{}
	}
	defer rows.Close()
	var out []missedWiiUChatCall
	var maxAt time.Time
	for rows.Next() {
		var c missedWiiUChatCall
		if err := rows.Scan(&c.callerPID, &c.count, &c.lastAt); err != nil {
			continue
		}
		out = append(out, c)
		if c.lastAt.After(maxAt) {
			maxAt = c.lastAt
		}
	}
	return out, maxAt
}

// wiiUChatCallerName resolves a caller's display name the same way
// loadBadgeArcadeCreatorSet does for creator sets.
func wiiUChatCallerName(pid int64) string {
	var name string
	db.QueryRow(`SELECT COALESCE(NULLIF((SELECT mii_name FROM mii_names WHERE pid = $1), ''),
		NULLIF((SELECT pnid FROM pnid_cache WHERE pid = $1), ''), 'Someone')`, pid).Scan(&name)
	if name == "" {
		return "Someone"
	}
	return name
}

// missedCallsSysMsgIDBase keeps this synthetic row's id (and so
// encodeWiiUSysMsgFile's DataId, 1000000+id, and <MessageId> itself, which
// embeds m.id raw - see buildWiiUMessageXML) in a range that can never
// collide with wiiu_system_messages' own small SERIAL ids, while staying
// well under not just the uint32/8-hex-digit Filename ceiling but INT32_MAX
// (2,147,483,647) too. The id used to be based at 2,000,000,000 with a
// 0-999,999,999 hash offset on top, landing above INT32_MAX (and so
// negative once DataId/MessageId are read back as signed 32-bit, which
// nn::boss/the Notifications app apparently does) for roughly half of all
// possible hashes - plausibly why a missed-call notice specifically (never
// the broadcast admin messages, whose ids are tiny SERIALs) could freeze the
// Notifications app on open. 100,000,000 + a 0-999,999,999 offset tops out
// at 1,099,999,999, and dataID (+1,000,000 on top of that) at
// 1,100,999,999 - comfortably positive in signed 32-bit, still nowhere near
// any real SERIAL id.
const missedCallsSysMsgIDBase = 100_000_000

// missedCallsSysMsgRow builds a synthetic, per-player wiiuSysMsgRow
// summarizing calls to pid missed via Wii U Chat, or false if there are
// none right now.
//
// Keyed by (pid, the latest missed call's own called_at) rather than a
// separately tracked "last delivered" cursor: this id - and so
// encodeWiiUSysMsgFile's DataId/Filename derived from it - stays stable as
// long as this player's missed-call set hasn't changed (no new call, none
// cleared via wiiu-chat-secure's own GetMissedCalls flow), and only changes
// when it actually has. That matches the exact "stable while unchanged,
// changes only when genuinely new" property encodeWiiUSysMsgFile's own
// DataId comment and n3dsNewsSerial both document needing - get it wrong
// and a console either re-shows an unchanged notification forever (the
// serial/DataId bugs fixed above) or never notices a real new one.
func missedCallsSysMsgRow(pid int64) (wiiuSysMsgRow, bool) {
	calls, maxAt := missedWiiUChatCalls(pid)
	if len(calls) == 0 {
		return wiiuSysMsgRow{}, false
	}
	var names []string
	total := 0
	for _, c := range calls {
		name := wiiUChatCallerName(c.callerPID)
		if c.count > 1 {
			name = fmt.Sprintf("%s (x%d)", name, c.count)
		}
		names = append(names, name)
		total += c.count
	}
	plural := "call"
	if total != 1 {
		plural = "calls"
	}

	h := sha256.Sum256([]byte(fmt.Sprintf("missedcalls|%d|%d", pid, maxAt.Unix())))
	id := missedCallsSysMsgIDBase + int(binary.BigEndian.Uint32(h[:4])%1_000_000_000)

	return wiiuSysMsgRow{
		id:          id,
		subject:     "Missed Wii U Chat calls",
		body:        fmt.Sprintf("You missed %d %s on Wii U Chat:\n%s", total, plural, strings.Join(names, "\n")),
		titleID:     "000500101004d100",
		createdAt:   maxAt,
		personalPID: pid,
	}, true
}

// handleWiiUSysMsgTasksheet serves real-format TaskSheets for sysmsg1/sysmsg2
// backed by relay-admin's wiiu_system_messages table. Handles both the
// task-level request (lists every active message) and the file-level request
// (a single matching <File> entry), mirroring handleWSCSpotPassTasksheet/
// handleWSCSpotPassFile's two-tier pattern.
func handleWiiUSysMsgTasksheet(w http.ResponseWriter, r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 || len(parts) > 6 || parts[0] != "p01" || parts[1] != "tasksheet" {
		return false
	}
	// * sysmsg1/sysmsg2 are shared task names between Wii U and 3DS (see
	// * handle3DSSysMsgTasksheet) - confirmed live 2026-08-24 that without a
	// * platform check here, a real 3DS request got served the Wii U table's
	// * content instead, since this handler is checked first and previously
	// * matched on task name alone. Wii U's BOSS user agent is "PBOSU-...",
	// * 3DS's is "PBOS-..." (no U) - reliable since it's baked into each
	// * platform's own boss sysmodule, unlike bossAppId which can vary.
	if !isWiiUBossUserAgent(r) {
		return false
	}
	taskID := parts[4]
	if !wiiuSysMsgTasks[taskID] {
		return false
	}
	logBossRequest(r)

	var requestedFile string
	if len(parts) == 6 {
		requestedFile = parts[5]
	}

	msgs := activeWiiUSysMsgs()
	var fileEntries strings.Builder
	bossAppID := parts[3]
	// * titleID here is the OUTER <TaskSheet><TitleId> - this identifies the
	// * requesting console/bossAppId itself (region-specific, confirmed fixed
	// * per-bossAppId regardless of request content - see
	// * lookupRealWiiUTaskSheetTitleID's comment), NOT what each message is
	// * about. Distinct from each message's own m.titleID, which is the INNER
	// * <Message><TitleId> (e.g. "this announcement concerns Wii Sports
	// * Club") and correctly varies per message - previously these two were
	// * conflated by reassigning this same variable from m.titleID in the
	// * loop below, which used one console's real region value as a stand-in
	// * for a completely different field.
	titleID := wiiuSysMsgDefaultTitleID(r)
	if real, ok := lookupRealWiiUTaskSheetTitleID(bossAppID, taskID); ok {
		titleID = real
	}
	consoleRegion := wiiuRegionFromTaskSheetTitleID(titleID)
	filtered := msgs[:0]
	for _, m := range msgs {
		if regionMatches(m.region, consoleRegion) {
			filtered = append(filtered, m)
		}
	}
	msgs = filtered

	// * Personalized per-player row, not region-filtered (region filtering
	// * above is purely for the broadcast admin messages) - appended once
	// * the real per-request PID is known, so it rides through the exact
	// * same encode/cache/Filename/DataId pipeline as every broadcast
	// * message below rather than a separate one.
	if pid, ok := pidFromWiiUBossUserAgent(r); ok {
		if mc, ok := missedCallsSysMsgRow(pid); ok {
			msgs = append(msgs, mc)
		}
	}

	// * Previously renumbered Filename by position (1, 2, 3, ...) to dodge a
	// * 2026-08-25 crash from a raw-DB-id gap after region filtering, but
	// * that left Filename completely decoupled from DataId - every genuine
	// * example (e.g. DataId 56957 -> Filename "0000de7d") has Filename =
	// * hex(DataId) exactly, so a mismatched pair here was itself a
	// * plausible cause of the still-unresolved Notifications freeze.
	// * encodeWiiUSysMsgFile's own DataId is now a small, stable,
	// * ever-increasing value derived from the message's serial id (not a
	// * raw DB id straight off the row, and not the oversized former
	// * timestamp-based value either), so deriving Filename from it here
	// * keeps the two in lockstep without reintroducing the position-based
	// * gap risk - a message being filtered out for another console's
	// * region just never appears in that console's list at all, the same
	// * as every genuine example's own non-contiguous DataId gaps.
	for _, m := range msgs {
		// * The genuine 2023 eShop-closure example's inner <Message><TitleId>
		// * is Home Menu's own self-referential id, matching the outer
		// * TaskSheet exactly - and that's region-specific (confirmed live
		// * 2026-08-25: a EUR console's own Home Menu id is ...d200, a NA
		// * one's is ...d100, not interchangeable). A message left at the
		// * DB column's generic Home-Menu-placeholder default would silently
		// * embed the WRONG region's self-id for any console whose region
		// * doesn't match that hardcoded default - only override the known
		// * generic placeholders here, not a deliberately custom title_id
		// * (e.g. referencing a specific game like Wii Sports Club), which
		// * an admin may have set intentionally and which isn't a self-id at
		// * all.
		if wiiuHomeMenuTitleIDs[m.titleID] {
			m.titleID = titleID
		}

		enc, err := encodeWiiUSysMsgFile("wiiu", m, m.titleID)
		if err != nil {
			log.Printf("wiiu sysmsg: encode failed for message %d: %v", m.id, err)
			continue
		}
		if m.personalPID != 0 {
			missedCallsHashToPID.Store(enc.hash, m.personalPID)
		}

		filename := fmt.Sprintf("%08x", enc.dataID)
		if requestedFile != "" && requestedFile != filename {
			continue
		}

		fileEntries.WriteString(fmt.Sprintf(`    <File>
      <Filename>%s</Filename>
      <DataId>%d</DataId>
      <Type>Message</Type>
      <Url>https://boss.nicochristmann.net/p01/data/sysmsg/%s</Url>
      <Size>%d</Size>
      <Notify>
        <New>app,account</New>
        <LED>false</LED>
      </Notify>
    </File>
`, filename, enc.dataID, enc.hash, enc.size))
	}

	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<TaskSheet>
  <TitleId>%s</TitleId>
  <TaskId>%s</TaskId>
  <ServiceStatus>open</ServiceStatus>
  <Files>
%s  </Files>
</TaskSheet>
`, titleID, taskID, fileEntries.String())

	log.Printf("BOSS capture: %s %s -> WiiU sysmsg TaskSheet (%d active message(s))", r.Method, r.URL.Path, len(msgs))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(xmlBody))
	return true
}

// handleWiiUSysMsgData serves the actual encrypted system-message bytes
// referenced by handleWiiUSysMsgTasksheet's injected <Url>.
func handleWiiUSysMsgData(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/p01/data/sysmsg/") {
		return false
	}
	logBossRequest(r)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	hash := parts[len(parts)-1]

	encrypted, ok := bossDataLoad(&wiiuSysMsgDataCache, hash)
	if !ok {
		http.NotFound(w, r)
		return true
	}

	log.Printf("BOSS capture: %s %s -> served %d bytes", r.Method, r.URL.Path, len(encrypted))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	w.Write(encrypted)

	// Only now, on the actual file fetch - not the tasksheet listing step
	// above, which a console can repeat without ever following up (see
	// missedCallsHashToPID's doc comment) - clear this player's missed
	// calls, so the next poll's query naturally comes back empty and stops
	// serving this notification, without a separate "already delivered"
	// cursor to keep in sync.
	if pid, ok := missedCallsHashToPID.Load(hash); ok {
		if _, err := db.Exec(`DELETE FROM missed_calls WHERE target_pid = $1`, pid); err != nil {
			log.Printf("missed calls sysmsg: clear failed for PID=%d: %v", pid, err)
		} else {
			log.Printf("missed calls sysmsg: cleared missed_calls for PID=%d after real fetch", pid)
			missedCallsHashToPID.Delete(hash)
		}
	}
	return true
}

// n3dsSysMsgTasks: the 3DS's own equivalent generic system-message channel,
// independent of any specific game - confirmed live 2026-08-24 by querying
// Pretendo's real BOSS server directly with bossAppIds recovered from
// PretendoNetwork/BOSS's own list-known-boss-apps.ts registry (real, open,
// currently-empty TaskSheets for both). Unlike Wii U (2 tasks, 1 TitleId),
// 3DS has a THIRD task (sysmsg3) and TWO known TitleId/bossAppId pairs
// (likely region variants, both under the 0004003... 3DS system-applet
// category) - see reference_wiiu_sysmsg_format memory. The inner <Message>
// format itself has not been independently confirmed for 3DS specifically
// (no genuine decrypted 3DS example exists, unlike Wii U's) - reusing the
// same schema is a reasonable bet given it's the same shared BOSS/system-
// message infrastructure, but treat it as unverified until tested live.
var n3dsSysMsgTasks = map[string]bool{
	"sysmsg1": true,
	"sysmsg2": true,
	"sysmsg3": true,
}

// n3dsHomeMenuTitleIDs are the known real 3DS sysmsg bossAppId TitleIds
// (see lookupRealWiiUTaskSheetTitleID) - see wiiuHomeMenuTitleIDs' comment,
// same purpose for the 3DS side.
var n3dsHomeMenuTitleIDs = map[string]bool{
	"000400300000a102": true,
	"000400300000b102": true,
}

func active3DSSysMsgs() []wiiuSysMsgRow {
	rows, err := db.Query(`SELECT id, subject, body, title_id, high_priority, region, created_at FROM n3ds_system_messages WHERE active = true ORDER BY id ASC`)
	if err != nil {
		log.Printf("3ds sysmsg: query failed: %v", err)
		return nil
	}
	defer rows.Close()
	var out []wiiuSysMsgRow
	for rows.Next() {
		var m wiiuSysMsgRow
		if err := rows.Scan(&m.id, &m.subject, &m.body, &m.titleID, &m.highPriority, &m.region, &m.createdAt); err == nil {
			out = append(out, m)
		}
	}
	return out
}

// handle3DSSysMsgTasksheet mirrors handleWiiUSysMsgTasksheet exactly, backed
// by n3ds_system_messages instead. Shares wiiuSysMsgDataCache/
// handleWiiUSysMsgData for the actual content bytes - the cache is keyed by
// content hash, so there's no cross-platform collision risk.
func handle3DSSysMsgTasksheet(w http.ResponseWriter, r *http.Request) bool {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 || len(parts) > 6 || parts[0] != "p01" || parts[1] != "tasksheet" {
		return false
	}
	// * See handleWiiUSysMsgTasksheet's comment - sysmsg1/sysmsg2 are shared
	// * task names between platforms, must gate on User-Agent.
	if isWiiUBossUserAgent(r) {
		return false
	}
	taskID := parts[4]
	if !n3dsSysMsgTasks[taskID] {
		return false
	}
	logBossRequest(r)

	var requestedFile string
	if len(parts) == 6 {
		requestedFile = parts[5]
	}

	msgs := active3DSSysMsgs()
	var fileEntries strings.Builder
	bossAppID := parts[3]
	// * See handleWiiUSysMsgTasksheet's comment - outer TaskSheet TitleId is
	// * the requesting bossAppId's own identity, distinct from each message's
	// * inner m.titleID.
	titleID := "000400300000a102"
	if real, ok := lookupRealWiiUTaskSheetTitleID(bossAppID, taskID); ok {
		titleID = real
	}
	// * 3DS TitleIds don't follow the Wii U d000/d100/d200 region-suffix
	// * pattern (confirmed real ones end in a102/b102 instead), so this
	// * always returns "" (unknown) for 3DS today - regionMatches treats
	// * unknown as "show everything", which is the safe default until a 3DS
	// * region scheme is actually confirmed. Reused rather than duplicated so
	// * both platforms share one place to update if that changes.
	consoleRegion := wiiuRegionFromTaskSheetTitleID(titleID)
	filtered := msgs[:0]
	for _, m := range msgs {
		if regionMatches(m.region, consoleRegion) {
			filtered = append(filtered, m)
		}
	}
	msgs = filtered

	// * See handleWiiUSysMsgTasksheet's comment - Filename must be hex(DataId)
	// * exactly, derived from encodeWiiUSysMsgFile's own stable DataId, not a
	// * separately renumbered position.
	for _, m := range msgs {
		// * See handleWiiUSysMsgTasksheet's comment - correct a message still
		// * at the generic placeholder default to the actual requesting
		// * console's own real self-id, without touching a deliberately
		// * custom title_id.
		if n3dsHomeMenuTitleIDs[m.titleID] {
			m.titleID = titleID
		}

		enc, err := encodeWiiUSysMsgFile("3ds", m, m.titleID)
		if err != nil {
			log.Printf("3ds sysmsg: encode failed for message %d: %v", m.id, err)
			continue
		}

		filename := fmt.Sprintf("%08x", enc.dataID)
		if requestedFile != "" && requestedFile != filename {
			continue
		}

		fileEntries.WriteString(fmt.Sprintf(`    <File>
      <Filename>%s</Filename>
      <DataId>%d</DataId>
      <Type>Message</Type>
      <Url>https://boss.nicochristmann.net/p01/data/sysmsg/%s</Url>
      <Size>%d</Size>
      <Notify>
        <New>app,account</New>
        <LED>false</LED>
      </Notify>
    </File>
`, filename, enc.dataID, enc.hash, enc.size))
	}

	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<TaskSheet>
  <TitleId>%s</TitleId>
  <TaskId>%s</TaskId>
  <ServiceStatus>open</ServiceStatus>
  <Files>
%s  </Files>
</TaskSheet>
`, titleID, taskID, fileEntries.String())

	log.Printf("BOSS capture: %s %s -> 3DS sysmsg TaskSheet (%d active message(s))", r.Method, r.URL.Path, len(msgs))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(xmlBody))
	return true
}

// handleHPPCapture logs one line per request (method, path, Host - which is
// what tells us whether the real per-game hostname survives the DNS-only
// redirect as expected) - see clientTag's doc comment for why this no
// longer writes a per-request file. Always responds 200 with an empty body;
// we don't yet know the real HPP wire format so there's nothing meaningful
// to serve.
func handleHPPCapture(w http.ResponseWriter, r *http.Request) {
	reqBody, _ := io.ReadAll(r.Body)
	log.Printf("HPP capture: %s %s %s Host=%s bodyBytes=%d", clientTag(r), r.Method, r.URL.Path, r.Host, len(reqBody))
	w.WriteHeader(http.StatusOK)
}

// connTestPage is the exact real conntest.nintendowifi.net/test.html content (from
// ToadKing/nintendo_dwc_emulator, which preserved the real Nintendo response) - the
// system periodically (every ~5 minutes) fetches this to decide whether internet
// connectivity is available at all, independent of and before any game-specific
// online feature. http:C's generic substring redirect already turns
// "conntest.nintendowifi.net" into "conntest.nicochristmann.net" for us, but
// nothing served real content there yet, so it fell through to the generic
// pretendo.cc reversal proxy and (apparently) timed out - which the system reads as
// "no internet", blocking online features and retrying every 5 minutes.
const connTestPage = `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd"><html><head><title>HTML Page</title></head><body bgcolor="#FFFFFF">This is test.html page</body></html>`

func handleConnTest(w http.ResponseWriter, r *http.Request) {
	log.Printf("conntest: %s %s from %s", r.Method, r.URL.Path, realIP(r))
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("X-Organization", "Nintendo")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(connTestPage))
}

// nintendoBase64Decode/Encode implement Nintendo's custom base64 alphabet used on all
// NASC ac/ fields: '+' -> '.', '/' -> '-', '=' -> '*'.
func nintendoBase64Decode(s string) ([]byte, error) {
	s = strings.NewReplacer(".", "+", "-", "/", "*", "=").Replace(s)
	return base64.StdEncoding.DecodeString(s)
}

func nintendoBase64Encode(b []byte) string {
	s := base64.StdEncoding.EncodeToString(b)
	return strings.NewReplacer("+", ".", "/", "-", "=", "*").Replace(s)
}

// ctrLFCSPubModulus is Nintendo's own hardcoded RSA-2048 public key (modulus,
// exponent 65537) used to sign every 3DS's LocalFriendCodeSeed_B - the basis of
// the "fcdcert" field every NASC request carries. This is Nintendo's own public
// key, not a secret - it's baked into every 3DS's friends module and has been
// extracted/republished across the homebrew community for years (this exact
// constant matches PretendoNetwork/account's nintendo-certificate.ts).
var ctrLFCSPubModulus = new(big.Int).SetBytes([]byte{
	0x00, 0xA3, 0x75, 0x9A, 0x35, 0x46, 0xCF, 0xA7, 0xFE, 0x30, 0xEC, 0x55,
	0xA1, 0xB6, 0x4E, 0x08, 0xE9, 0x44, 0x9D, 0x0C, 0x72, 0xFC, 0xD1, 0x91,
	0xFD, 0x61, 0x0A, 0x28, 0x89, 0x75, 0xBC, 0xE6, 0xA9, 0xB2, 0x15, 0x56,
	0xE9, 0xC7, 0x67, 0x02, 0x55, 0xAD, 0xFC, 0x3C, 0xEE, 0x5E, 0xDB, 0x78,
	0x25, 0x9A, 0x4B, 0x22, 0x1B, 0x71, 0xE7, 0xE9, 0x51, 0x5B, 0x2A, 0x67,
	0x93, 0xB2, 0x18, 0x68, 0xCE, 0x5E, 0x5E, 0x12, 0xFF, 0xD8, 0x68, 0x06,
	0xAF, 0x31, 0x8D, 0x56, 0xF9, 0x54, 0x99, 0x02, 0x34, 0x6A, 0x17, 0xE7,
	0x83, 0x74, 0x96, 0xA0, 0x5A, 0xAF, 0x6E, 0xFD, 0xE6, 0xBE, 0xD6, 0x86,
	0xAA, 0xFD, 0x7A, 0x65, 0xA8, 0xEB, 0xE1, 0x1C, 0x98, 0x3A, 0x15, 0xC1,
	0x7A, 0xB5, 0x40, 0xC2, 0x3D, 0x9B, 0x7C, 0xFD, 0xD4, 0x63, 0xC5, 0xE6,
	0xDE, 0xB7, 0x78, 0x24, 0xC6, 0x29, 0x47, 0x33, 0x35, 0xB2, 0xE9, 0x37,
	0xE0, 0x54, 0xEE, 0x9F, 0xA5, 0x3D, 0xD7, 0x93, 0xCA, 0x3E, 0xAE, 0x4D,
	0xB6, 0x0F, 0x5A, 0x11, 0xE7, 0x0C, 0xDF, 0xBA, 0x03, 0xB2, 0x1E, 0x2B,
	0x31, 0xB6, 0x59, 0x06, 0xDB, 0x5F, 0x94, 0x0B, 0xF7, 0x6E, 0x74, 0xCA,
	0xD4, 0xAB, 0x55, 0xD9, 0x40, 0x05, 0x8F, 0x10, 0xFE, 0x06, 0x05, 0x0C,
	0x81, 0xBB, 0x42, 0x21, 0x90, 0xBA, 0x4F, 0x5C, 0x53, 0x82, 0xE1, 0xE1,
	0x0F, 0xBC, 0x94, 0x9F, 0x60, 0x69, 0x5D, 0x13, 0x03, 0xAA, 0xE2, 0xE0,
	0xC1, 0x08, 0x42, 0x4C, 0x20, 0x0B, 0x9B, 0xAA, 0x55, 0x2D, 0x55, 0x27,
	0x6E, 0x24, 0xE5, 0xD6, 0x04, 0x57, 0x58, 0x8F, 0xF7, 0x5F, 0x0C, 0xEC,
	0x81, 0x9F, 0x6D, 0x2D, 0x28, 0xF3, 0x10, 0x55, 0xF8, 0x3B, 0x76, 0x62,
	0xD4, 0xE4, 0xA6, 0x93, 0x69, 0xB5, 0xDA, 0x6B, 0x40, 0x23, 0xAF, 0x07,
	0xEB, 0x9C, 0xBF, 0xA9, 0xC9,
})

var ctrLFCSPubKey = &rsa.PublicKey{N: ctrLFCSPubModulus, E: 65537}

// validateFcdcert checks a NASC request's fcdcert field (base64, Nintendo's
// alphabet) against Nintendo's own LFCS public key. A genuine fcdcert is 0x110
// bytes: a 0x100-byte RSA-2048 PKCS1v15/SHA256 signature over the trailing
// 0x10-byte body. This proves the request came from a real 3DS (fcdcert is
// derived from a per-console secret only Nintendo's own signing process could
// have produced), independent of and instead of knowing that console's actual
// NEX/HPP account password - see feedback_wildcard_cert_ordering.md's sibling
// note on why HPP's own password-signature check can't be satisfied without it.
func validateFcdcert(fcdcertField string) bool {
	raw, err := nintendoBase64Decode(fcdcertField)
	if err != nil || len(raw) != 0x110 {
		return false
	}
	signature := raw[:0x100]
	body := raw[0x100:]
	hashed := sha256.Sum256(body)
	return rsa.VerifyPKCS1v15(ctrLFCSPubKey, crypto.SHA256, hashed[:], signature) == nil
}

// swapdoodleGameServerID is Swapdoodle's NASC game_server_id (%08X format),
// confirmed via live capture 2026-08-23 from the HPP hostname
// hpp-001a2c00-l1.n.app.nintendowifi.net.
const swapdoodleGameServerID = "001a2c00"

// swapdoodleLocator is where the dedicated non-SNI TLS listener for the swapdoodle
// HPP server (see nginx.conf's stream block) is publicly reachable. NASC's locator
// field is a raw ip:port, so this must be the server's actual public IP, not a
// hostname.
const swapdoodleLocator = "45.157.178.35:9013"

// swapdoodleRelayLocators maps a relay id (the X-Revivetendo-Relay header the hub
// sets on forwarded requests) to that relay's public ip:9013. Swapdoodle is not
// latency sensitive, so consoles that came through a relay send their HPP traffic
// there too, and it reaches us over the relay's encrypted link.
var swapdoodleRelayLocators = map[string]string{
	"us-1": "107.173.31.124:9013",
}

func swapdoodleLocatorFor(r *http.Request) string {
	if loc, ok := swapdoodleRelayLocators[r.Header.Get("X-Revivetendo-Relay")]; ok {
		return loc
	}
	return swapdoodleLocator
}

// handleNASC intercepts nasc.nicochristmann.net (patches/friends/src/nasc_url.s
// points here instead of Pretendo's real NASC). Only Swapdoodle's own
// game_server_id gets a real override, pointing at our own swapdoodle server;
// every other NASC request (3DS Friends' own bootstrap, any other title) is passed
// through to the real nasc.pretendo.cc unchanged via handleGenericOwnDomainProxy,
// so nothing else changes behavior.
func handleNASC(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	form, err := url.ParseQuery(string(bodyBytes))
	if err != nil {
		handleGenericOwnDomainProxy(w, r, ".nicochristmann.net")
		return
	}

	actionRaw, _ := nintendoBase64Decode(form.Get("action"))
	gameIDRaw, _ := nintendoBase64Decode(form.Get("gameid"))
	action := string(actionRaw)
	gameID := string(gameIDRaw)

	if action != "LOGIN" || gameID != swapdoodleGameServerID {
		handleGenericOwnDomainProxy(w, r, ".nicochristmann.net")
		return
	}

	if !validateFcdcert(form.Get("fcdcert")) {
		log.Printf("NASC: Swapdoodle LOGIN from %s rejected - invalid fcdcert", realIP(r))
		handleGenericOwnDomainProxy(w, r, ".nicochristmann.net")
		return
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		http.Error(w, "token error", http.StatusInternalServerError)
		return
	}

	// Built manually rather than via url.Values.Encode(), which would percent-encode
	// the literal '*' characters Nintendo's base64 alphabet uses as padding - the
	// real captured NASC response (from nasc.pretendo.cc) has those unescaped
	// (e.g. "locator=...MA**&retry=MA**"), so ours must match that exactly.
	locator := swapdoodleLocatorFor(r)
	respBody := fmt.Sprintf("locator=%s&retry=%s&returncd=%s&token=%s&datetime=%s",
		nintendoBase64Encode([]byte(locator)),
		nintendoBase64Encode([]byte("0")),
		nintendoBase64Encode([]byte("001")),
		nintendoBase64Encode(tokenBytes),
		nintendoBase64Encode([]byte(time.Now().UTC().Format("20060102150405"))),
	)

	log.Printf("NASC: Swapdoodle LOGIN from %s -> locator=%s", realIP(r), locator)
	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte(respBody))
}

// swapdoodleHPPBackend is where the actual swapdoodle Go server (PN_SD_HPP_SERVER_PORT)
// listens - plain HTTP, TLS/SNI is already terminated by the time a request reaches
// here via the normal account-proxy OLV listener.
const swapdoodleHPPBackend = "http://127.0.0.1:9010"

// handleSwapdoodleHPP proxies Swapdoodle's actual HPP game-data connection
// (hpp-001a2c00-l1.n.app.nicoch.net, produced by http:C's generic substring
// redirect - see patches/http/src/main.s) straight to our own swapdoodle server,
// instead of letting it fall into the generic *.nicoch.net -> *.pretendo.cc
// reversal proxy (which just times out, since Pretendo doesn't host this).
func handleSwapdoodleHPP(w http.ResponseWriter, r *http.Request) {
	reqBody, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(reqBody))

	fullTarget := swapdoodleHPPBackend + r.URL.Path
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}
	proxyReq, err := http.NewRequest(r.Method, fullTarget, bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()

	resp, err := http.DefaultClient.Do(proxyReq)
	if err != nil {
		log.Printf("swapdoodle HPP: upstream error for %s: %v", fullTarget, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
	log.Printf("swapdoodle HPP: %s %s %s -> %d bytes=%d", clientTag(r), r.Method, r.URL.Path, resp.StatusCode, len(respBody))
}

// parseSimpleMultipart extracts form fields and the "file" field's raw bytes
// from a multipart/form-data body by manual byte scanning, rather than Go's
// stricter mime/multipart.Reader - see handleSwapdoodleS3RelayUpload's doc
// comment for why. Only handles the flat "Content-Disposition: form-data;
// name=\"...\"" shape (no nested/quoted-filename parts) the presigned-POST
// upload actually uses.
func parseSimpleMultipart(body []byte, contentType string) (map[string]string, []byte, error) {
	const boundaryParam = "boundary="
	idx := strings.Index(contentType, boundaryParam)
	if idx < 0 {
		return nil, nil, fmt.Errorf("no boundary in Content-Type %q", contentType)
	}
	boundary := contentType[idx+len(boundaryParam):]
	if semi := strings.IndexByte(boundary, ';'); semi >= 0 {
		boundary = boundary[:semi]
	}
	boundary = strings.Trim(strings.TrimSpace(boundary), `"`)
	delim := []byte("--" + boundary)

	fields := make(map[string]string)
	var fileBytes []byte

	parts := bytes.Split(body, delim)
	for _, part := range parts {
		part = bytes.TrimPrefix(part, []byte("\r\n"))
		headerEnd := bytes.Index(part, []byte("\r\n\r\n"))
		if headerEnd < 0 {
			continue
		}
		header := string(part[:headerEnd])
		value := part[headerEnd+4:]
		value = bytes.TrimSuffix(value, []byte("\r\n"))

		nameIdx := strings.Index(header, `name="`)
		if nameIdx < 0 {
			continue
		}
		nameIdx += len(`name="`)
		nameEnd := strings.IndexByte(header[nameIdx:], '"')
		if nameEnd < 0 {
			continue
		}
		name := header[nameIdx : nameIdx+nameEnd]

		if name == "file" {
			fileBytes = value
		} else {
			fields[name] = string(value)
		}
	}

	return fields, fileBytes, nil
}

var (
	swapdoodleS3ClientOnce sync.Once
	swapdoodleS3Client     *minio.Client
	swapdoodleS3ClientErr  error
)

// swapdoodleS3Client lazily builds a MinIO client for swapdoodle's own S3
// bucket, credentials loaded from swapdoodle/.env at startup (see main()).
// Only needed by handleSwapdoodleS3Relay's POST path - see its doc comment.
func swapdoodleS3() (*minio.Client, error) {
	swapdoodleS3ClientOnce.Do(func() {
		swapdoodleS3Client, swapdoodleS3ClientErr = minio.New(os.Getenv("PN_SD_CONFIG_S3_ENDPOINT"), &minio.Options{
			Creds:  credentials.NewStaticV4(os.Getenv("PN_SD_CONFIG_S3_ACCESS_KEY"), os.Getenv("PN_SD_CONFIG_S3_ACCESS_SECRET"), ""),
			Secure: true,
		})
	})
	return swapdoodleS3Client, swapdoodleS3ClientErr
}

// handleSwapdoodleS3Relay handles /s3relay/<real-host>/<real-path> requests
// produced by globals.relayThroughHPPHost in the swapdoodle submodule. The
// 3DS trusts zero root CAs per-title until the title explicitly adds one
// (confirmed via 3dbrew's SSL Services page) - Swapdoodle's original compiled
// code never added trust for Exoscale's cert chain (GandiCert -> DigiCert
// Global Root G2), so a direct HTTPS connection from the console to
// sos-de-fra-1.exo.io silently fails at the TLS layer. Confirmed live
// 2026-08-24: multiple real upload attempts returned success from
// CompletePostObjectV1 (which never actually validates against S3) while the
// object was verifiably never created in the bucket at all.
//
// The console DOES already trust hpp-<gameserverid>-l1.n.app.nicoch.net for
// every other HPP call, so instead of needing a 3DS-side cert-trust patch,
// swapdoodle-server now hands out presigned S3 URLs rewritten to point back
// at this same host/path.
//
// GET (notification/note downloads) is a plain reverse-proxy - relaying the
// raw bytes works fine there (verified live), since the SigV4 query
// signature only covers the Host header, which is preserved via realHost.
//
// POST (uploads) can NOT be a raw byte relay, though - confirmed live
// 2026-08-24 that Exoscale's presigned-POST/multipart endpoint returns
// "IncompleteBody: Content length does not match received size" specifically
// for the 3DS's real note content, reproduced deterministically in complete
// isolation (a standalone Go process replaying the exact captured bytes,
// no account-proxy/nginx/3DS involved) - ruling out our transport, header
// handling, and the policy/signature. Replacing only the file bytes with
// plain 'A' padding of the identical total length succeeds instantly, and a
// plain PutObject of the exact real bytes also succeeds instantly - so this
// is a real parsing edge case in Exoscale's own POST-policy endpoint for
// this specific binary content, not something wrong with the data or with
// us. Fix: parse the incoming multipart form ourselves and re-issue the
// upload as a normal PutObject (which reliably handles the same bytes),
// then synthesize the 204 response a real presigned-POST success would give.
func handleSwapdoodleS3Relay(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/s3relay/")
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		http.Error(w, "bad s3relay path", http.StatusBadRequest)
		return
	}
	realHost := rest[:slash]
	realPath := rest[slash:]

	if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		handleSwapdoodleS3RelayUpload(w, r)
		return
	}

	fullTarget := "https://" + realHost + realPath
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}

	reqBody, _ := io.ReadAll(r.Body)

	proxyReq, err := http.NewRequest(r.Method, fullTarget, bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Header.Del("Content-Length")
	proxyReq.ContentLength = int64(len(reqBody))
	proxyReq.Host = realHost

	resp, err := http.DefaultClient.Do(proxyReq)
	if err != nil {
		log.Printf("swapdoodle S3 relay: upstream error for %s: %v", fullTarget, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
	log.Printf("swapdoodle S3 relay: %s %s %s -> %s status=%d bytes=%d", clientTag(r), r.Method, r.URL.Path, fullTarget, resp.StatusCode, len(respBody))
}

// handleSwapdoodleS3RelayUpload parses the presigned-POST multipart form the
// 3DS sends (the same fields real S3 POST policies use: bucket, key, policy,
// x-amz-*, file) and re-uploads the file via a direct PutObject instead of
// forwarding the raw multipart body - see handleSwapdoodleS3Relay's doc
// comment for why. Policy/signature fields are intentionally not
// re-validated here (this only runs for our own already-authenticated
// swapdoodle HPP path, not exposed generally), matching the note in
// CompletePostObjectV1 that the official servers don't validate against S3
// either.
func handleSwapdoodleS3RelayUpload(w http.ResponseWriter, r *http.Request) {
	reqBody, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}

	// * Manual byte-level field extraction instead of Go's mime/multipart
	// * reader - confirmed live 2026-08-24 that Go's stricter RFC 2046
	// * parser rejects the 3DS's own (older, non-standard) multipart
	// * encoding outright ("no such file"), even though the exact same
	// * bytes forward and parse fine everywhere else we've checked
	// * (Exoscale's own endpoint gets far enough to reject only the file
	// * part specifically, and simple byte-scanning - the same approach
	// * used throughout this investigation - extracts every field cleanly).
	fields, fileBytes, err := parseSimpleMultipart(reqBody, r.Header.Get("Content-Type"))
	if err != nil {
		log.Printf("swapdoodle S3 relay upload: multipart parse error: %v", err)
		http.Error(w, "bad multipart form", http.StatusBadRequest)
		return
	}

	bucket := fields["bucket"]
	key := fields["key"]
	if bucket == "" || key == "" || fileBytes == nil {
		log.Printf("swapdoodle S3 relay upload: missing bucket/key/file (bucket=%q key=%q hasFile=%v)", bucket, key, fileBytes != nil)
		http.Error(w, "missing bucket/key/file field", http.StatusBadRequest)
		return
	}

	client, err := swapdoodleS3()
	if err != nil {
		log.Printf("swapdoodle S3 relay upload: client init error: %v", err)
		http.Error(w, "s3 init error", http.StatusInternalServerError)
		return
	}

	_, err = client.PutObject(context.Background(), bucket, key, bytes.NewReader(fileBytes), int64(len(fileBytes)), minio.PutObjectOptions{})
	if err != nil {
		log.Printf("swapdoodle S3 relay upload: PutObject error for %s/%s: %v", bucket, key, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}

	// * A real presigned-POST upload returns 204 No Content on success.
	w.WriteHeader(http.StatusNoContent)
	log.Printf("swapdoodle S3 relay upload: %s PUT %s/%s (%d bytes) -> 204", clientTag(r), bucket, key, len(fileBytes))
}

// pidFromBossUserAgent extracts the requesting console's own PID from a BOSS
// User-Agent - confirmed real format
// "PBOS-8.0/<devicehex>-<pidhex>/<firmware>-<region>/<n>/<n>" embeds it as
// the hex half after the '-' in the first path segment (e.g.
// "0000005b426dcb78" -> 1114491768, confirmed live 2026-08-24 against a
// known real PID).
func pidFromBossUserAgent(r *http.Request) (int64, bool) {
	ua := r.Header.Get("User-Agent")
	slash := strings.Index(ua, "/")
	if slash < 0 {
		return 0, false
	}
	rest := ua[slash+1:]
	if nextSlash := strings.Index(rest, "/"); nextSlash >= 0 {
		rest = rest[:nextSlash]
	}
	dash := strings.LastIndex(rest, "-")
	if dash < 0 {
		return 0, false
	}
	pid, err := strconv.ParseInt(rest[dash+1:], 16, 64)
	if err != nil {
		return 0, false
	}
	return pid, true
}

// pidFromWiiUBossUserAgent is pidFromBossUserAgent's Wii U equivalent - a
// different (three-segment) UA shape: "PBOSU-<ver>/<devicehex>-<pidhex>-
// <something>/<firmware>", PID in the middle segment. Confirmed live
// 2026-12-18 against two different known real PIDs/consoles: PID
// 1435853600 (hex 55956320) matched the middle segment of
// "PBOSU-4.0/4517c925-55956320-8b9de6eb732b83a8/5.5.5E" from that console's
// own IP, and PID 1308162716 (hex 4df8fa9c) matched
// "PBOSU-4.0/44cc68f3-4df8fa9c-51eb08fa49a249f1/5.5.6U" from a second,
// separately identified console - the same device's other requests
// sometimes carry a different PID in that slot (a second local/network
// account on the same physical Wii U), confirming this is the requesting
// account's PID, not a fixed per-console value.
func pidFromWiiUBossUserAgent(r *http.Request) (int64, bool) {
	ua := r.Header.Get("User-Agent")
	slash := strings.Index(ua, "/")
	if slash < 0 {
		return 0, false
	}
	rest := ua[slash+1:]
	if nextSlash := strings.Index(rest, "/"); nextSlash >= 0 {
		rest = rest[:nextSlash]
	}
	segs := strings.Split(rest, "-")
	if len(segs) != 3 {
		return 0, false
	}
	pid, err := strconv.ParseInt(segs[1], 16, 64)
	if err != nil {
		return 0, false
	}
	return pid, true
}

// pendingSwapdoodleNote looks up the oldest real, fully-uploaded note
// waiting for pid that our own RNG_EC1 stub hasn't already pushed to this
// recipient yet. Deliberately does NOT look at datastore.notifications.read -
// that column belongs to the real GetNewArrivedNotifications(V1) HPP calls
// (manual "check for notes", and whatever real fetch follows a BOSS wakeup),
// and marking it from here would lie to that code about whether the
// recipient's console ever actually processed the note through the genuine
// protocol. Confirmed live 2026-08-26/27: once this stub set read=true
// itself, a later manual check found nothing "new" for a note the console
// had in fact never real-fetched - manual download looked broken because we
// had already told the DB it was done. Own bookkeeping lives in
// public.boss_ring_delivered (see markSwapdoodleBossServed), a table private
// to this file with no relation to the vendor's datastore schema.
func pendingSwapdoodleNote(pid int64) (dataID int64, ok bool) {
	if swapdoodleDB == nil {
		return 0, false
	}
	err := swapdoodleDB.QueryRow(`
		SELECT o.data_id
		FROM datastore.notifications n
		JOIN datastore.objects o ON o.data_id = n.data_id
		LEFT JOIN public.boss_ring_delivered d ON d.data_id = n.data_id AND d.recipient_id = n.recipient_id
		WHERE n.recipient_id = $1 AND o.upload_completed = true AND d.data_id IS NULL
		ORDER BY o.creation_date ASC
		LIMIT 1`, pid).Scan(&dataID)
	if err != nil {
		return 0, false
	}
	return dataID, true
}

// markSwapdoodleBossServed records that our RNG_EC1 stub has already pushed
// dataID's raw bytes to pid via the BOSS Ring, so pendingSwapdoodleNote won't
// offer it again. This is intentionally separate from
// datastore.notifications.read - see pendingSwapdoodleNote's doc comment for
// why conflating the two broke manual note checks.
func markSwapdoodleBossServed(dataID, pid int64) {
	if swapdoodleDB == nil {
		return
	}
	if _, err := swapdoodleDB.Exec(`
		INSERT INTO public.boss_ring_delivered (data_id, recipient_id)
		VALUES ($1, $2)
		ON CONFLICT (data_id, recipient_id) DO NOTHING`, dataID, pid); err != nil {
		log.Printf("npdl CDN: failed to record BOSS ring delivery (dataID=%d, PID=%d): %v", dataID, pid, err)
	}
}

// handleNpdlCDN intercepts npdl.cdn.pretendo.cc (a real Pretendo domain, overridden
// infra there doesn't know about Swapdoodle). Swapdoodle refuses to upload notes
// unless it can download a "dstsetting" file from BOSS; originally a plain 304
// satisfied it even with an empty save (community-documented behavior), though
// see the placeholder-200 experiment below this comment. Everything else is
// proxied through to the real npdl.cdn.pretendo.cc unchanged, so other titles'
// BOSS content keeps working.
//
// The SpotPass "Ring" note-delivery check (System Settings -> manual SpotPass
// check, or automatic background check) additionally requests three more
// files under the same bossAppId, confirmed via live capture 2026-08-24 (error
// 004-7004/004-7008 on the console when these 404, which they always have,
// since Pretendo doesn't implement any of this either):
//   - RNG_MD1/dstdatList.bin - destination/metadata list
//   - RNG_NT1/<lang>/nt1, RNG_NT2/<lang>/nt2 - localized notification templates
//
// All three send If-Modified-Since, exactly like dstsetting, and were
// answered the same synthetic-304 way until the 2026-08-27 placeholder-200
// experiment below. RNG_EC1/<n>.dlp is a plain unconditional GET with no such
// header - this is the one BOSS actually
// checks to decide whether to wake the console up and go fetch a note via
// the real DataStore/HPP flow (see project_swapdoodle_spotpass_working
// memory).
//
// Per Nintendo's own BOSS Programming Manual ("8. DataStoreDL Tasks"), files
// like this are the generic NBDL/RawDL layer (developer content, identical
// for every recipient) and are architecturally NOT meant to carry per-user
// payloads - the real account-to-account transfer is supposed to happen
// entirely through NEX DataStore's own check-token protocol, i.e. exactly
// the HPP calls (GetNewArrivedNotificationsV1, PrepareGetObjectV1) that
// already power the working manual "check for notes" path. So RNG_EC1 only
// needs to look different/new to the console to make it bother triggering
// that real flow - it does NOT need to contain the actual note bytes.
// Serving the pending data_id as a small text marker (not the real object)
// as of 2026-08-27 - previously this served the real object bytes directly,
// which worked but wasn't necessary and is not how any of this is
// documented to behave. If background delivery regresses, this experiment
// is the first thing to revert (see feedback_swapdoodle_read_flag_conflation
// memory for the related history).
// swapdoodleRingDataDir holds the real, genuine Nintendo-served ring-file
// content (dstsetting.boss, dstdatList.bin.boss, nt1.boss, nt2.boss),
// recovered 2026-08-28 from the community "3ds-boss-data" archive.org
// collection (see reference_3ds_spotpass_archive memory) - real bytes
// captured live from npts.app.nintendo.net in April 2024, just before
// Nintendo shut the service down. Kept outside the git repo (like
// /home/nico/boss_keys.bin) since this repo pushes to a public GitHub
// remote and this is genuine copyrighted Nintendo content, not something
// to publish. Falls back to the old synthetic placeholder if a file is
// missing, so an unrecognized future ring file still gets *something*.
const swapdoodleRingDataDir = "/home/nico/swapdoodle-ring-data"

var swapdoodleRingFiles = map[string]string{
	"/dstsetting":     "dstsetting.boss",
	"/dstdatList.bin": "dstdatList.bin.boss",
	"/nt1":            "nt1.boss",
	"/nt2":            "nt2.boss",
}

// badgeArcadeBossAppId is Badge Arcade's BOSS content ID (distinct namespace from
// its NASC/nex_token game_server_id "00134600") - confirmed present in the
// community "3ds-boss-data" archive.org collection (see
// reference_3ds_spotpass_archive memory) as J6la9Kj8iqTvAPOq.zip. Its startup BOSS
// task (before the game even reaches its NEX login screen) 404s against real
// npdl.cdn.pretendo.cc, surfacing as error 004-3003 - same shape as Swapdoodle's
// SpotPass ring files, fixed the same way: serve genuine pre-shutdown Nintendo
// content pulled from that archive instead of a 404.
//
// The archive has real per-country/language content (19k+ files across every
// region Nintendo ever served) - originally only DE/de was pulled since that's
// this console's region. 2026-09-17: added US/en, JP/ja, GB/en, FR/fr, ES/es,
// IT/it via remotezip range-requests (the full archive item is 100+GB, never
// download it wholesale) so other bridge users' consoles get real, correctly
// localized content instead of German text. Selection is by best-effort IP
// geolocation (see badgeArcadeRegionForIP) since BOSS CDN requests don't carry
// the requesting console's actual configured region anywhere we can read -
// this is a heuristic, not authoritative, and defaults to US/en (most broadly
// understood) for anything unrecognized/lookup-failed.
const badgeArcadeBossAppId = "J6la9Kj8iqTvAPOq"
const badgeArcadeBossDataDir = "/home/nico/badgearcade-boss-data"

// badgeArcadeBossFileSuffixes maps a request path suffix to the filename
// fragment used across every region's file set (each region's files are
// named "<PREFIX>_<fragment>", e.g. "DE_de_data_data_v131.dat.boss").
var badgeArcadeBossFileSuffixes = map[string]string{
	"/FGONLYT/playinfo_v131.dat": "FGONLYT_playinfo_v131.dat.boss",
	"/FGONLYT/playinfo_v130.dat": "FGONLYT_playinfo_v130.dat.boss",
	"/FGONLYT/filelist.txt":      "FGONLYT_filelist.txt",
	"/data/data_v131.dat":        "data_data_v131.dat.boss",
	"/data/data_v130.dat":        "data_data_v130.dat.boss",
	"/data/allbadge_v131.dat":    "data_allbadge_v131.dat.boss",
	"/data/allbadge_v130.dat":    "data_allbadge_v130.dat.boss",
	"/data/filelist.txt":         "data_filelist.txt",
}

// badgeArcadeCountryPrefix maps an ISO country code to the region/language
// prefix used in badgeArcadeBossDataDir's filenames, for countries we've
// actually pulled real content for. Anything not listed falls back to US_en.
var badgeArcadeCountryPrefix = map[string]string{
	"DE": "DE_de", "AT": "DE_de", "CH": "DE_de",
	"US": "US_en", "CA": "US_en",
	"GB": "GB_en", "IE": "GB_en", "AU": "GB_en", "NZ": "GB_en",
	"FR": "FR_fr", "BE": "FR_fr",
	"ES": "ES_es", "MX": "ES_es", "AR": "ES_es",
	"IT": "IT_it",
	"JP": "JP_ja",
}

const badgeArcadeDefaultRegionPrefix = "US_en"

// badgeArcadeRegionForIP does a best-effort IP geolocation lookup (cached per
// IP in runtimeCache, 30-day TTL - see project_redis_runtime_cache memory)
// to pick which region's real captured content to serve. This is a
// heuristic, not the console's actual configured NASC region - BOSS CDN
// requests don't carry that anywhere we've found. Falls back to
// badgeArcadeDefaultRegionPrefix on any lookup failure or unmapped country.
// 2026-09-17: moved from an in-process sync.Map to runtimeCache so restarts
// (frequent during active development) don't throw away lookups and risk
// hitting ip-api.com's free-tier rate limit (45 req/min) needlessly.
func badgeArcadeRegionForIP(ip string) string {
	ctx := context.Background()
	cacheKey := "geoip:" + ip
	if cached, ok := runtimeCacheGet(ctx, cacheKey); ok {
		if prefix, ok := badgeArcadeCountryPrefix[cached]; ok {
			return prefix
		}
		return badgeArcadeDefaultRegionPrefix
	}

	country := ""
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://ip-api.com/json/" + ip + "?fields=countryCode")
	if err == nil {
		defer resp.Body.Close()
		var result struct {
			CountryCode string `json:"countryCode"`
		}
		if json.NewDecoder(resp.Body).Decode(&result) == nil {
			country = result.CountryCode
		}
	}
	if country == "" {
		log.Printf("npdl CDN: geoip lookup failed for %s, defaulting to %s", ip, badgeArcadeDefaultRegionPrefix)
		return badgeArcadeDefaultRegionPrefix
	}
	runtimeCacheSet(ctx, cacheKey, country, 30*24*time.Hour)

	if prefix, ok := badgeArcadeCountryPrefix[country]; ok {
		log.Printf("npdl CDN: geoip resolved %s -> country=%s -> content=%s", ip, country, prefix)
		return prefix
	}
	log.Printf("npdl CDN: geoip resolved %s -> country=%s, no content for it, defaulting to %s", ip, country, badgeArcadeDefaultRegionPrefix)
	return badgeArcadeDefaultRegionPrefix
}

// badgeArcadeEUDefaultRegionPrefix is used when the console's own User-Agent
// confirms a European system region but IP geolocation doesn't resolve to
// one of our specific European locales (e.g. a European console connecting
// from outside Europe, or an unmapped EU country) - English is the most
// broadly understood fallback within Europe specifically.
const badgeArcadeEUDefaultRegionPrefix = "GB_en"

// badgeArcadeUserAgentRegionRe matches the system-region letter (J/U/E, per
// Nintendo's standard Japan/USA/Europe region-lock convention) embedded in
// nn::boss's own User-Agent, e.g. ".../11.17.0-50U/62452/0" (3DS) or
// ".../5.5.5E" (Wii U) - confirmed via real captured requests in
// boss-capture/ (both "50U"/"50E" and "5.5.5E"/"5.5.6U" forms seen).
var badgeArcadeUserAgentRegionRe = regexp.MustCompile(`[0-9][0-9.]*([JUE])(?:/|$)`)

// badgeArcadeRegionForRequest picks the region using the console's own
// system-region letter from its User-Agent when available, falling back to
// badgeArcadeRegionForIP (IP geolocation) otherwise.
// 2026-09-17: added because badgeArcadeRegionForIP alone is a wrong
// heuristic whenever a console is used away from the region it was
// purchased/configured for (e.g. a USA-region 3DS travelling in Japan) -
// IP geolocation would incorrectly serve Japanese content to a console
// that's actually configured for English. The system-region letter is the
// console's own real, stable setting regardless of current network
// location. Nintendo's system region is only a 3-way Japan/USA/Europe
// split, though, so a European system still needs IP geolocation to narrow
// down which specific European language to serve - just restricted to the
// EU-mapped countries only, never allowed to resolve to US_en/JP_ja for a
// console that's already confirmed non-Japanese/non-American.
func badgeArcadeRegionForRequest(r *http.Request) string {
	ua := r.Header.Get("User-Agent")
	m := badgeArcadeUserAgentRegionRe.FindStringSubmatch(ua)
	if m == nil {
		return badgeArcadeRegionForIP(realIP(r))
	}

	switch m[1] {
	case "U":
		return "US_en"
	case "J":
		return "JP_ja"
	case "E":
		prefix := badgeArcadeRegionForIP(realIP(r))
		switch prefix {
		case "DE_de", "GB_en", "FR_fr", "ES_es", "IT_it":
			return prefix
		default:
			// IP geolocation resolved to US_en/JP_ja/unmapped, which can't be
			// right for a console whose own User-Agent says it's European -
			// trust the console over the network-location heuristic here.
			return badgeArcadeEUDefaultRegionPrefix
		}
	default:
		return badgeArcadeRegionForIP(realIP(r))
	}
}

// badgeArcadeBossAppIDPrefix maps each regional Badge Arcade's bossAppId to the
// file set it was really served. BOSS content is encrypted per bossAppId, so the
// ID in the URL - not where the console is, or which region its system is set
// to - decides which bytes decrypt. Within one bossAppId the country/language
// folders don't matter: all 1596 USA folders and every EUR folder checked
// (NL/nl, DE/de, GB/en, FR/fr, ...) are byte-identical in the archive (2026-10-05).
var badgeArcadeBossAppIDPrefix = map[string]string{
	"J6la9Kj8iqTvAPOq": "GB_en", // EUR
	"OvbmGLZ9senvgV3K": "US_en", // USA
	"j0ITmVqVgfUxe0O9": "JP_ja", // JPN
}

// badgeArcadeRegionForBossAppID picks the file set from the bossAppId in a
// /p01/nsa/<bossAppId>/... path.
// 2026-10-05: replaces the User-Agent/IP-geolocation pick for every known
// bossAppId - that heuristic served EUR bytes to a European console's request
// for the USA title, and could not follow a console used outside its region.
func badgeArcadeRegionForBossAppID(path string) (string, bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "p01" || parts[1] != "nsa" {
		return "", false
	}
	prefix, ok := badgeArcadeBossAppIDPrefix[parts[2]]
	return prefix, ok
}

func handleNpdlCDN(w http.ResponseWriter, r *http.Request) {
	// 2026-09-17: back to matching on the file paths themselves regardless of
	// bossAppId (undoing a same-night revert to strict badgeArcadeBossAppId
	// matching). The strict version is more "honest" (a real 404 instead of
	// content that might fail whatever per-bossAppId integrity check the
	// console does), but a 404 here is a hard, total block - this startup
	// BOSS task gates Badge Arcade even reaching its login screen at all (see
	// badgeArcadeBossAppId's doc comment, confirmed 2026-09-16). A console
	// that never gets past this point can't use the game *at all*, which is
	// strictly worse than one that gets further and then fails - and the
	// per-bossAppId encryption-mismatch theory was never actually confirmed,
	// while a genuinely low SD card was independently confirmed for the one
	// case (OvbmGLZ9senvgV3K) that prompted this. Only one real bossAppId
	// (badgeArcadeBossAppId) is archived anywhere (re-verified via an
	// exhaustive scan of all 237 archive.org items against the real
	// playinfo_vNNN.dat/allbadge_vNNN.dat signature - other titles like Rodea
	// the Sky Soldier share the generic FGONLYT folder name but nothing else),
	// so any other bossAppId gets this same real content best-effort rather
	// than nothing.
	isBadgeArcadeBossPath := false
	for suffix := range badgeArcadeBossFileSuffixes {
		if strings.HasSuffix(r.URL.Path, suffix) {
			isBadgeArcadeBossPath = true
			break
		}
	}
	if isBadgeArcadeBossPath {
		regionPrefix, ok := badgeArcadeRegionForBossAppID(r.URL.Path)
		if !ok {
			regionPrefix = badgeArcadeRegionForRequest(r)
		}
		for suffix, fragment := range badgeArcadeBossFileSuffixes {
			if !strings.HasSuffix(r.URL.Path, suffix) {
				continue
			}
			filename := regionPrefix + "_" + fragment
			data, err := os.ReadFile(badgeArcadeBossDataDir + "/" + filename)
			if err != nil && regionPrefix != badgeArcadeDefaultRegionPrefix {
				// fall back to the default region's content rather than 404ing
				// if this specific region's file is somehow missing
				filename = badgeArcadeDefaultRegionPrefix + "_" + fragment
				data, err = os.ReadFile(badgeArcadeBossDataDir + "/" + filename)
			}
			if err != nil {
				log.Printf("npdl CDN: Badge Arcade %s -> real content %s unavailable (%v)", r.URL.Path, filename, err)
				break
			}
			if gallery := badgeArcadeGalleryFile(r, regionPrefix, fragment); gallery != "" {
				if galleryData, galleryErr := os.ReadFile(badgeArcadeBossDataDir + "/" + gallery); galleryErr == nil {
					filename, data = gallery, galleryData
				}
			}
			// 2026-09-17: same CONN_HOST_MAX class of bug already root-caused
			// for WSC (see project_wsc_taskrunnbdl_conn_host_max memory) -
			// nn::boss has a per-host concurrent connection cap, and this
			// handler never sent Connection: close, relying on Go's default
			// keep-alive. data_v131.dat alone is 26.5MB; a lingering
			// keep-alive connection through a transfer that size (a US
			// player hit 004-6007 right after this file started serving)
			// makes hitting that per-host cap much more likely if any other
			// SpotPass request queues up behind it.
			w.Header().Set("Connection", "close")
			w.Header().Set("Content-Type", "application/octet-stream")
			// 2026-09-20: the console re-downloaded the 26MB data file on nearly
			// every launch. Log what it sends, and give it validators (plus a
			// 304 on a matching conditional request) so an unchanged file can be
			// skipped. Files only change when replaced on disk.
			log.Printf("npdl CDN: Badge Arcade request headers for %s: If-Modified-Since=%q If-None-Match=%q Range=%q UA=%q",
				r.URL.Path, r.Header.Get("If-Modified-Since"), r.Header.Get("If-None-Match"), r.Header.Get("Range"), r.Header.Get("User-Agent"))
			fi, statErr := os.Stat(badgeArcadeBossDataDir + "/" + filename)
			if statErr == nil {
				w.Header().Set("ETag", fmt.Sprintf("\"%x-%x\"", fi.Size(), fi.ModTime().UnixNano()))
				w.Header().Set("Last-Modified", fi.ModTime().UTC().Format(http.TimeFormat))
			}
			// 2026-09-21 diagnosis retracted 2026-09-22: the 09-21 fix assumed answering 304
			// caused the "second login ~2 minutes later" pattern, since 4 of 4 launches showed
			// it right after a 304. But tonight, with this code already forcing 200 unconditionally
			// the entire session, that exact same ~2-minute-later second login still happened
			// (21:12:03 -> 21:13:45 in account-proxy.log) - so 304 was never the cause. Per
			// how the real service behaved: a second, "genuinely new data" login + SD-card
			// write was normal *when content actually changed* - it wasn't a malfunction to
			// recover from. Always forcing 200 instead just guarantees every launch looks like
			// new data (a fresh full download, never a "nothing changed" signal), which is
			// itself the far more likely explanation for both the every-launch reload *and*
			// the 26.5MB transfer repeatedly hitting "connection reset by peer" - it's being
			// forced to happen on every single launch instead of only the first. Actually
			// honoring the conditional request when our validators match is what the real
			// server did; only fall through to a full body when something's genuinely changed.
			if inm := r.Header.Get("If-None-Match"); inm != "" && inm == w.Header().Get("ETag") {
				w.WriteHeader(http.StatusNotModified)
				log.Printf("npdl CDN: Badge Arcade %s -> 304 (If-None-Match matched, unchanged)", r.URL.Path)
				return
			}
			if ims := r.Header.Get("If-Modified-Since"); ims != "" && statErr == nil {
				// HTTP dates only carry second precision; fi.ModTime() carries nanoseconds,
				// so an untruncated comparison sees the file as always a fraction of a second
				// "newer" than what the console sent and a 304 can never match.
				if t, err := http.ParseTime(ims); err == nil && !fi.ModTime().Truncate(time.Second).After(t) {
					w.WriteHeader(http.StatusNotModified)
					log.Printf("npdl CDN: Badge Arcade %s -> 304 (If-Modified-Since %s, unchanged)", r.URL.Path, ims)
					return
				}
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
			sendStart := time.Now()
			n, werr := w.Write(data)
			log.Printf("npdl CDN: Badge Arcade %s -> served real captured Nintendo content (%s, %d bytes; wrote %d in %v, err=%v)", r.URL.Path, filename, len(data), n, time.Since(sendStart).Round(time.Millisecond), werr)
			return
		}
		log.Printf("npdl CDN: Badge Arcade %s -> no captured content for this path, proxying", r.URL.Path)
	}

	// NZOffPg is polled by every 3DS (Pretendo has no content for it, 404).
	// While 3DS system messages are active it carries them as HOME Menu
	// notifications - an experiment: unconfirmed whether the console accepts
	// notification payloads on this task (see n3ds_news.go).
	if strings.Contains(r.URL.Path, "/NZOffPg/") {
		if data := n3dsNewsOnlyFile(r); data != nil {
			w.Header().Set("Connection", "close")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			log.Printf("npdl CDN: %s -> served 3DS notifications (%d bytes)", r.URL.Path, len(data))
			return
		}
	}

	isRingEC1 := strings.Contains(r.URL.Path, "/RNG_EC1/") && strings.HasSuffix(r.URL.Path, ".dlp")
	if strings.Contains(r.URL.Path, "/RNG_") && !isRingEC1 {
		for suffix, filename := range swapdoodleRingFiles {
			if !strings.HasSuffix(r.URL.Path, suffix) {
				continue
			}
			data, err := os.ReadFile(swapdoodleRingDataDir + "/" + filename)
			if err != nil {
				log.Printf("npdl CDN: %s -> real ring file %s unavailable (%v), falling back to placeholder", r.URL.Path, filename, err)
				break
			}
			if suffix == "/nt1" {
				// Our 3DS HOME Menu notifications ride along (see n3ds_news.go).
				data = withN3DSNews(data, r)
			}
			w.Header().Set("Connection", "close") // see CONN_HOST_MAX comment above
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			log.Printf("npdl CDN: %s -> served real captured Nintendo content (%s, %d bytes)", r.URL.Path, filename, len(data))
			return
		}
		// Experiment as of 2026-08-27 - previously always answered 304 Not
		// Modified here (the "same synthetic-304 trick as dstsetting"
		// mentioned in this function's doc comment). Per the BOSS
		// Programming Manual, these bare-filename-under-a-directory paths
		// are the RawDL/NBDL shape (generic developer content, identical
		// for every player), not DataStoreDL - a real server would have had
		// to serve an actual 200 with real content at least once before a
		// 304 could ever be valid. Since we've never sent real bytes here,
		// the console's own BOSS task bookkeeping may still consider its
		// baseline sync incomplete, which is a plausible reason it falls
		// into a slower validation/retry path before the game's manual
		// "check for notes" flow (which waits on this ring round trip
		// first) proceeds to the real HPP calls - reported live 2026-08-27
		// as a ~10-47s gap between this response and the first real HPP
		// call, on top of official service having been "almost instant".
		// Serving a small real 200 body instead - unconditionally, since we
		// have no genuine content to make conditional on - tests whether
		// giving the console a completed download closes that gap. If it
		// doesn't help, revert to the 304 (see
		// feedback_tls_config_per_connection_no_resumption and
		// feedback_swapdoodle_invalid_dataid_notification for the other,
		// already-confirmed fixes from this same debugging session).
		//
		// Matched by the generic "/RNG_*/" folder convention rather than an
		// enumerated filename list (dstsetting, dstdatList.bin, nt1, nt2) as
		// of 2026-08-28: any RNG_-prefixed folder other than RNG_EC1 is, per
		// the same BOSS manual reasoning, a config/developer-content switch
		// that's safe to satisfy unconditionally - covers ring files we've
		// captured live (RNG_MD1, RNG_NT1, RNG_NT2) plus ones the console
		// requests only from screens we haven't captured yet (e.g. the "LS1"
		// tag seen on the letter-list screen, never observed in
		// boss-capture/ - see feedback_swapdoodle_ls1_unknown_ring_file).
		body := []byte("SD1")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.Write(body)
		log.Printf("npdl CDN: %s -> served placeholder 200 (Swapdoodle SpotPass ring file, was synthetic 304)", r.URL.Path)
		return
	}

	if strings.Contains(r.URL.Path, "/RNG_EC1/") && strings.HasSuffix(r.URL.Path, ".dlp") {
		if pid, ok := pidFromBossUserAgent(r); ok {
			if dataID, ok := pendingSwapdoodleNote(pid); ok {
				content := []byte(fmt.Sprintf("NEW:%d", dataID))
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				w.Write(content)
				markSwapdoodleBossServed(dataID, pid)
				log.Printf("npdl CDN: %s -> served change-signal for pending note dataID=%d for PID=%d", r.URL.Path, dataID, pid)
				return
			}
		}
		log.Printf("npdl CDN: %s -> served local 404 (no pending Swapdoodle note)", r.URL.Path)
		http.NotFound(w, r)
		return
	}

	// Any other path falls through to a real passthrough proxy to
	// npdl.cdn.pretendo.cc (Swapdoodle SpotPass note-check traffic Pretendo
	// doesn't implement, among other things) - see clientTag's doc comment
	// for why this only logs a one-line summary rather than capturing full
	// request/response bodies to disk.
	reqBody, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(reqBody))

	fullTarget := "https://npdl.cdn.pretendo.cc" + r.URL.Path
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}
	proxyReq, err := http.NewRequest(r.Method, fullTarget, bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Host = "npdl.cdn.pretendo.cc"

	resp, err := wiiUHTTPClient.Do(proxyReq)
	if err != nil {
		log.Printf("npdl CDN: upstream error for %s: %v", fullTarget, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
	log.Printf("npdl CDN: %s %s %s -> proxied, status=%d bytes=%d", clientTag(r), r.Method, r.URL.Path, resp.StatusCode, len(respBody))
}

func handleBossCapture(w http.ResponseWriter, r *http.Request) {
	// * Serves the Azahar http_hle_replace_rules.txt draft directly from our
	// * own server (not IP-restricted, unlike a presigned Exoscale URL) - kept
	// * around intentionally as the reference copy for the combined real-
	// * hardware + emulator install guide (not yet written).
	if r.URL.Path == "/tmp-download/http_hle_replace_rules.txt" {
		http.ServeFile(w, r, "/nico-pretendo-bridge/http_hle_replace_rules.txt")
		return
	}
	if handleWSCSpotPassTasksheet(w, r) {
		return
	}
	if handleWSCSpotPassFile(w, r) {
		return
	}
	if handleWSCSpotPassData(w, r) {
		return
	}
	if handleWiiUSysMsgTasksheet(w, r) {
		return
	}
	if handle3DSSysMsgTasksheet(w, r) {
		return
	}
	if handleWiiUSysMsgData(w, r) {
		return
	}

	var target string
	var realHost string
	switch {
	case strings.HasPrefix(r.URL.Path, "/p01/policylist/"):
		target = "https://nppl.app.pretendo.cc"
		realHost = "nppl.app.pretendo.cc"
	case strings.HasPrefix(r.URL.Path, "/p01/tasksheet/"):
		target = "https://npts.app.pretendo.cc"
		realHost = "npts.app.pretendo.cc"
	default:
		log.Printf("BOSS capture: unknown path %s", r.URL.Path)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	reqBody, _ := io.ReadAll(r.Body)

	fullTarget := target + r.URL.Path
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}
	proxyReq, err := http.NewRequest(r.Method, fullTarget, bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Host = realHost

	resp, err := wiiUHTTPClient.Do(proxyReq)
	if err != nil {
		log.Printf("BOSS capture: upstream error for %s: %v", fullTarget, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	respHeader := resp.Header
	// Pretendo's real policylist server has a consistent bug: <UpdateTime>'s
	// seconds field is malformed (seen values like :85, :94, :80 - seconds
	// only go 0-59). WSC's own BOSS client likely rejects the whole
	// PolicyList as invalid when it can't parse this, which would block
	// every subsequent SpotPass task regardless of what content we serve -
	// this may be the real cause behind Task Error Code 1040340 persisting
	// through every fix made to sp1_rnk specifically. Since we can't fix
	// Pretendo's server, correct the timestamp before relaying to the
	// console. Serve uncompressed (drop Content-Encoding) rather than
	// re-encoding brotli - not worth the extra dependency for ~300 bytes.
	if strings.HasPrefix(r.URL.Path, "/p01/policylist/") && resp.StatusCode == http.StatusOK {
		fixed, changed, err := fixPolicylistUpdateTime(respBody, resp.Header.Get("Content-Encoding"), realHost+r.URL.Path)
		if err != nil {
			log.Printf("BOSS capture: policylist fixup failed, relaying as-is: %v", err)
		} else if changed {
			log.Printf("BOSS capture: policylist UpdateTime corrected for %s", r.URL.Path)
			respBody = fixed
			respHeader = resp.Header.Clone()
			respHeader.Del("Content-Encoding")
			respHeader.Set("Content-Length", fmt.Sprintf("%d", len(respBody)))
		}
	}

	log.Printf("BOSS capture: %s %s %s -> %s status=%d bytes=%d", clientTag(r), r.Method, r.URL.Path, target, resp.StatusCode, len(respBody))

	for k, vs := range respHeader {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Connection", "close") // see handleWSCSpotPassTasksheet's comment
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
}

// handle3DSBossPolicylist covers the 3DS-specific policylist/tasksheet hosts
// (nppl.c.app.*/npts.c.app.* - note the "c." for CTR, a different real host
// than Wii U's nppl.app.pretendo.cc/npts.app.pretendo.cc already handled by
// handleBossCapture above). These were falling through to the plain generic
// proxy (handleGenericOwnDomainProxy), so they never got the same <UpdateTime>
// fixup already confirmed necessary for Wii U's BOSS PolicyList parsing (see
// handleBossCapture's doc comment) - applying the same treatment here rather
// than assuming the 3DS side doesn't need it too.
func handle3DSBossPolicylist(w http.ResponseWriter, r *http.Request, ownSuffix string) {
	realHost := strings.TrimSuffix(r.Host, ownSuffix) + ".pretendo.cc"
	fullTarget := "https://" + realHost + r.URL.Path
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}
	proxyReq, err := http.NewRequest(r.Method, fullTarget, r.Body)
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Host = realHost

	resp, err := wiiUHTTPClient.Do(proxyReq)
	if err != nil {
		log.Printf("3DS BOSS policylist: upstream error for %s: %v", fullTarget, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	respHeader := resp.Header
	if strings.HasPrefix(r.URL.Path, "/p01/policylist/") && resp.StatusCode == http.StatusOK {
		fixed, changed, err := fixPolicylistUpdateTime(respBody, resp.Header.Get("Content-Encoding"), realHost+r.URL.Path)
		if err != nil {
			log.Printf("3DS BOSS policylist: fixup failed, relaying as-is: %v", err)
		} else if changed {
			log.Printf("3DS BOSS policylist: UpdateTime corrected for %s", r.URL.Path)
			respBody = fixed
			respHeader = resp.Header.Clone()
			respHeader.Del("Content-Encoding")
			respHeader.Set("Content-Length", fmt.Sprintf("%d", len(respBody)))
		}
	}

	for k, vs := range respHeader {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Connection", "close") // see handleWSCSpotPassTasksheet's comment
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
	log.Printf("3DS BOSS policylist: %s %s -> %s status=%d bytes=%d", r.Method, r.URL.Path, fullTarget, resp.StatusCode, len(respBody))
}

// runtimeCache is a generic, shared cache for routine background/request-path
// tasks across the whole infrastructure to cache their own internal
// resources for a while, keyed and TTL'd per task - so a restart doesn't
// throw away work a task did minutes ago. Backed by the Redis instance
// already running locally (127.0.0.1:6379, no auth - not used by anything
// else in this project yet, this is the first consumer). Deliberately not
// S3: S3 has no native per-key TTL and meaningful per-request latency/cost
// that would hurt anything checked frequently (e.g. once per BOSS poll),
// where Redis is sub-millisecond and purpose-built for exactly this. Keys
// should be namespaced by the caller (e.g. "policylist:<host><path>") since
// other services/tasks may eventually share this same instance.
//
// Fails open: if Redis is unreachable, runtimeCacheGet reports a miss and
// runtimeCacheSet silently no-ops, so a cache outage degrades to "as if
// nothing were cached" rather than breaking the caller.
var runtimeCacheClient = redis.NewClient(&redis.Options{
	Addr: "127.0.0.1:6379",
	// go-redis' default pool size (10*GOMAXPROCS, 40 on this box) is too
	// small for this client's actual concurrency: callers like
	// filterStreetViewSpotsByField fan out up to 8 concurrent Get()s per
	// array, and several overlapping requests multiply that further. A
	// pool-exhausted Get() returns an error, which every caller here
	// treats as a cache miss - so an undersized pool doesn't just add
	// latency, it makes an already-warm cache look cold and forces
	// redundant live lookups (confirmed 2026-12-18: hundreds of spurious
	// "connection pool timeout" cache-store failures against an instance
	// that was otherwise idle and fast). Redis itself comfortably handles
	// far more than this over loopback.
	PoolSize: 500,
})

func runtimeCacheGet(ctx context.Context, key string) (string, bool) {
	val, err := runtimeCacheClient.Get(ctx, key).Result()
	if err != nil {
		return "", false
	}
	return val, true
}

func runtimeCacheSet(ctx context.Context, key string, value string, ttl time.Duration) {
	if err := runtimeCacheClient.Set(ctx, key, value, ttl).Err(); err != nil {
		log.Printf("runtimeCache: set failed for key %q: %v", key, err)
	}
}

// bossDataStore/bossDataLoad keep hash -> encrypted BOSS file bytes so the
// data request that follows a TaskSheet still matches the hash it advertised
// even if this process restarts in between. Redis is the shared tier; the
// in-process wiiuSysMsgDataCache/wscSpotPassDataCache maps stay as a
// fail-open fallback if Redis is down.
const bossDataTTL = time.Hour

func bossDataStore(m *sync.Map, hash string, data []byte) {
	m.Store(hash, data)
	if err := runtimeCacheClient.Set(context.Background(), "bossdata:"+hash, data, bossDataTTL).Err(); err != nil {
		log.Printf("runtimeCache: set failed for bossdata %s: %v", hash, err)
	}
}

func bossDataLoad(m *sync.Map, hash string) ([]byte, bool) {
	if v, ok := m.Load(hash); ok {
		return v.([]byte), true
	}
	data, err := runtimeCacheClient.Get(context.Background(), "bossdata:"+hash).Bytes()
	if err != nil {
		return nil, false
	}
	m.Store(hash, data)
	return data, true
}

func runtimeCacheGetBytes(ctx context.Context, key string) ([]byte, bool) {
	val, err := runtimeCacheClient.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return val, true
}

func runtimeCacheSetBytes(ctx context.Context, key string, value []byte, ttl time.Duration) {
	if err := runtimeCacheClient.Set(ctx, key, value, ttl).Err(); err != nil {
		log.Printf("runtimeCache: set failed for key %q: %v", key, err)
	}
}

// policylistUpdateTimeRe matches PolicyList's <UpdateTime>YYYY-MM-DDTHH:MM:SS+0000</UpdateTime>.
var policylistUpdateTimeRe = regexp.MustCompile(`<UpdateTime>[^<]+</UpdateTime>`)

// fixPolicylistUpdateTime decompresses (if needed) a policylist response body
// and replaces a malformed <UpdateTime> with a correctly-formatted one.
// 2026-09-17: originally always stamped time.Now() on every single request,
// which would make the console think the policy changed on every poll even
// when Pretendo's real content was identical, forcing needless
// re-processing/re-download. Now only advances the timestamp when the
// content (with the UpdateTime field itself excluded from the comparison)
// actually differs from the last response seen for this cacheKey (persisted
// in runtimeCache, so this survives account-proxy restarts too) - otherwise
// reuses the same UpdateTime already issued, so an unchanged policy reads as
// unchanged. changed is false (body nil) if no UpdateTime tag was found, so
// the caller can leave the response alone.
func fixPolicylistUpdateTime(body []byte, contentEncoding string, cacheKey string) ([]byte, bool, error) {
	plain := body
	if contentEncoding == "br" {
		decoded, err := io.ReadAll(brotli.NewReader(bytes.NewReader(body)))
		if err != nil {
			return nil, false, fmt.Errorf("brotli decode: %w", err)
		}
		plain = decoded
	}

	if !policylistUpdateTimeRe.Match(plain) {
		return nil, false, nil
	}

	normalized := policylistUpdateTimeRe.ReplaceAll(plain, []byte("<UpdateTime/>"))
	hash := fmt.Sprintf("%x", sha256.Sum256(normalized))

	ctx := context.Background()
	redisKey := "policylist:" + cacheKey
	var updateTime string
	if prev, ok := runtimeCacheGet(ctx, redisKey); ok {
		if parts := strings.SplitN(prev, "|", 2); len(parts) == 2 && parts[0] == hash {
			updateTime = parts[1]
		}
	}
	if updateTime == "" {
		updateTime = time.Now().UTC().Format("2006-01-02T15:04:05")
		runtimeCacheSet(ctx, redisKey, hash+"|"+updateTime, 7*24*time.Hour)
	}

	replacement := fmt.Sprintf("<UpdateTime>%s+0000</UpdateTime>", updateTime)
	fixed := policylistUpdateTimeRe.ReplaceAll(plain, []byte(replacement))
	return fixed, true, nil
}

// scannerProbeRe matches common vulnerability-scanner probe paths (.env dumps, wp-config,
// Spring actuator, Laravel ignition, .git/config, etc.) that constantly hit the generic
// proxy fallbacks below on our various *.pretendo.cc / own-domain hosts. Logged with a
// distinct "scanner probe" tag so this traffic doesn't blend into genuine upstream-error
// noise when grepping the logs for real outages.
var scannerProbeRe = regexp.MustCompile(`(?i)(\.env(\.|$|/)|wp-config|wp-admin|wp-login|wp-content|\.git/(config|HEAD)|\bactuator/|_ignition/|phpunit|eval-stdin|xmlrpc\.php|\.(bak|swp|old)$|\.DS_Store$|id_rsa|\.htaccess$|boaform|/cgi-bin/|vendor/phpunit|\.aws/credentials|debug/default/view|crusader-404-probe|/\.\./|__vite_rsc_findSourceMapURL)`)

func isScannerProbe(path string) bool {
	return scannerProbeRe.MatchString(path)
}

// handleGenericPretendoProxy transparently forwards a request to the real Pretendo
// server at the same hostname, unchanged. Fallback for any *.pretendo.cc host we
// haven't explicitly built handling for (e.g. BOSS CDN/content domains other than
// npdl.cdn.pretendo.cc) - rather than adding a one-off cert/route/handler for every
// domain a title happens to touch, unknown pretendo.cc hosts default to "just work
// like real Pretendo" and only get a specific override (like handleNpdlCDN's
// dstsetting fix) when something's actually known to need one.
func handleGenericPretendoProxy(w http.ResponseWriter, r *http.Request) {
	fullTarget := "https://" + r.Host + r.URL.Path
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}
	proxyReq, err := http.NewRequest(r.Method, fullTarget, r.Body)
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Host = r.Host

	resp, err := wiiUHTTPClient.Do(proxyReq)
	if err != nil {
		if isScannerProbe(r.URL.Path) {
			log.Printf("generic pretendo.cc proxy: scanner probe %s %s: %v", r.Method, fullTarget, err)
		} else {
			log.Printf("generic pretendo.cc proxy: upstream error for %s: %v", fullTarget, err)
		}
		logUpstreamFail(r, fullTarget, "error")
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
	log.Printf("generic pretendo.cc proxy: %s %s -> %d", r.Method, fullTarget, resp.StatusCode)
	if upstreamStatusFailed(resp.StatusCode) {
		logUpstreamFail(r, fullTarget, strconv.Itoa(resp.StatusCode))
	}
}

// knownOLVHosts are the nicochristmann.net hostnames that are genuinely Miiverse/OLV
// traffic and should keep going through handleOLV's normal Juxt/miiverse-api
// forwarding below - everything else on our domain falls through to
// handleGenericNicochristmannProxy instead.
var knownOLVHosts = map[string]bool{
	"olv.nicochristmann.net":        true,
	"portal.olv.nicochristmann.net": true,
	"ctr.olv.nicochristmann.net":    true,
	"olv3ds.nicochristmann.net":     true,
	// The 3DS's Miiverse discovery on the short domain: without it the request
	// went to Pretendo's discovery, which pointed the console at Pretendo's
	// Miiverse, where our service token is invalid (015-5016 when posting).
	"discovery.olv.nicoch.net": true,
}

// handleGenericOwnDomainProxy is the counterpart to handleGenericPretendoProxy, for
// after the Nimbus patches were changed to redirect everything to our own domain(s)
// instead of pretendo.cc directly (so we can selectively intercept specific titles,
// like Swapdoodle's HPP traffic via NASC, without needing Pretendo's cooperation).
// Any host on one of our own domains that we haven't built specific handling for is
// reversed back to the real *.pretendo.cc host Pretendo's own Nimbus fork would have
// produced (both are ultimately substituted from the same handful of real Nintendo
// domains) and proxied through transparently, so nothing not explicitly overridden
// changes behavior - this is purely about being ABLE to intercept, not intercepting
// by default. ownSuffix is whichever of our domains matched (".nicochristmann.net"
// or ".nicoch.net").
func handleGenericOwnDomainProxy(w http.ResponseWriter, r *http.Request, ownSuffix string) {
	realHost := strings.TrimSuffix(r.Host, ownSuffix) + ".pretendo.cc"
	fullTarget := "https://" + realHost + r.URL.Path
	if r.URL.RawQuery != "" {
		fullTarget += "?" + r.URL.RawQuery
	}
	proxyReq, err := http.NewRequest(r.Method, fullTarget, r.Body)
	if err != nil {
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	proxyReq.Host = realHost

	resp, err := wiiUHTTPClient.Do(proxyReq)
	if err != nil {
		if isScannerProbe(r.URL.Path) {
			log.Printf("generic %s proxy: scanner probe %s %s: %v", ownSuffix, r.Method, fullTarget, err)
		} else {
			log.Printf("generic %s proxy: upstream error for %s: %v", ownSuffix, fullTarget, err)
		}
		logUpstreamFail(r, fullTarget, "error")
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
	log.Printf("generic %s proxy: %s %s -> %s -> %d", ownSuffix, r.Method, r.Host, fullTarget, resp.StatusCode)
	if upstreamStatusFailed(resp.StatusCode) {
		logUpstreamFail(r, fullTarget, strconv.Itoa(resp.StatusCode))
	}
}

// upstreamStatusFailed is a Pretendo answer that counts as a failed request
// for fail2ban: not found (what path scanners get) or a server error.
func upstreamStatusFailed(code int) bool {
	return code == http.StatusNotFound || code >= 500
}

// logUpstreamFail writes the line fail2ban's "pretendo-upstream" jail counts
// (/etc/fail2ban/filter.d/pretendo-upstream.conf: more than 25 in 2 hours bans
// the address for 3 days). peer is the TCP peer from nginx's PROXY protocol
// header, which a client cannot forge; X-Forwarded-For (realIP) can be, so it
// is logged for reference only. Relayed players share their relay's peer
// address, which the jail ignores.
func logUpstreamFail(r *http.Request, target, reason string) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	log.Printf("upstream-fail peer=%s client=%s reason=%s %s %s", peer, realIP(r), reason, r.Method, target)
}

// handleOLV forwards OLV discovery/API requests to miiverse-api on port 8080.
func handleOLV(w http.ResponseWriter, r *http.Request) {
	// Anything on a real pretendo.cc domain other than our own known OLV discovery
	// host is not Miiverse traffic at all - fall through to a transparent proxy
	// instead of feeding it into the Juxt/miiverse-api forwarding below.
	// (Re-enabled 2026-08-23: the real cause of the Wii U regression these were
	// briefly blamed for was a getCert() cert-ordering bug - see
	// feedback_wildcard_cert_ordering.md - not this routing logic. Confirmed Wii U
	// works with the cert fix alone; these were never the actual problem.)
	if strings.HasSuffix(r.Host, ".pretendo.cc") && r.Host != "discovery.olv.pretendo.cc" {
		handleGenericPretendoProxy(w, r)
		return
	}
	if strings.HasSuffix(r.Host, ".nicochristmann.net") && !knownOLVHosts[r.Host] {
		handleGenericOwnDomainProxy(w, r, ".nicochristmann.net")
		return
	}
	if strings.HasSuffix(r.Host, ".nicoch.net") && !knownOLVHosts[r.Host] {
		handleGenericOwnDomainProxy(w, r, ".nicoch.net")
		return
	}
	// Match Juxt's own detectVersion.ts logic: anything not explicitly a Wii U
	// UA is treated as 'ctr' (3DS) - don't assume a specific 3DS UA substring,
	// since that was never confirmed against a real device (see TLS ClientHello
	// with empty SNI, confirmed to be the 3DS, whose UA didn't match "Nintendo 3DS").
	is3DS := !strings.Contains(r.UserAgent(), "Nintendo WiiU")
	var reqBodyCopy []byte
	if is3DS {
		reqBodyCopy, _ = io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(reqBodyCopy))
	}
	// CDN assets: proxy directly to S3 so the Wii U (which trusts only our cert) can load them.
	for _, prefix := range cdnPrefixes {
		if strings.HasPrefix(r.URL.Path, prefix) {
			s3URL := "https://olv-data.sos-de-fra-1.exo.io" + r.RequestURI
			resp, err := http.Get(s3URL)
			if err != nil {
				http.Error(w, "cdn error", http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vs := range resp.Header {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			io.Copy(w, resp.Body)
			return
		}
	}
	// API requests go to miiverse-api; everything else to juxt-ui
	port := "8081"
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		port = "8080"
	}
	target := "http://127.0.0.1:" + port + r.RequestURI
	req, err := http.NewRequest(r.Method, target, r.Body)
	if err != nil {
		log.Printf("OLV proxy: %s %s -> build request error: %v", r.Method, r.URL.Path, err)
		http.Error(w, "proxy error", http.StatusInternalServerError)
		return
	}
	req.Header = r.Header.Clone()
	req.Host = "olv.nicochristmann.net"
	if ip := realIP(r); ip != "" {
		req.Header.Set("X-Real-IP", ip)
		req.Header.Set("X-Forwarded-For", ip)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		// A write to Miiverse content: every relay's content cache is now suspect
		// (the "full resync"); relays flush the moment they hear this.
		announceInvalidation("content:all")
	}
	if err != nil {
		log.Printf("OLV proxy: %s %s -> 127.0.0.1:%s upstream error: %v", r.Method, r.URL.Path, port, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	// olv.nicochristmann.net (host/api_host in the discovery XML, and every
	// hardcoded https://olv.nicochristmann.net/... asset/icon URL Juxt renders
	// into HTML) is shared with Wii U and still signed by the 4096-bit CA,
	// which 3DS's AddRootCA cave doesn't trust (it only fits a 2048-bit CA -
	// see the discovery_string/rootca.der change in the Nimbus fork). A single
	// untrusted preload/image URL is enough for CTR WebKit to abort loading
	// the rest of the page's resources, including the trailing <script> tag -
	// which is why the toolbar/navbar JS never even got requested. Rewrite
	// every occurrence, in both the XML discovery fields and HTML asset URLs,
	// to the 3DS-only, 2048-bit-CA-signed host - without touching what Wii U
	// receives.
	var respBodyCopy []byte
	if is3DS {
		raw, _ := io.ReadAll(resp.Body)
		raw = bytes.ReplaceAll(raw, []byte(">olv.nicochristmann.net<"), []byte(">olv3ds.nicochristmann.net<"))
		raw = bytes.ReplaceAll(raw, []byte("https://olv.nicochristmann.net"), []byte("https://olv3ds.nicochristmann.net"))
		respBodyCopy = raw
	}
	for k, vs := range resp.Header {
		// Node/Express's own "Keep-Alive: timeout=5" is a local implementation
		// detail that Cloudflare strips when proxying Pretendo's real responses -
		// a real console never sees it there. Drop it here too.
		if strings.EqualFold(k, "Keep-Alive") {
			continue
		}
		if is3DS && strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if is3DS {
		w.Header().Set("Content-Length", strconv.Itoa(len(respBodyCopy)))
	}
	// Forcing "Connection: close" here (removed) made every 3DS image/asset
	// request open a brand-new TLS handshake instead of reusing one - the
	// 3DS's ssl:C module can't reliably sustain many concurrent handshakes to
	// the same host, which is what caused the intermittent "unexpected
	// message" alerts (a genuine TLS Alert record from the 3DS itself,
	// confirmed via a raw packet capture) on parallel icon loads. Let
	// upstream's own Connection: keep-alive pass through instead.
	w.WriteHeader(resp.StatusCode)
	if is3DS {
		w.Write(respBodyCopy)
		logOLV3DSExchange(r, reqBodyCopy, resp.StatusCode, resp.Header, respBodyCopy)
		return
	}
	n, _ := io.Copy(w, resp.Body)
	log.Printf("OLV proxy: %s %s -> 127.0.0.1:%s status=%d bytes=%d", r.Method, r.URL.Path, port, resp.StatusCode, n)
}

// startOLVProxy starts a TLS 1.0+ capable HTTPS proxy on port 7443 for OLV.
// Nginx stream passes olv.nicochristmann.net, discovery.olv.nintendo.net, and
// api.olv.nintendo.net TCP here - the latter is hit directly by nn_olv for
// community/post calls (GET .../v1/communities/*/posts, POST .../v1/posts), not
// just the discovery bootstrap, per real endpoint captures shared on the Pretendo
// forum. Inkay's DNS hook redirects it the same way as discovery.olv.nintendo.net.
func startOLVProxy() {
	baseCerts := "/nico-pretendo-bridge/certs"
	olvCert, err := tls.LoadX509KeyPair(baseCerts+"/olv-nicochristmann-net.crt", baseCerts+"/olv-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("olv cert: %v", err)
	}
	nintendoCert, err := tls.LoadX509KeyPair(baseCerts+"/discovery-olv-nintendo-net.crt", baseCerts+"/discovery-olv-nintendo-net.key")
	if err != nil {
		log.Fatalf("nintendo discovery cert: %v", err)
	}
	nintendoAPICert, err := tls.LoadX509KeyPair(baseCerts+"/api-olv-nintendo-net.crt", baseCerts+"/api-olv-nintendo-net.key")
	if err != nil {
		log.Fatalf("nintendo api cert: %v", err)
	}
	pretendoCert, err := tls.LoadX509KeyPair(baseCerts+"/discovery-olv-pretendo-cc.crt", baseCerts+"/discovery-olv-pretendo-cc.key")
	if err != nil {
		log.Fatalf("pretendo discovery cert: %v", err)
	}
	// TEMPORARY — see handleBossCapture doc comment.
	bossCert, err := tls.LoadX509KeyPair(baseCerts+"/boss-nicochristmann-net.crt", baseCerts+"/boss-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("boss capture cert: %v", err)
	}
	// 3DS-only discovery host, signed by a separate 2048-bit CA sized to fit the
	// Nimbus miiverse patch's fixed 848-byte AddRootCA cave - the shared
	// nicochristmann-nn-ca.crt (4096-bit) overflows that cave by 517 bytes.
	olv3dsCert, err := tls.LoadX509KeyPair(baseCerts+"/3ds/olv3ds-nicochristmann-net.crt", baseCerts+"/3ds/olv3ds-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("3ds olv cert: %v", err)
	}
	// n3ds_host from the discovery response - only ever contacted by 3DS
	// (Wii U doesn't read this field), so safe to re-sign with the 3DS CA too.
	ctrOlvCert, err := tls.LoadX509KeyPair(baseCerts+"/3ds/ctr-olv-nicochristmann-net.crt", baseCerts+"/3ds/ctr-olv-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("3ds ctr.olv cert: %v", err)
	}
	// HPP relay - see handleHPPCapture's doc comment. Cert trust doesn't matter here:
	// the Nimbus ssl:C patch disables root CA verification system-wide.
	hppRelayCert, err := tls.LoadX509KeyPair(baseCerts+"/hpp-relay-nicochristmann-net.crt", baseCerts+"/hpp-relay-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("hpp relay cert: %v", err)
	}
	// npdl.cdn.pretendo.cc - see handleNpdlCDN's doc comment.
	npdlCert, err := tls.LoadX509KeyPair(baseCerts+"/npdl-cdn-pretendo-cc.crt", baseCerts+"/npdl-cdn-pretendo-cc.key")
	if err != nil {
		log.Fatalf("npdl cdn cert: %v", err)
	}
	// whx.cdn.nintendo.net - Wii Street U's own CDN, a real Nintendo domain now
	// NXDOMAIN - see handleWiiStreetU's doc comment.
	whxCert, err := tls.LoadX509KeyPair(baseCerts+"/whx-cdn-nintendo-net.crt", baseCerts+"/whx-cdn-nintendo-net.key")
	if err != nil {
		log.Fatalf("whx cdn cert: %v", err)
	}
	// maps.googleapis.com - the REAL recovered Wii Street U client (see
	// wiistreetu-server/recovered/) requests this directly for the actual Google
	// Maps JS API, with Nintendo's own long-dead "Maps API for Business" (GME)
	// client ID (client=gme-nintendocoltd) - Google retired that whole program
	// years ago, so the real endpoint now just fails outright ("could not
	// connect to the server" on real hardware, confirmed 2026-12-15). Redirected
	// here the same way as whx.cdn.nintendo.net - see handleMapsAPIStub.
	mapsCert, err := tls.LoadX509KeyPair(baseCerts+"/maps-googleapis-com.crt", baseCerts+"/maps-googleapis-com.key")
	if err != nil {
		log.Fatalf("maps googleapis cert: %v", err)
	}
	// cbk2.google.com - the real, undocumented legacy "cbk" Street View
	// panorama/tile API (Config.StreetView.BASE_URL in MargeFile10.js), a
	// completely separate host+schema from maps.googleapis.com - see
	// handleStreetViewStub for why Street View fetch failures here are fatal
	// (reset the whole app to title), not just a missing feature.
	cbkCert, err := tls.LoadX509KeyPair(baseCerts+"/cbk2-google-com.crt", baseCerts+"/cbk2-google-com.key")
	if err != nil {
		log.Fatalf("cbk2 google cert: %v", err)
	}
	// Wii Street U's actual request handling (whx.cdn.nintendo.net,
	// maps.googleapis.com, cbk2.google.com) lives in its own process now - see
	// wiistreetu/wiistreetu.go - so a crash or resource exhaustion there (its
	// Street View bridging code has caused real incidents: a kernel conntrack
	// exhaustion and a Redis pool exhaustion, both in December 2026) can't take
	// down account-proxy's otherwise-unrelated responsibilities. This process
	// still owns the three TLS certs above (it's the one process on :443 doing
	// SNI dispatch for every spoofed host), and just reverse-proxies the
	// decrypted HTTP request on.
	wiiStreetUProxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:9192"})
	// My Photos (relay-admin/user_photos_page.go) - relay-admin's own plain
	// HTTP listener on 7575. TLS has to terminate here, not at relay-admin
	// itself: this process's OLV TLS listener is already tuned for the
	// 3DS's old/quirky TLS stack (TLS 1.0+, the handshake stagger, etc -
	// see startOLVProxy's own doc comments), which a bare Go TLS listener
	// in relay-admin would not be.
	userPhotosProxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:7575"})
	// relay-admin's own login/logout/dashboard redirects, and its session
	// cookie's own Path, are hardcoded to "/rvt/..." (correct behind
	// revivetendo-dashboard's nginx, which strips that prefix on the way
	// in) - there's no such prefix-stripping proxy in front of this
	// domain, so undo it the other way, on the way out, rather than touch
	// every one of those call sites (and the cookie Path matters even more
	// than the redirects: left as "/rvt/", the browser would never send
	// the session cookie back on this domain's own, unprefixed paths).
	userPhotosProxy.ModifyResponse = func(resp *http.Response) error {
		if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, "/rvt/") {
			resp.Header.Set("Location", strings.TrimPrefix(loc, "/rvt"))
		}
		cookies := resp.Header.Values("Set-Cookie")
		if len(cookies) > 0 {
			resp.Header.Del("Set-Cookie")
			for _, c := range cookies {
				c = strings.ReplaceAll(c, "Path=/rvt/", "Path=/")
				resp.Header.Add("Set-Cookie", c)
			}
		}
		log.Printf("3dsphotos: %s %s -> %d (%d bytes)", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, resp.ContentLength)
		return nil
	}
	// ReverseProxy is otherwise silent about failures - with no logging at
	// all on this path, a hung/dropped upload left nothing to diagnose it
	// from. ErrorHandler fires for anything that doesn't even make it to
	// ModifyResponse (relay-admin unreachable, the request context
	// cancelled/timed out, etc).
	userPhotosProxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("3dsphotos: %s %s -> proxy error: %v", r.Method, r.URL.Path, err)
		w.WriteHeader(http.StatusBadGateway)
	}
	// Larimar's Wii U portal (larimar.go), signed by the NN CA like olvCert.
	larimarCert, err := tls.LoadX509KeyPair(baseCerts+"/larimar-nicochristmann-net.crt", baseCerts+"/larimar-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("larimar cert: %v", err)
	}
	// Fallback for any *.pretendo.cc host we haven't explicitly cased above - see
	// handleGenericPretendoProxy's doc comment. Cert trust doesn't matter (ssl:C
	// verification is disabled system-wide), this just needs the handshake to complete.
	wildcardPretendoCert, err := tls.LoadX509KeyPair(baseCerts+"/wildcard-pretendo-cc.crt", baseCerts+"/wildcard-pretendo-cc.key")
	if err != nil {
		log.Fatalf("wildcard pretendo cert: %v", err)
	}
	// Fallback for any *.nicochristmann.net host we haven't explicitly cased above -
	// see handleGenericNicochristmannProxy's doc comment.
	wildcardNicoCert, err := tls.LoadX509KeyPair(baseCerts+"/wildcard-nicochristmann-net.crt", baseCerts+"/wildcard-nicochristmann-net.key")
	if err != nil {
		log.Fatalf("wildcard nicochristmann.net cert: %v", err)
	}
	// nicoch.net - http:C's generic substring redirect target (must stay <= 12
	// chars, see patches/http/src/main.s's comment on replacementPretendo).
	// CNAMEd (with all subdomains) to netcup-server.nicochristmann.net.
	wildcardNicochCert, err := tls.LoadX509KeyPair(baseCerts+"/wildcard-nicoch-net.crt", baseCerts+"/wildcard-nicoch-net.key")
	if err != nil {
		log.Fatalf("wildcard nicoch.net cert: %v", err)
	}

	getCert := func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
		switch chi.ServerName {
		case "discovery.olv.nintendo.net":
			return &nintendoCert, nil
		case "api.olv.nintendo.net":
			return &nintendoAPICert, nil
		case "discovery.olv.pretendo.cc":
			return &pretendoCert, nil
		case "boss.nicochristmann.net":
			return &bossCert, nil
		case "olv3ds.nicochristmann.net":
			return &olv3dsCert, nil
		case "ctr.olv.nicochristmann.net":
			return &ctrOlvCert, nil
		case "hpp-relay.nicochristmann.net":
			return &hppRelayCert, nil
		case "npdl.cdn.pretendo.cc":
			return &npdlCert, nil
		case "whx.cdn.nintendo.net":
			return &whxCert, nil
		case "maps.googleapis.com":
			return &mapsCert, nil
		case "cbk2.google.com":
			return &cbkCert, nil
		case "olv.nicochristmann.net", "portal.olv.nicochristmann.net":
			// Explicit despite being what the default branch would otherwise
			// serve anyway - these two were relying on falling through to
			// "default: return &olvCert" below, until the *.nicochristmann.net
			// wildcard check was added to that same default and started
			// intercepting them first, serving the wrong (wildcard) cert. 3DS
			// never noticed (ssl:C verification is disabled there entirely),
			// but this broke real Wii U Miiverse (confirmed 2026-08-23,
			// 116-1097 on multiple consoles) since Wii U's TLS stack actually
			// validates the cert. Keep this explicit so it can never regress
			// the same way again regardless of what's added to default.
			return &olvCert, nil
		case larimarPortalHost:
			// Explicit for the same reason: the Wii U validates it.
			return &larimarCert, nil
		default:
			if strings.HasSuffix(chi.ServerName, ".pretendo.cc") {
				return &wildcardPretendoCert, nil
			}
			if strings.HasSuffix(chi.ServerName, ".nicoch.net") {
				return &wildcardNicochCert, nil
			}
			if strings.HasSuffix(chi.ServerName, ".nicochristmann.net") {
				return &wildcardNicoCert, nil
			}
			return &olvCert, nil
		}
	}

	// is3DSSensitiveHost/stagger3DSHandshake are a 3DS-only gate, deliberately
	// separate from anything Wii U touches: a no-op for every hostname Wii U
	// ever connects to, so Wii U's dispatch/cert/TLS-version behavior is
	// provably unaffected by this. Added 2026-08-27 after nginx's
	// stream-sni.log and account-proxy's own TLS error log showed the real
	// 3DS's IP throwing genuine "tls: unexpected message" alerts, in bursts,
	// exactly matching feedback_3ds_ssl_concurrency's already-documented
	// finding that the 3DS's ssl:C module can't reliably survive multiple
	// concurrent TLS handshakes to us - e.g. a Swap Doodle manual "check for
	// notes" HPP call and a background BOSS ring check
	// (npdl.cdn.pretendo.cc) landing in the same second, confirmed via log
	// timestamps. Rather than touch the shared TLS accept path every Wii U
	// connection also goes through, this only engages for hostnames a Wii U
	// never requests. Uses the package-level staggerHandshakePerIP so the
	// same per-IP throttle state is shared with the ACT listener (port 6666)
	// below - a real 3DS hitting both in close succession (e.g. an ACT token
	// refresh right before a Swap Doodle HPP call) should still be
	// desynchronized against itself even across listeners.
	//
	// Bug found 2026-08-28: this was a complete no-op for real 3DS traffic
	// until now. The real 3DS's ssl:C sends NO SNI at all for these
	// connections (confirmed - see feedback_3ds_ssl_concurrency and the
	// nginx stream map's own `"" -> 127.0.0.1:7443` fallback, originally
	// added for exactly this reason on the Miiverse side), so
	// chi.ServerName is always "" for genuine 3DS HPP/BOSS traffic - which
	// matched none of the named hosts below, meaning the stagger never
	// engaged for the one client it was built for. A live capture right
	// before this fix showed a real 3DS burst (BOSS ring check,
	// notification-URL fetch, 3 HPP calls, an S3 download) all within 23
	// seconds, immediately followed by a 004-7010 - exactly the
	// unprotected-concurrency pattern this gate was supposed to prevent.
	// Empty SNI is safe to treat as 3DS-sensitive: real Wii U's TLS stack
	// actually validates certs (see feedback_wildcard_cert_ordering), so it
	// depends on sending correct SNI to get the right cert back - it has
	// never been observed sending an empty one to this listener.
	//
	// Bug found 2026-09-15: despite the name, this is no longer 3DS-only.
	// account-proxy's new per-handshake ClientHello logging (see
	// feedback_wsc_disconnected_from_internet) caught a real Wii U (PID
	// 1532880379, mid WSC session per wsc-secure.log) opening two TLS
	// connections to portal.olv.nicochristmann.net and
	// olv.nicochristmann.net two seconds apart - both failing with the
	// exact same "tls: unexpected message" alert as the 3DS concurrency
	// bug, and both fingerprinted as genuine Wii U (pure legacy RSA/CBC
	// cipher list, no ECDHE/GCM). So Wii U's ssl module can hit the same
	// concurrent-handshake limit as the 3DS's when two OLV-family hosts are
	// requested in close succession (e.g. the Miiverse portal frame plus
	// the base OLV host) - this was previously excluded on the assumption
	// it was safe, which this capture disproves. Added both hostnames
	// below; this is very likely the real cause behind the user-reported
	// WSC "disconnected from the Internet" errors, separate from (and in
	// addition to) the account-listener stagger-cascade bug fixed earlier
	// the same day.
	is3DSSensitiveHost := func(serverName string) bool {
		if serverName == "" {
			return true
		}
		switch serverName {
		case "olv3ds.nicochristmann.net", "ctr.olv.nicochristmann.net", "npdl.cdn.pretendo.cc", "nasc.nicochristmann.net",
			"olv.nicochristmann.net", "portal.olv.nicochristmann.net", larimarPortalHost:
			return true
		}
		return serverName == "hpp-"+swapdoodleGameServerID+"-l1.n.app.nicoch.net"
	}

	// stagger3DSHandshake delays this handshake just enough (capped, bounded
	// per-IP) to avoid starting it at the exact same instant as another
	// in-flight handshake from the same remote IP to a 3DS-sensitive host -
	// cheap insurance against the concurrency limit above. Runs inside
	// GetConfigForClient, i.e. before the rest of the handshake proceeds for
	// this connection, so the delay actually desynchronizes the two
	// handshakes instead of just delaying our response after the fact.
	stagger3DSHandshake := func(chi *tls.ClientHelloInfo) {
		if !is3DSSensitiveHost(chi.ServerName) {
			return
		}
		if chi.Conn != nil {
			staggerHandshakePerIP(chi.Conn.RemoteAddr())
		}
	}

	// Built once and reused for every legacy (Wii U/3DS) connection below -
	// Go's TLS session-ticket resumption state (the STEK used to encrypt/
	// decrypt tickets) lives on the *tls.Config instance itself. Allocating
	// a fresh literal per-connection inside GetConfigForClient (as this used
	// to do) meant every single legacy connection got its own throwaway
	// ticket key, so a resumption ticket issued on one connection could
	// never be decrypted by the "config" handling the next one - forcing a
	// full asymmetric handshake every time even for the same console
	// reconnecting repeatedly within the same second. Confirmed live
	// 2026-08-27: nginx's stream-sni.log showed a real 3DS opening 6 brand
	// new TCP connections to hpp-...-l1.n.app.nicoch.net within ~2 seconds
	// for a single Swap Doodle "check for notes" round (one per HPP/S3-relay
	// call, no reuse) - on the 3DS's much weaker ARM11 CPU, paying full
	// handshake cost 6 times over is a very plausible source of the
	// perceived slowness/004-7010 client timeouts, independent of how fast
	// our own request handling is (measured ~100ms server-side per call,
	// including the real Exoscale S3 round trip). Sharing one Config lets
	// legitimate repeat connections from the same client resume cheaply
	// instead of redoing the full handshake.
	// One legacy config PER requested hostname instead of a single shared one,
	// each with its own random session-ticket key (found 2026-09-19). With one
	// shared config a ticket issued on a connection for olv.nicochristmann.net
	// was accepted when the same console connected to portal.olv.nicochristmann.net
	// (verified with openssl s_client -sess_in: "Reused" across SNIs), so the
	// resumed handshake carries no Certificate and the client keeps the OTHER
	// host's certificate. A strict client TLS stack can abort that with an
	// "unexpected message" alert - and Wii U consoles hit exactly that on the
	// olv/portal.olv pair, ~20-60 times a day, with no trace in the WSC logs.
	// Distinct ticket keys mean a ticket only resumes on the host it was issued
	// for, so repeat connections to the SAME host still resume cheaply (the
	// reason the config is shared across connections at all - see above) while
	// cross-host resumption falls back to a full handshake with its own cert.
	var (
		legacyCfgMu   sync.Mutex
		legacyCfgBySN = map[string]*tls.Config{}
	)
	legacyTLSCfgFor := func(serverName string) *tls.Config {
		key := strings.ToLower(serverName)
		legacyCfgMu.Lock()
		defer legacyCfgMu.Unlock()
		if cfg, ok := legacyCfgBySN[key]; ok {
			return cfg
		}
		cfg := &tls.Config{
			MinVersion:     tls.VersionTLS10,
			MaxVersion:     tls.VersionTLS12,
			CipherSuites:   wiiUCiphers,
			GetCertificate: getCert,
		}
		var ticketKey [32]byte
		if _, err := rand.Read(ticketKey[:]); err != nil {
			log.Printf("legacyTLSCfgFor(%q): could not generate a ticket key, using the default: %v", serverName, err)
		} else {
			cfg.SetSessionTicketKeys([][32]byte{ticketKey})
		}
		legacyCfgBySN[key] = cfg
		return cfg
	}
	tlsCfg := &tls.Config{
		// Default config for modern clients: TLS 1.2+ with standard cipher suites.
		MinVersion:     tls.VersionTLS12,
		GetCertificate: getCert,
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			recordClientHello(chi)
			stagger3DSHandshake(chi)
			// TLS 1.3 cipher IDs are 0x1301/1302/1303 — only modern clients send them.
			// The Wii U sends only CBC suites, so if none of these appear, it's a Wii U.
			for _, cs := range chi.CipherSuites {
				if cs == 0x1301 || cs == 0x1302 || cs == 0x1303 {
					return nil, nil // modern client: use base config (TLS 1.2/1.3)
				}
			}
			// Wii U/3DS: cap at TLS 1.2 to suppress the RFC 8446 downgrade sentinel
			// in ServerHello.Random, which their TLS 1.0/1.1 stacks reject.
			return legacyTLSCfgFor(chi.ServerName), nil
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:7443")
	if err != nil {
		log.Fatalf("olv listen: %v", err)
	}
	// nginx's stream module does raw TCP passthrough for SNI-based routing to
	// this listener (no HTTP layer, so no X-Forwarded-For is possible) - every
	// connection here otherwise looks like it came from nginx itself
	// (127.0.0.1), silently breaking any IP-based lookup (e.g. fetchRealPID)
	// for real client identity. nginx now sends a PROXY protocol header ahead
	// of the TLS bytes (proxy_protocol on; in nginx.conf's stream block) so we
	// can recover the real client IP. Policy is USE (not the library's default
	// REQUIRE) so a direct connection without the header - e.g. local testing -
	// still works instead of hanging on ErrNoProxyProtocol.
	proxyLn := &proxyproto.Listener{
		Listener: ln,
		Policy: func(net.Addr) (proxyproto.Policy, error) {
			return proxyproto.USE, nil
		},
	}
	tlsLn := tls.NewListener(proxyLn, tlsCfg)
	// A plain host switch instead of http.ServeMux: ServeMux silently 301-redirects
	// any request whose path isn't already "clean" (e.g. contains "//") to the
	// cleaned path before our handlers ever run. Real Nintendo NPNS requests
	// genuinely contain a double slash (/api/v//notifications.json) and don't
	// follow redirects, so that "helpful" stdlib behavior broke NPNS outright.
	dispatch := func(w http.ResponseWriter, r *http.Request) {
		if serveNPNSNotifications(w, r) || serveNPNSDeviceRegister(w, r) || serveTagayaVersionlist(w, r) {
			return
		}
		switch r.Host {
		case "boss.nicochristmann.net": // see handleBossCapture doc comment.
			handleBossCapture(w, r)
		case "hpp-relay.nicochristmann.net": // TEMPORARY — see handleHPPCapture doc comment.
			handleHPPCapture(w, r)
		case "npdl.cdn.pretendo.cc", "npdl.cdn.nicochristmann.net", "npdl.cdn.nicoch.net":
			handleNpdlCDN(w, r)
		case "whx.cdn.nintendo.net", "maps.googleapis.com", "cbk2.google.com":
			wiiStreetUProxy.ServeHTTP(w, r)
		case "olv-3dsphotos.nicochristmann.net":
			// The real thing - served directly.
			userPhotosProxy.ServeHTTP(w, r)
		case "3dsphotos.nicoch.net":
			// Publicly advertised name (short, easy to type on the 3DS
			// keyboard) - just a redirect to the real domain above.
			http.Redirect(w, r, "https://olv-3dsphotos.nicochristmann.net"+r.URL.RequestURI(), http.StatusFound)
		case "conntest.nicochristmann.net", "conntest.nicoch.net":
			handleConnTest(w, r)
		case "nasc.nicochristmann.net":
			handleNASC(w, r)
		case "hpp-" + swapdoodleGameServerID + "-l1.n.app.nicoch.net":
			if strings.HasPrefix(r.URL.Path, "/s3relay/") {
				handleSwapdoodleS3Relay(w, r)
			} else {
				handleSwapdoodleHPP(w, r)
			}
		case "ninja.ctr.shop.nicoch.net":
			handleNinjaShop(w, r)
		case "ecs.c.shop.nicoch.net":
			handleECS(w, r)
		case "nus.c.shop.nicoch.net":
			handleNUSShop(w, r)
		case "rvta.nicoch.net":
			handleRvta(w, r)
		case "samurai.nicoch.net":
			handleSamurai(w, r)
		case "samurai.wup.shop.nicoch.net":
			handleWiiUShop(w, r)
		case larimarPortalHost:
			handleLarimar(w, r)
		case "ccif.nicoch.net":
			handleShopStub(w, r)
		case "ias.c.shop.nicoch.net":
			handleIAS(w, r)
		case "cas.c.shop.nicoch.net":
			handleCAS(w, r)
		case "npvk.app.nicoch.net", "npvk.app.nicochristmann.net":
			handleNPVK(w, r)
		case "nppl.c.app.nicoch.net", "npts.c.app.nicoch.net":
			handle3DSBossPolicylist(w, r, ".nicoch.net")
		case "nppl.c.app.nicochristmann.net", "npts.c.app.nicochristmann.net":
			handle3DSBossPolicylist(w, r, ".nicochristmann.net")
		default:
			// Shop-looking hosts we don't route land in the OLV handler and
			// would otherwise vanish; log them so a mis-patched mint/nim URL
			// shows up (e.g. a host that isn't in the switch above).
			if h := strings.ToLower(r.Host); strings.Contains(h, "shop") || strings.Contains(h, "ninja") || strings.Contains(h, "samurai") || strings.Contains(h, "ccif") || strings.Contains(h, "eshop") || strings.HasPrefix(h, "ecs.") || strings.HasPrefix(h, "nus.") {
				log.Printf("dispatch: UNROUTED shop-like host=%q %s %s from %s", r.Host, r.Method, r.URL.RequestURI(), realIP(r))
			}
			handleOLV(w, r)
		}
	}
	srv := &http.Server{
		Handler:  http.HandlerFunc(dispatch),
		ErrorLog: log.New(tlsHandshakeErrorWriter{}, "", log.LstdFlags),
		// No timeouts here at all meant a stalled/dropped connection (the
		// 3DS's weak WiFi doing this to a 3DS Photos upload is what
		// surfaced it) could leave a request hanging forever, since
		// nothing ever bounded how long a read or write could sit idle.
		// Generous enough that nothing else on this shared listener -
		// mostly small request/response Nintendo-API-style traffic -
		// should ever legitimately need more.
		ReadTimeout:  5 * time.Minute,
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  2 * time.Minute,
	}
	log.Printf("OLV proxy listening on 127.0.0.1:7443")
	if err := srv.Serve(tlsLn); err != nil {
		log.Fatalf("olv server: %v", err)
	}
}

// --- Ninja/ECS/NUS eShop shop-server handlers ---
//
// nim's own hardcoded hostnames (ecs.c.shop.nintendowifi.net, ninja.ctr.shop.
// nintendo.net, nus.c.shop.nintendowifi.net) were statically patched to
// *.nicoch.net in the Nimbus fork (patches/nim/src/main.s there) - Pretendo
// doesn't run a real eShop/nim backend, and Nintendo's own eShop shut down in
// 2023, so there's nothing else to fall through to. Confirmed 2026-09-16 via
// a real dumped nim code.bin (see project_badge_arcade memory) that the
// bootstrap sequence is service_hosts -> country -> (session open) ->
// balance, all plain JSON, before ever reaching the SOAP-based ECS purchase
// call.
//
// Real-world reference for the Ninja JSON shapes and ECS SOAP envelope
// structure: ReShop-3ds's MIT-licensed Ninja/ECS server repos
// (github.com/ReShop-3ds/{Ninja,ECS}) - adapted here (real PIDs via
// fetchRealPID, not a separate device-account DB), not copied verbatim.
// Their ECS server only covers GetAccountStatus/AccountListETicketIds/
// DeleteSavedCard (their own scope was restoring access to already-owned
// tickets, not new purchases) - the actual purchase-completion SOAP method
// name and fields are still unconfirmed anywhere we could find, so
// handleECS's default case logs the full raw request and best-effort echoes
// a generic success in the same envelope conventions, so the next real
// "buy plays" attempt captures the ground truth to build a real handler
// from instead of guessing further.
//
// Goal is just "buy plays" succeeding with a generous free balance - not a
// full eShop reimplementation.

type soapField struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type soapMethod struct {
	XMLName xml.Name
	Fields  []soapField `xml:",any"`
}

type soapEnvelope struct {
	Body struct {
		Method soapMethod `xml:",any"`
	} `xml:"Body"`
}

func soapFieldValue(fields []soapField, name string) string {
	for _, f := range fields {
		if f.XMLName.Local == name {
			return f.Value
		}
	}
	return ""
}

// captureShopRequest logs one line per eShop request (see clientTag's doc
// comment for why this no longer writes a per-request file to disk).
func captureShopRequest(label string, r *http.Request, body []byte) {
	log.Printf("shop %s: %s %s %s Host=%s bodyBytes=%d", label, clientTag(r), r.Method, r.URL.RequestURI(), r.Host, len(body))
}

// ninjaTextPlainFile lists client IPs (one per line, # comments) whose ninja shop replies are sent as
// "text/plain" instead of "application/json". nim's ninja response check (FUN_00117958) requires a
// Content-Type starting with "text/plain" and returns 0xC920D086 (005-4034) otherwise. Re-read on every
// call; no file, no effect.
const ninjaTextPlainFile = "/nico-pretendo-bridge/log/ninja-text-plain-ips.txt"

func ninjaContentType(r *http.Request) string {
	if raw, err := os.ReadFile(ninjaTextPlainFile); err == nil {
		ip := realIP(r)
		for _, line := range strings.Split(string(raw), "\n") {
			if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") && l == ip {
				return "text/plain"
			}
		}
	}
	return "application/json"
}

// ninjaLocale remembers each console's shop country/language (client IP -> {country, lang}).
var ninjaLocale sync.Map

// RevivetendoCoin wallet: every account gets ninjaCoinDaily coins per UTC day,
// unused coins roll over, and the daily grant only tops the balance up while it is
// below ninjaCoinCap (never past it). Packs themselves cannot be banked: buying one
// starts the rounds immediately, so only coins are stored. The grant
// is applied lazily on every read/spend (missed days accumulate up to the cap),
// so there is no cron job. One "5 Runden" pack costs ninjaPackPrice coins, so
// the free daily grant buys ninjaCoinDaily/ninjaPackPrice packs per day.
const (
	ninjaCoinCap   = 500 // coins can be banked up to this; the free daily grant stops at it
	ninjaCoinDaily = 1   // 1 free pack (= 5 rounds) per day - kept low to cover server costs
	ninjaPackPrice = 1   // keep the literal "1.00" amounts in the CAS ListItems, ECS GetTaxes and prepurchase_info responses in sync
)

// walletApply grants any pending daily coins inside tx and returns the balance.
func walletApply(tx *sql.Tx, pid uint32) (int, error) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	var bal int
	var last time.Time
	err := tx.QueryRow(`SELECT balance, last_grant FROM coin_wallets WHERE pid=$1 FOR UPDATE`, int64(pid)).Scan(&bal, &last)
	if err == sql.ErrNoRows {
		_, err = tx.Exec(`INSERT INTO coin_wallets(pid, balance, last_grant) VALUES($1,$2,$3)`, int64(pid), ninjaCoinDaily, today)
		return ninjaCoinDaily, err
	}
	if err != nil {
		return 0, err
	}
	if days := int(today.Sub(last.UTC().Truncate(24*time.Hour)) / (24 * time.Hour)); days > 0 {
		if bal < ninjaCoinCap {
			bal += days * ninjaCoinDaily
			if bal > ninjaCoinCap {
				bal = ninjaCoinCap
			}
		}
		if _, err = tx.Exec(`UPDATE coin_wallets SET balance=$2, last_grant=$3 WHERE pid=$1`, int64(pid), bal, today); err != nil {
			return 0, err
		}
	}
	return bal, nil
}

// walletBalance returns pid's current balance (after the daily grant). On any
// error it fails open with the daily amount so a DB hiccup never blocks the shop.
func walletBalance(pid uint32) int {
	tx, err := db.Begin()
	if err != nil {
		return ninjaCoinDaily
	}
	defer tx.Rollback()
	bal, err := walletApply(tx, pid)
	if err != nil {
		log.Printf("wallet: balance for %d: %v", pid, err)
		return ninjaCoinDaily
	}
	tx.Commit()
	return bal
}

// walletSpend debits amount if the balance covers it. Returns the resulting
// balance and whether the debit happened.
func walletSpend(pid uint32, amount int) (int, bool) {
	tx, err := db.Begin()
	if err != nil {
		return 0, false
	}
	defer tx.Rollback()
	bal, err := walletApply(tx, pid)
	if err != nil {
		log.Printf("wallet: spend for %d: %v", pid, err)
		return 0, false
	}
	if bal < amount {
		tx.Commit()
		return bal, false
	}
	bal -= amount
	if _, err = tx.Exec(`UPDATE coin_wallets SET balance=$2 WHERE pid=$1`, int64(pid), bal); err != nil {
		log.Printf("wallet: spend update for %d: %v", pid, err)
		return 0, false
	}
	tx.Exec(`INSERT INTO coin_ledger(pid, delta, balance_after, reason) VALUES($1,$2,$3,'purchase')`, int64(pid), -amount, bal)
	tx.Commit()
	return bal, true
}

// walletSpendRef is walletSpend for an external caller (handleInternalCoinsSpend)
// that needs the debit to be idempotent: a ref that has already been charged
// just returns the balance recorded for it instead of charging twice, so a
// retried call after a network timeout can't double-charge. ok is false only
// for insufficient balance - a duplicate ref is still a success.
func walletSpendRef(pid uint32, amount int, reason, ref string) (bal int, ok bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	cur, err := walletApply(tx, pid)
	if err != nil {
		return 0, false, err
	}
	if ref != "" {
		var existing int
		err := tx.QueryRow(`SELECT balance_after FROM coin_ledger WHERE ref = $1`, ref).Scan(&existing)
		if err == nil {
			return existing, true, tx.Commit()
		}
		if err != sql.ErrNoRows {
			return 0, false, err
		}
	}
	if cur < amount {
		return cur, false, tx.Commit()
	}
	bal = cur - amount
	if _, err = tx.Exec(`UPDATE coin_wallets SET balance=$2 WHERE pid=$1`, int64(pid), bal); err != nil {
		return 0, false, err
	}
	var refArg interface{}
	if ref != "" {
		refArg = ref
	}
	if _, err = tx.Exec(`INSERT INTO coin_ledger(pid, delta, balance_after, reason, ref) VALUES($1,$2,$3,$4,$5)`,
		int64(pid), -amount, bal, reason, refArg); err != nil {
		return 0, false, err
	}
	return bal, true, tx.Commit()
}

// walletAdjust adds delta coins (negative to remove), or sets the balance to *absolute when given, on pid's wallet and records
// it in coin_ledger. Unlike the free daily grant this is NOT limited by
// ninjaCoinCap, so supporter coins can be banked above it; the balance only
// floors at 0. A non-empty ref makes the call idempotent: a repeated ref is
// ignored and applied=false is returned.
func walletAdjust(pid uint32, delta int, absolute *int, reason, ref string) (bal int, applied bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	cur, err := walletApply(tx, pid)
	if err != nil {
		return 0, false, err
	}
	bal = cur + delta
	if absolute != nil {
		bal = *absolute
		delta = bal - cur
	}
	if bal < 0 {
		bal = 0
		delta = -cur
	}
	var refArg interface{}
	if ref != "" {
		refArg = ref
	}
	res, err := tx.Exec(`INSERT INTO coin_ledger(pid, delta, balance_after, reason, ref) VALUES($1,$2,$3,$4,$5) ON CONFLICT (ref) DO NOTHING`,
		int64(pid), delta, bal, reason, refArg)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cur, false, nil
	}
	if _, err = tx.Exec(`UPDATE coin_wallets SET balance=$2 WHERE pid=$1`, int64(pid), bal); err != nil {
		return 0, false, err
	}
	return bal, true, tx.Commit()
}

// handleInternalCoinsAdd is the external "add funds" hook (e.g. a future Patreon
// webhook). It lives on the localhost-only internal listener and additionally
// requires the PN_COIN_ADMIN_TOKEN secret in the X-Coin-Token header; with no
// token configured it is disabled entirely.
//
//	POST /internal/coins/add
//	{"pnid":"SomePNID" | "pid":123, "amount":50 | "set":120, "reason":"patreon tier 2", "ref":"unique-id"}
func handleInternalCoinsAdd(w http.ResponseWriter, r *http.Request) {
	token := os.Getenv("PN_COIN_ADMIN_TOKEN")
	if token == "" {
		http.Error(w, "coin admin endpoint disabled (PN_COIN_ADMIN_TOKEN unset)", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !hmac.Equal([]byte(r.Header.Get("X-Coin-Token")), []byte(token)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		PNID   string `json:"pnid"`
		PID    uint32 `json:"pid"`
		Amount int    `json:"amount"`
		Set    *int   `json:"set"`
		Reason string `json:"reason"`
		Ref    string `json:"ref"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if (req.Set == nil && req.Amount == 0) || (req.Set != nil && req.Amount != 0) || req.Amount > 100000 || req.Amount < -100000 ||
		(req.Set != nil && (*req.Set < 0 || *req.Set > 1000000)) || len(req.Reason) > 200 || len(req.Ref) > 100 {
		http.Error(w, "invalid amount/reason/ref", http.StatusBadRequest)
		return
	}
	pid := req.PID
	if pid == 0 && req.PNID != "" {
		var p int64
		if err := db.QueryRow(`SELECT pid FROM pnid_cache WHERE lower(pnid)=lower($1)`, req.PNID).Scan(&p); err != nil {
			http.Error(w, "unknown pnid", http.StatusNotFound)
			return
		}
		pid = uint32(p)
	}
	if pid == 0 {
		http.Error(w, "need pnid or pid", http.StatusBadRequest)
		return
	}
	bal, applied, err := walletAdjust(pid, req.Amount, req.Set, req.Reason, req.Ref)
	if err != nil {
		log.Printf("coins/add: PID %d amount %d: %v", pid, req.Amount, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	log.Printf("coins/add: PID %d amount %+d reason=%q ref=%q applied=%v balance=%d", pid, req.Amount, req.Reason, req.Ref, applied, bal)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"pid":%d,"balance":%d,"applied":%v}`, pid, bal, applied)
}

// handleInternalCoinsSpend is the debit counterpart to handleInternalCoinsAdd,
// for a Revivetendo service that charges RevivetendoCoin for something but has
// no Postgres connection of its own (e.g. wsc-secure's WSC online pass - see
// its service_item.go) and so can't call walletSpend in-process. Same
// localhost-only internal listener and PN_COIN_ADMIN_TOKEN requirement.
//
//	POST /internal/coins/spend
//	{"pnid":"SomePNID" | "pid":123, "amount":3, "reason":"wsc 24h online pass", "ref":"unique-id"}
func handleInternalCoinsSpend(w http.ResponseWriter, r *http.Request) {
	token := os.Getenv("PN_COIN_ADMIN_TOKEN")
	if token == "" {
		http.Error(w, "coin admin endpoint disabled (PN_COIN_ADMIN_TOKEN unset)", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !hmac.Equal([]byte(r.Header.Get("X-Coin-Token")), []byte(token)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var req struct {
		PNID   string `json:"pnid"`
		PID    uint32 `json:"pid"`
		Amount int    `json:"amount"`
		Reason string `json:"reason"`
		Ref    string `json:"ref"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.Amount <= 0 || req.Amount > 100000 || len(req.Reason) > 200 || len(req.Ref) > 100 {
		http.Error(w, "invalid amount/reason/ref", http.StatusBadRequest)
		return
	}
	pid := req.PID
	if pid == 0 && req.PNID != "" {
		var p int64
		if err := db.QueryRow(`SELECT pid FROM pnid_cache WHERE lower(pnid)=lower($1)`, req.PNID).Scan(&p); err != nil {
			http.Error(w, "unknown pnid", http.StatusNotFound)
			return
		}
		pid = uint32(p)
	}
	if pid == 0 {
		http.Error(w, "need pnid or pid", http.StatusBadRequest)
		return
	}
	bal, ok, err := walletSpendRef(pid, req.Amount, req.Reason, req.Ref)
	if err != nil {
		log.Printf("coins/spend: PID %d amount %d: %v", pid, req.Amount, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	log.Printf("coins/spend: PID %d amount %d reason=%q ref=%q ok=%v balance=%d", pid, req.Amount, req.Reason, req.Ref, ok, bal)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"pid":%d,"balance":%d,"ok":%v}`, pid, bal, ok)
}

// ninjaBalanceJSON formats a balance like the real service's balance object.
func ninjaBalanceJSON(bal int) string {
	return fmt.Sprintf(`{"amount":"%d,00 %s","currency":"ECOIN","raw_value":"%d"}`, bal, ninjaCoinName, bal)
}

// ninjaCoinName is the currency label mint shows for balances and prices (the
// real service's per-country price_format suffix, here a fake "coin" since
// everything is free). If it turns out too wide for some screen, ReviveCoin is
// the shorter fallback.
const ninjaCoinName = "RevivetendoCoin"

// ninjaLocaleRe keeps anything but a 2-3 letter code out of the JSON we build from it.
var ninjaLocaleRe = regexp.MustCompile(`^[A-Za-z]{2,3}$`)

// ninjaPrepurchaseRe matches mint's /ninja/ws/<region>/title/<titleId>/prepurchase_info
// path (see the handler's own comment for how this was found). The region
// segment is built from the same obj+0x68 field the response ends up
// writing - on a console's very first prepurchase_info call that field may
// still be empty, giving a blank segment ("/ninja/ws//title/..."), so this
// accepts anything but a slash rather than requiring a real 2-3 letter code.
// ninjaTicketTitle remembers which service title each ticket_id we issued from
// !purchase_ctr belongs to, so AccountGetETickets can build a ticket for it.
var ninjaTicketTitle sync.Map

// ticketIDRe pulls every <TicketId> out of an AccountGetETickets request.
var ticketIDRe = regexp.MustCompile(`<ecs:TicketId>(\d+)</ecs:TicketId>`)

// buildETicket builds a 3DS v1 ticket (0x350 bytes, big-endian, layout per
// 3dbrew's Ticket page). It is not signed by Nintendo: the signature is zeroed,
// which only works because the console's Luma3DS patches signature checks.
// Everything else that identifies the ticket (id, console, title) is real.
// The title key is zero; Badge Arcade's service title has no contents to
// decrypt. Limits are left all-zero (no play/time limit) - what the requested
// limit_type "PR" really maps to on a ticket is not yet known.
func buildETicket(ticketID uint64, consoleID uint32, titleID uint64) []byte {
	t := make([]byte, 0x350)
	be := binary.BigEndian
	be.PutUint32(t[0x000:], 0x00010004)                // RSA-2048 SHA-256 signature type
	copy(t[0x140:0x180], "Root-CA00000003-XS0000000c") // issuer
	t[0x1BC] = 0x01                                    // ticket format version
	be.PutUint64(t[0x1D0:], ticketID)
	be.PutUint32(t[0x1D8:], consoleID)
	be.PutUint64(t[0x1DC:], titleID)
	be.PutUint16(t[0x1E4:], 0xFFFF) // sys access
	// 0x1E6 ticket title version, 0x1F0 license type, 0x1F1 common key index: all 0
	// Content index (0xAC bytes at 0x2A4): header describing one 0x84-byte
	// block, then an all-contents bitmap.
	idx := t[0x2A4:]
	for i, v := range []uint32{0x00010014, 0x00000014, 0x00010014, 0x00000000, 0x00000084, 0x00000084, 0x00030000} {
		be.PutUint32(idx[i*4:], v)
	}
	for i := 0x2C; i < 0xAC; i++ {
		idx[i] = 0xFF
	}
	return t
}

// ninjaTaxLocationsRe matches mint's /ws/<region>/tax_locations lookup, used by
// the US/CA-only state/province step: CA sends an empty state= to request the
// full province list, US sends a real postal_code to resolve one entry.
var ninjaTaxLocationsRe = regexp.MustCompile(`^/ninja/ws/([^/]*)/tax_locations$`)

// caProvinces is the complete, exact list of Canadian provinces/territories -
// small enough to hardcode fully rather than guess, unlike US ZIP codes.
var caProvinces = []string{"AB", "BC", "MB", "NB", "NL", "NS", "NT", "NU", "ON", "PE", "QC", "SK", "YT"}

// usZipPrefixState is a first-digit ZIP code -> a real state in that range,
// good enough to let a purchase proceed without a full ZIP database (this
// server has no real per-ZIP sales tax to calculate; everything is free).
var usZipPrefixState = map[byte]string{
	'0': "MA", '1': "NY", '2': "DC", '3': "FL", '4': "IN",
	'5': "IA", '6': "IL", '7': "TX", '8': "CO", '9': "CA",
}

// ninjaPurchaseRe matches mint's ticket purchase commit,
// POST /ninja/ws/<region>/title/<titleId>/tickets/!purchase_ctr.
var ninjaPurchaseRe = regexp.MustCompile(`^/ninja/ws/[^/]*/title/[0-9A-Fa-f]+/tickets/!purchase_ctr$`)

var ninjaPrepurchaseRe = regexp.MustCompile(`^/ninja/ws/([^/]*)/title/\d+/prepurchase_info$`)

func handleNinjaShop(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	// The Nimbus mint patch (patches/mint/src/main.s) overwrites the "/" of
	// "/ninja" with a NUL when it rewrites the hostname, so a patched mint
	// sends "/ws/..." where an unpatched one sends "/ninja/ws/...". Accept both.
	if strings.HasPrefix(path, "/ws/") {
		path = "/ninja" + path
	}
	ip := realIP(r)
	// TEMPORARY - logging every call (not just unhandled ones) to see the
	// real bootstrap sequence and confirm exactly how far it gets. Remove
	// once the purchase flow is confirmed working end to end.
	log.Printf("ninja shop: %s %s from %s", r.Method, r.URL.RequestURI(), ip)
	w.Header().Set("Content-Type", ninjaContentType(r))

	// Remember the console's own country/language (the GETs carry them; session/!open does not),
	// and keep what a POST sends so the purchase chain can be compared with a real one.
	c, l := r.URL.Query().Get("country"), r.URL.Query().Get("lang")
	if c == "" && strings.HasPrefix(path, "/ninja/ws/country/") {
		c = strings.TrimPrefix(path, "/ninja/ws/country/")
	}
	if ninjaLocaleRe.MatchString(c) && ninjaLocaleRe.MatchString(l) {
		ninjaLocale.Store(ip, [2]string{c, l})
	}
	var postForm url.Values
	if r.Method == http.MethodPost && r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		captureShopRequest("ninja", r, b)
		// TEMPORARY - logging the raw body to find the real "Enter Code"
		// redemption request shape. Remove once that endpoint is confirmed
		// and implemented.
		if len(b) > 0 {
			preview := b
			if len(preview) > 2000 {
				preview = preview[:2000]
			}
			log.Printf("ninja shop: body for %s: %q", path, preview)
		}
		postForm, _ = url.ParseQuery(string(b))
	}
	if handleNinjaApps(w, r, path, postForm, ip) {
		return
	}

	switch {
	case path == "/ninja/ws/service_hosts":
		// nim doesn't actually look up ecs/ninja/nus here - those are
		// hardcoded strings in its own binary, already patched separately -
		// so this only needs to be well-formed, not point anywhere specific.
		w.Write([]byte(`{"services":{"service":[{"name":"SAMURAI_CTR","origin_fqdn":"samurai.nicoch.net","cdn_fqdn":"samurai.nicoch.net"},{"name":"CCIF","origin_fqdn":"ccif.nicoch.net"}]}}`))

	case strings.HasPrefix(path, "/ninja/ws/country/"):
		country := strings.TrimPrefix(path, "/ninja/ws/country/")
		if i := strings.IndexByte(country, '?'); i >= 0 {
			country = country[:i]
		}
		if country == "" {
			country = "US"
		}
		// prepaid_card_available unlocks the "enter a card/code" option under
		// Add Funds, which is also how a Revivetendo gift code (PayPal
		// purchase, see redeemable_card/!check) gets redeemed - on for every
		// region unconditionally so that path always works.
		prepaid := true
		w.Write([]byte(strings.ReplaceAll(fmt.Sprintf(`{"country_detail":{"region_code":"%s","max_cash":{"amount":"999,00 {COIN}","currency":"ECOIN","raw_value":"999"},"loyalty_system_available":false,"legal_payment_message_required":false,"legal_business_message_required":false,"tax_excluded_country":false,"tax_free_country":false,"prepaid_card_available":%t,"credit_card_available":false,"credit_card_store_available":false,"jcb_security_code_available":false,"nfc_available":false,"coupon_available":true,"my_coupon_available":true,"price_format":{"positive_prefix":"","positive_suffix":" {COIN}","negative_prefix":"- ","negative_suffix":" {COIN}","formats":{"format":[{"value":"# ### ### ###,##","digit":"#"}],"pattern_id":"5"}},"default_timezone":"-05:00","eshop_available":true,"name":"Unknown","iso_code":"%s","default_language_code":"en","language_selectable":false}}`, country, prepaid, country), "{COIN}", ninjaCoinName)))

	case path == "/ninja/ws/my/balance/current" || path == "/ninja/ws/my/balance/current_raw":
		// Generous free balance - the whole point is "buy plays" succeeding
		// without real payment.
		bal := ninjaCoinDaily
		if pid := fetchRealPID(r); pid != 0 {
			bal = walletBalance(pid)
		}
		w.Write([]byte(`{"balance": ` + ninjaBalanceJSON(bal) + `}`))

	case path == "/ninja/ws/my/session/!open":
		pid := fetchRealPID(r)
		country, lang := "US", "en"
		if v, ok := ninjaLocale.Load(ip); ok {
			country, lang = v.([2]string)[0], v.([2]string)[1]
		}
		// The request itself carries the console's country and language: prefer those.
		if c, l := postForm.Get("country"), postForm.Get("lang"); ninjaLocaleRe.MatchString(c) && ninjaLocaleRe.MatchString(l) {
			country, lang = c, l
		}
		// The applet checks initial_device_account_id against the console's own eShop device account
		// (the device_account it just sent: the same AccountId as ECS/IAS), not the NNID pid.
		devAcc := strconv.Itoa(int(pid))
		if da := postForm.Get("device_account"); len(da) > 0 && len(da) <= 12 && strings.Trim(da, "0123456789") == "" {
			devAcc = da
		}
		// 2026-09-22: found via full Ghidra decompile of mint's own session/!open handler
		// (FUN_0019bb8c). Before it ever looks up "session_config" in the reply body, it
		// checks the response for a JSESSIONID cookie (FUN_001f8bac) and bails out on its
		// own error path if missing - session_config is never even read in that case. This
		// matches a real captured error response from Nintendo's live ninja server, which
		// did carry "Set-Cookie: JSESSIONID=...; Path=/ninja; HttpOnly". We never set one,
		// which very likely explains why every session_config field change (country/lang,
		// initial_device_account_id, auto_billing_contracted) never changed the result.
		//
		// 2026-10-02: found via a real crash dump (reported as New-3DS-specific, but the
		// mint dump turned out byte-identical to the existing one, ruling that out) that
		// this =true was very likely the real cause of a data abort inside mint's generic
		// card-number validator (FUN_0016c8e8 -> Luhn check FUN_001f78cc in code.bin),
		// reached from the credit-card auto_billing/cc_purchase flow (FUN_001f64d0)
		// despite credit_card_available and prepaid_card_available both already being
		// false - those flags gate ADDING a new card, not viewing/re-entering one mint
		// already believes is on file because we claimed auto_billing_contracted. We
		// never back that claim with real card data, so that screen reads garbage.
		// false is also simply correct: we don't support real billing at all.
		sessionID := make([]byte, 16)
		rand.Read(sessionID)
		w.Header().Set("Set-Cookie", fmt.Sprintf("JSESSIONID=%X; Path=/ninja; HttpOnly", sessionID))
		fmt.Fprintf(w, `{"session_config":{"pid":%d,"account_id":"%d","country":"`+country+`","saved_lang":"`+lang+`","shop_account_initialized":true,"device_link_updated":false,"owned_titles_modified":0,"shared_titles_last_modified":0,"age":21,"server_time":%d,"devices":{"device":[{"name":"CTR","initial_device_account_id":"%s","npns_ready":true,"id":4}]},"parental_controls":{"parental_control":[{"device":"CTR","type":"game_rating_age","value":0},{"device":"CTR","type":"game_rating_lock","value":0},{"device":"CTR","type":"shopping","value":0}]},"auto_billing_contracted":false,"id":"%d"}}`,
			pid, pid, time.Now().UnixMilli(), devAcc, pid)

	case path == "/ninja/ws/my/session/!close":
		w.Write([]byte(`{}`))

	// The eShop home screen (now Revivetendo TV, see samurai.go) asks for these
	// right after session/!open; the default 500 below made it show 011-2500
	// (2026-10-09). Empty bodies as in ReShop-3ds/Ninja.
	case path == "/ninja/ws/my/wishlist/notice":
		w.Write([]byte(`{"wishlist_notice":{"wished_title_id":[],"total":0}}`))
	case path == "/ninja/ws/my/wishlist":
		w.Write([]byte(`{"wishlist":{"total":0}}`))
	case path == "/ninja/ws/my/owned_coupons":
		w.Write([]byte(`{"coupons":{}}`))

	case path == "/ninja/ws/redeemable_card/!check":
		handleRedeemableCard(w, r, postForm, ip)
	// Add Funds doesn't stop at redeemable_card/!check: the client follows up
	// with these two (found as strings in tiger's code.bin, confirmed live by
	// the 026-2500 error once !check started answering) to show a
	// confirmation screen and then commit it. The code's already claimed and
	// the wallet already credited at !check time (see handleRedeemableCard),
	// so these two are just finishing the dance with plausible-shaped
	// responses - echoing back the balance either way.
	case strings.HasPrefix(path, "/ninja/ws/my/balance/prereplenish_info"):
		handlePrereplenishInfo(w, r, ip)
	case path == "/ninja/ws/my/balance/current/!wallet_add":
		handleWalletAdd(w, r, ip)
	case path == "/ninja/ws/my/shared_title_ids":
		w.Write([]byte(`{"owned_titles":{"owned_title":[]}}`))

	// First-run eShop setup (after the terms + POST my/language) links the console's
	// device account (form: device_account=...). The 500 below aborted setup, so every
	// launch started it over (2026-10-11). ReShop-3ds/Ninja answers {} (proven on hw).
	case path == "/ninja/ws/my/account/ctr/!migrate_without_nna":
		log.Printf("ninja shop: migrate_without_nna device_account=%s from %s", postForm.Get("device_account"), ip)
		w.Write([]byte(`{}`))

	// Settings > delete eShop account. mint (0xe781c) only sends device fields and
	// reads nothing back, so any valid JSON is a success.
	case path == "/ninja/ws/device/ctr/!unlink":
		w.Write([]byte(`{}`))

	// title_id -> ns_uid lookup (mint 0x10f0e8; keys title_id_pairs.title_id_pair[].
	// title_id/ns_uid at 0x605fc). We sell no titles, so nothing ever maps.
	case path == "/ninja/ws/titles/id_pair":
		w.Write([]byte(`{"title_id_pairs":{"title_id_pair":[]}}`))

	// Settings > account activity / rated titles. Not in mint's code.bin (the menu
	// UI asks for them) and no capture exists: empty lists in the wishlist shape.
	case path == "/ninja/ws/my/transactions":
		w.Write([]byte(`{"transactions":{"transaction":[],"length":0,"offset":0,"total":0}}`))
	case path == "/ninja/ws/my/votes":
		w.Write([]byte(`{"votes":{"vote":[],"length":0,"offset":0,"total":0}}`))

	// 2026-09-22: "/ninja/ws/my/tax_location" was unhandled (falling into the
	// default 500/XML case below) on every single buy-plays attempt tonight,
	// starting exactly when this testing began - the only ninja path with that
	// exact timing correlation. Live GDB on mint (Luma3DS debug stub) found the
	// real EC (module 78) "InvalidState" result 0xC8A13817 (026-2500) sitting
	// in its purchase-attempt state right after this call. Confirmed via a
	// literal string search in mint's own code.bin: right next to the
	// "tax_location" JSON key string sits a *sibling* result constant,
	// 0xC8A13818 (one description code higher than ours), paired with the
	// exact sub-field names id/state/city/county/state_code - i.e. this is
	// mint's own tax_location response validator, and our missing response is
	// producing the "didn't get a valid response at all" variant of the same
	// error family. DE doesn't need US-style state-level tax granularity, so a
	// minimal but structurally valid response using those real field names.
	//
	// 2026-09-23 (corrected later the same day): the earlier id-gate theory here
	// was wrong. mint's tax_location parser (FUN_001eeb00) only sets its "have a
	// tax record" flag when FUN_001649d8 finds "id" as a NUMBER (type tag 2/3);
	// a string id ("0", what we sent originally) or no id at all both leave it 0.
	// The state-F consumer (raw code at 0x1eda68, never disassembled by Ghidra, called
	// from 0x19d840) then writes display code 91313 (009-1313) into obj+0x234 and
	// leaves the result slot untouched whenever that flag is 0 - confirmed live
	// via Rosalina memory read (result=0, display=0x164b1 with mint alive on the
	// error screen). So "id" must be present and numeric. Whether the earlier US/CA
	// strcmp gate (state D) then objects for non-US/CA consoles is still to be
	// seen live; that gate writes BOTH result (0xc8a13818) and display.
	case path == "/ninja/ws/my/tax_location":
		w.Write([]byte(`{"tax_location":{"id":0,"state":"","city":"","county":"","state_code":"","postal_code":""}}`))

	// 2026-09-22: the other ninja path that was unhandled all night (unlike
	// tax_location, no timing correlation with buy-plays testing - it's been
	// unhandled since before that started). Tried after the tax_location fix
	// got past 026-2500 into a *different* EC InvalidState (009-1313): a
	// decompile found that specific error is a strcmp against literal "US"/
	// "CA" on a country field that's reliably empty on every attempt (verified
	// live via GDB on three separate fresh objects, not just one). Since a
	// real DE console would never legitimately reach that US/CA-only branch,
	// the working theory is mint falls into it when its own locale
	// resolution is incomplete - and this is the one other locale-adjacent
	// call still going unanswered. Literal string search in mint's code.bin
	// found the expected key is bare "lang" (not "language"), sitting next to
	// another sibling EC error constant, confirming this is a real, checked
	// field - not guessed from scratch like earlier attempts tonight.
	case path == "/ninja/ws/my/language":
		lang := "en"
		if v, ok := ninjaLocale.Load(ip); ok {
			lang = v.([2]string)[1]
		}
		fmt.Fprintf(w, `{"lang":"%s"}`, lang)

	// 2026-09-23: found via Ghidra decompile that mint's buy-plays flow makes a
	// completely separate, previously unnoticed request before ever reaching
	// the tax_location-gated US/CA check - a hardcoded (not ServiceURLs-driven)
	// GET to https://ninja.ctr.shop.nintendo.net/ninja/ws/<id>/title/<titleId>/
	// prepurchase_info, confirmed via zero matches for "prepurchase" anywhere
	// in account-proxy.log despite extensive buy-plays testing tonight - this
	// call has never once been answered. Its "%s" host-URL region path segment
	// is literally the same obj+0x68 struct field the US/CA gate later reads
	// (used as a path component when building the request), and the response's
	// prepurchase_info.purchasing_content[].payment_amount.price.regular_price.id
	// is what actually *writes* that field, parsed here via the exact same
	// generic key/type-tag JSON walker (FUN_0017ff8c/FUN_00164948) as every
	// other ninja endpoint. Applying the identical region-conditional pattern
	// already used for tax_location, since this is the same struct field: a
	// real "id" for US/CA (needed for that flow to work at all), omitted for
	// everyone else so the field stays unset and the later gate's early-success
	// path (per the tax_location fix) takes over instead of failing the
	// strcmp. eshop_sales_status/content_size/tax_excluded/total_amount and
	// payment_amount's own total_amount are all required by the parser
	// (FUN_001e5148/FUN_001e4e0c) to be present with the right JSON types
	// (object/array/string) or it aborts before ever reaching the id field -
	// values themselves don't matter beyond that, gated purchases show a
	// generous free balance already (see /my/balance/current).
	case ninjaPrepurchaseRe.MatchString(path):
		m := ninjaPrepurchaseRe.FindStringSubmatch(path)
		country := "US"
		if v, ok := ninjaLocale.Load(ip); ok {
			country = v.([2]string)[0]
		}
		regularPriceID := ""
		if strings.ToUpper(country) == "US" || strings.ToUpper(country) == "CA" {
			regularPriceID = m[1]
		}
		fmt.Fprintf(w, `{"prepurchase_info":{"tax_excluded":false,"total_amount":{"amount":"1,00 %s","currency":"ECOIN","raw_value":"1"},"purchasing_content":[{"eshop_sales_status":"onsale","content_size":0,"payment_amount":{"total_amount":{"amount":"1,00 %s","currency":"ECOIN","raw_value":"1"},"price":{"regular_price":{"id":"%s"}}}}]}}`, ninjaCoinName, ninjaCoinName, regularPriceID)

	// 2026-09-23: the "Download" button on the buy-plays confirmation screen POSTs
	// the purchase here (form body: service_title_id, item_id[], limit_type[],
	// limit_value[], rivToken[] = the token badge-arcade-secure's GetRivToken
	// returned, reference_id[], amount[]). Response schema from mint's own parser
	// (FUN_001ec1d4, decompiled): transaction_results.transaction_result must be
	// an ARRAY with exactly one entry per requested item_id[], each an object
	// with an integer ticket_id and a post_balance object carrying string
	// amount/currency/raw_value. Anything missing or mistyped falls into the
	// generic 026-2500 EC InvalidState error, which is what an unhandled path
	// produced. Purchases are free here, so post_balance is unchanged.
	case r.Method == http.MethodPost && ninjaPurchaseRe.MatchString(path):
		n := len(postForm["item_id[]"])
		if n < 1 {
			n = 1
		}
		total := n * ninjaPackPrice
		newBal := ninjaCoinDaily
		if pid := fetchRealPID(r); pid != 0 {
			var ok bool
			newBal, ok = walletSpend(pid, total)
			if !ok {
				log.Printf("ninja shop: purchase_ctr REFUSED for PID %d from %s: %d coins needed, balance %d", pid, ip, total, newBal)
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"code":"3001","message":"insufficient balance"}}`))
				return
			}
			log.Printf("ninja shop: purchase_ctr PID %d spent %d coins, balance now %d", pid, total, newBal)
		}
		var sb strings.Builder
		sb.WriteString(`{"transaction_results":{"transaction_result":[`)
		base := time.Now().Unix() * 1000
		for i := 0; i < n; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			ninjaTicketTitle.Store(base+int64(i), postForm.Get("service_title_id"))
			fmt.Fprintf(&sb, `{"ticket_id":%d,"post_balance":%s}`, base+int64(i), ninjaBalanceJSON(newBal))
		}
		sb.WriteString(`]}}`)
		log.Printf("ninja shop: purchase_ctr from %s items=%d form=%v", ip, n, postForm)
		w.Write([]byte(sb.String()))

	// 2026-09-23: hit live by a real US console (postal_code=00000/11111) after the
	// US/CA gate started passing (once obj+0x68 == the console's real country - see
	// project memory). Schema confirmed via Ghidra decompile of mint's two parsers,
	// FUN_001f3600 (US, keyed by postal_code) and FUN_001f49cc (CA, keyed by state):
	// {"tax_locations":{"tax_location":[{"id":<number>,"city":"","county":"","state":"XX","postal_code":"12345"}]}},
	// array up to 64 entries, empty is valid and every string field is required if
	// any entry is present at all (city/county/state/postal_code all looked up
	// independently; a single missing one fails the whole array). CA's observed
	// request always sends state= empty, which reads as "give me the full list to
	// choose from" - all 13 provinces, so returning that exactly is both safe and
	// correct. US sends a real ZIP wanting one resolved entry, not all 50 states;
	// a first-digit ZIP->state table is close enough since nothing here is a real
	// purchase with real tax anyway.
	// 2026-09-23: after picking an entry from tax_locations (previous case), mint
	// saves the choice here. Decompile of mint's FUN_001ebe20 (the real function -
	// Ghidra's first guess at the boundary was wrong and produced a broken decompile
	// with unaff_r6/r7/r8; the real entry starts one push{...,lr} earlier) confirms
	// it never reads any field from our response at all - success just requires the
	// generic send+parse helper (FUN_0016448c) to get back valid JSON; the submitted
	// tax_location_id is cached purely client-side. So an empty object is sufficient
	// and correct here, not a placeholder guess.
	case path == "/ninja/ws/my/tax_location/!put":
		w.Write([]byte(`{}`))

	case ninjaTaxLocationsRe.MatchString(path):
		m := ninjaTaxLocationsRe.FindStringSubmatch(path)
		region := strings.ToUpper(m[1])
		var sb strings.Builder
		sb.WriteString(`{"tax_locations":{"tax_location":[`)
		writeEntry := func(i int, state, postal string) {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{"id":%d,"city":"","county":"","state":%q,"postal_code":%q}`, i, state, postal)
		}
		switch region {
		case "CA":
			for i, prov := range caProvinces {
				writeEntry(i, prov, "")
			}
		default:
			postal := r.URL.Query().Get("postal_code")
			if postal != "" {
				state := "CA"
				if s, ok := usZipPrefixState[postal[0]]; ok {
					state = s
				}
				writeEntry(0, state, postal)
			}
		}
		sb.WriteString(`]}}`)
		w.Write([]byte(sb.String()))

	default:
		log.Printf("ninja shop: unhandled path %s from %s", path, ip)
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`<eshop><error><code>3001</code><message>Service temporarily unavailable</message></error></eshop>`))
	}
}

// handleShopStub logs (and answers 404 JSON to) requests for the CCIF (credit
// card) host that mint takes from service_hosts, and for samurai endpoints
// handleSamurai doesn't serve. Both hosts sit under *.nicoch.net so the
// existing wildcard cert and DNS cover them.
func handleShopStub(w http.ResponseWriter, r *http.Request) {
	log.Printf("shop stub %s: %s %s from %s", r.Host, r.Method, r.URL.RequestURI(), realIP(r))
	w.Header().Set("Content-Type", ninjaContentType(r))
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte(`{"error":{"code":"3001","message":"not available"}}`))
}

// soapTextXMLFile lists client IPs (one per line, # comments) whose SOAP replies (ECS/NUS/IAS/CAS) are
// sent as "text/xml" instead of "text/plain". The 2026-09-17 switch to text/plain assumed nim's
// FUN_00117958 check applied to SOAP, but that function belongs to the ninja balance wrapper; real
// SOAP servers answered text/xml. Re-read on every call; no file, no effect.
const soapTextXMLFile = "/nico-pretendo-bridge/log/soap-text-xml-ips.txt"

func soapContentType(r *http.Request) string {
	if raw, err := os.ReadFile(soapTextXMLFile); err == nil {
		ip := realIP(r)
		for _, line := range strings.Split(string(raw), "\n") {
			if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") && l == ip {
				return "text/xml"
			}
		}
	}
	return "text/plain"
}

func handleECS(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	captureShopRequest("ecs", r, body)

	var env soapEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		log.Printf("ECS: failed to parse SOAP body: %v (body=%s)", err, string(body))
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	method := env.Body.Method
	deviceID := soapFieldValue(method.Fields, "DeviceId")
	messageID := soapFieldValue(method.Fields, "MessageId")
	now := time.Now().Unix()
	// Balance used to be a hardcoded 9999 so the title-purchase flow never
	// came up short - but a real console testing Add Funds got the generic
	// 009-2001 on every attempt regardless of what prereplenish_info said,
	// and 9999 was the one thing that never changed across those attempts.
	// Likely cause: Add Funds checks the top-up wouldn't push the balance
	// over some real maximum, a check the buy flow never trips (it only
	// needs "enough"); 9999 is already past any plausible real cap. Report
	// the real wallet balance instead - titles here cost on the order of a
	// few coins (see eshop_apps.go's ninjaCoinDaily/prices), so this still
	// comfortably covers any purchase.
	ecsBalance := "9999"
	if pid := fetchRealPID(r); pid != 0 {
		ecsBalance = strconv.Itoa(walletBalance(pid))
	}

	// AccountId/Country/Region/Language are the CONSOLE's own already-
	// established legacy-eCommerce identity (a real Nintendo account number
	// like 681942836 the device already has cached locally, completely
	// unrelated to Pretendo's own PID space) - echo back exactly what the
	// client sent rather than substituting our own PID (fetchRealPID
	// returned 0 here since there's no IP-cache entry for this flow at
	// all). Sending back a mismatched/zero AccountId for an account the
	// client already considers established caused a real ARM11 crash in
	// nim itself, confirmed 2026-09-16 via a real device crash dump - not
	// a soft error like everything else this handler deals with.
	accountID := soapFieldValue(method.Fields, "AccountId")
	country := soapFieldValue(method.Fields, "Country")
	region := soapFieldValue(method.Fields, "Region")

	// TEMPORARY - logging every call (not just unrecognized ones) to see the
	// real flow. Remove once the purchase flow is confirmed working end to
	// end.
	log.Printf("ECS: %s DeviceId=%s MessageId=%s AccountId=%s Country=%s Region=%s from %s", method.XMLName.Local, deviceID, messageID, accountID, country, region, realIP(r))

	// 2026-09-17: traced via Ghidra decompilation of nim's code.bin
	// (FUN_00117958, called from FUN_00113c84, both containing literal
	// occurrences of the exact 0xC920D086/Canceled result observed on every
	// real "buy plays" attempt) that nim's generic HTTP response handling
	// compares the Content-Type header against the literal string
	// "text/plain" and returns that error if it's anything else - matches
	// documented real broadon.com SOAP behavior (their own legacy services
	// use text/plain, not a proper SOAP/XML content-type). Applied to all
	// four broadon-namespaced handlers (ECS/NUS/IAS/CAS) here, not just
	// GetSystemUpdate, since it's the same nim-side generic check.
	w.Header().Set("Content-Type", soapContentType(r))

	switch method.XMLName.Local {
	case "GetAccountStatus":
		// Full field set matching ReShop-3ds/ECS's real, working reference
		// exactly (their own credits say the JSON/XML shapes came from
		// real captured official Nintendo eShop server responses) - my
		// first attempt only included 2 of 8 ServiceURLs and omitted
		// AccountAttributes/TIV/CountryAttribits entirely, which crashed
		// nim identically regardless of AccountId value (confirmed
		// 2026-09-16 via two real device crash dumps at the same address)
		// - nim's client code almost certainly reads some of these
		// unconditionally (e.g. indexing ServiceURLs by position). TIV
		// values are copied verbatim from that real reference rather than
		// invented, since we have no way to know what a "real-looking" one
		// needs to contain and these are confirmed to not crash it.
		//
		// 2026-09-17: PretendoNetwork/SOAP's own official CTR ecs.js has a
		// dev comment confirming IVSSyncFlag=true makes nim send a follow-up
		// IAS request with action ReportIVSSync (their comment: "sends no
		// data"). We only just added real routing for ias.c.shop.nicoch.net
		// tonight (previously fell through to handleOLV) and this was still
		// false, meaning nim never had a reason to even attempt that call.
		// Flipping it on the chance the purchase flow depends on that IAS
		// round-trip completing.
		//
		// 2026-09-22: tapping "buy" now gets past the shop-load crash (see the
		// ListItems element-order fix below) and reaches a real 3DS EC (module
		// 78, e-commerce) "InvalidState" result (026-2500, decoded live via GDB
		// from CENTER's own {result, code, display} tuple at 0x425020) - a
		// local, on-console purchase-readiness check, not a malformed server
		// reply. EulaVersion=0 is a plausible trigger (reads as "no EULA
		// version on record" rather than "accepted"); trying 1 as the simplest
		// test of "just needs to be nonzero" before dumping the EC module to
		// find out what description code 23 actually means.
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><GetAccountStatusResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>2.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ServiceStandbyMode>false</ServiceStandbyMode><AccountId>%s</AccountId><AccountStatus>R</AccountStatus><Balance><Amount>%s</Amount><Currency>EUR</Currency></Balance><EulaVersion>1</EulaVersion><Country>%s</Country><Region>%s</Region><AccountAttributes><Name>LOYALTY_LOGIN_NAME</Name><Value></Value></AccountAttributes><TIV>1149809128885587.0</TIV><TIV>1169575131682554.0</TIV><TIV>1314918129672913.0</TIV><TIV>1326222027437328.0</TIV><TIV>1338129668636531.0</TIV><TIV>1186379246602384.0</TIV><TIV>1358509901483789.0</TIV><TIV>1250518513292961.0</TIV><TIV>1233556221450613.0</TIV><TIV>1255164559487202.0</TIV><TIV>1308861876776051.0</TIV><TIV>1286072485522462.0</TIV><TIV>1387092800086442.0</TIV><TIV>1282035307179909.0</TIV><TIV>1203991784779312.0</TIV><TIV>1308681197893237.0</TIV><TIV>1184380370551609.0</TIV><TIV>1196788529703881.0</TIV><TIV>1180251793068540.0</TIV><TIV>1358557812147086.0</TIV><TIV>1266002331520620.0</TIV><TIV>1145695266680248.0</TIV><TIV>1179557585538440.0</TIV><TIV>1339926727609970.0</TIV><TIV>1147624340491422.0</TIV><TIV>1132244943650770.0</TIV><TIV>1193095819017622.0</TIV><TIV>1360780990104007.0</TIV><TIV>1301381848583681.0</TIV><TIV>1398319857900498.0</TIV><TIV>1241500844974252.1</TIV><TIV>1319126278449643.0</TIV><TIV>1401321891205073.0</TIV><TIV>1320413304361997.1</TIV><TIV>1228105690723466.0</TIV><TIV>1173296748471852.0</TIV><TIV>1289107132933952.1</TIV><TIV>1138320722983789.1</TIV><TIV>1160467418015390.2</TIV><TIV>1318649123677401.1</TIV>%s<ServiceURLs><Name>ContentPrefixURL</Name><URI>https://nus.c.shop.nicoch.net/ccs/download</URI></ServiceURLs><ServiceURLs><Name>UncachedContentPrefixURL</Name><URI>https://nus.c.shop.nicoch.net/ccs/download</URI></ServiceURLs><ServiceURLs><Name>SystemContentPrefixURL</Name><URI>https://nus.c.shop.nicoch.net/ccs/download</URI></ServiceURLs><ServiceURLs><Name>SystemUncachedContentPrefixURL</Name><URI>https://nus.c.shop.nicoch.net/ccs/download</URI></ServiceURLs><ServiceURLs><Name>EcsURL</Name><URI>https://ecs.c.shop.nicoch.net/ecs/services/ECommerceSOAP</URI></ServiceURLs><ServiceURLs><Name>IasURL</Name><URI>https://ias.c.shop.nicoch.net/ias/services/IdentityAuthenticationSOAP</URI></ServiceURLs><ServiceURLs><Name>CasURL</Name><URI>https://cas.c.shop.nicoch.net/cas/services/CatalogingSOAP</URI></ServiceURLs><ServiceURLs><Name>NusURL</Name><URI>https://nus.c.shop.nicoch.net/nus/services/NetUpdateSOAP</URI></ServiceURLs><IVSSyncFlag>true</IVSSyncFlag><CountryAttribits>15</CountryAttribits></GetAccountStatusResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, now, accountID, ecsBalance, country, region, appTicketTIVs(accountID, deviceID))

	// The account's owned tickets: the homebrew titles it bought from our eShop
	// (eshop_apps.go). A sleep-mode download only continues for a title whose
	// ticket is listed here and in GetAccountStatus.
	case "AccountListETicketIds":
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><AccountListETicketIdsResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>2.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ServiceStandbyMode>false</ServiceStandbyMode>%s</AccountListETicketIdsResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, now, appTicketTIVs(accountID, deviceID))

	case "DeleteSavedCard":
		// 2026-09-17: PretendoNetwork/SOAP's own real WUP IAS implementation
		// (wup/routes/ias.js, GetChallenge) uses xmlns="urn:ecs.wsapi.broadon.com"
		// even for an IAS response, not a separate ias.wsapi.broadon.com -
		// Nintendo's broadon SOAP services apparently all share one
		// namespace regardless of which specific service/action. Matching
		// that here instead of the guessed ias-specific namespace.
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><DeleteSavedCardResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>2.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ServiceStandbyMode>false</ServiceStandbyMode><AccountId>%s</AccountId></DeleteSavedCardResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, now, accountID)

	// 2026-09-23: right after !purchase_ctr succeeds, nim fetches the ticket it
	// just bought with AccountGetETickets (request: one <TicketId> per ticket -
	// the ticket_id we returned - plus the console's <DeviceCert>). Its parser
	// (FUN_00134c90 -> FUN_00136a5c, decompiled) reads one <ETickets> element
	// per requested id, in order, base64-decoding each into the raw ticket, then
	// optional <Certs> elements (a cert chain), which we skip.
	case "AccountGetETickets":
		devID, _ := strconv.ParseUint(deviceID, 10, 64)
		var tickets strings.Builder
		for _, m := range ticketIDRe.FindAllStringSubmatch(string(body), -1) {
			tid, _ := strconv.ParseInt(m[1], 10, 64)
			title := uint64(0x0004000D00153600)
			// Homebrew app tickets are in eshop_app_tickets (which also binds
			// them to this console); Badge Arcade's live only in memory.
			if t, ok := appTicketTitle(tid, accountID, deviceID); ok {
				if parsed, err := strconv.ParseUint(t, 16, 64); err == nil && parsed != 0 {
					title = parsed
				}
			} else if v, ok := ninjaTicketTitle.Load(tid); ok {
				if parsed, err := strconv.ParseUint(v.(string), 16, 64); err == nil && parsed != 0 {
					title = parsed
				}
			}
			tk := buildETicket(uint64(tid), uint32(devID), title)
			log.Printf("ECS: AccountGetETickets: issuing ticket id=%d console=%08x title=%016x", tid, uint32(devID), title)
			tickets.WriteString("<ETickets>" + base64.StdEncoding.EncodeToString(tk) + "</ETickets>")
		}
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><AccountGetETicketsResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>2.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ServiceStandbyMode>false</ServiceStandbyMode>%s</AccountGetETicketsResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, now, tickets.String())

	// 2026-09-23: after the tax_location "id" fix (must be a JSON number, see that
	// handler) the buy-plays flow finally gets past 009-1313, fetches
	// balance/current, and then nim sends this ECS call - which we never handled
	// (logged as an unrecognized SOAP method), followed by 009-2997. The request
	// carries <TaxLocationId> (our tax_location id echoed back) and <Items>.
	// Response shape taken from nim's own parser (FUN_00118714, local_1c != 0
	// branch, decompiled in Ghidra): one <LocationTaxes> wrapper holding
	// <ItemTaxes> entries (ItemId, TaxCategory, TotalTax, PreTaxAmount,
	// AfterTaxAmount, then repeated <Taxes> with TaxType/TaxAmount/TaxRate),
	// followed by TaxGrandTotal, PreTaxGrandTotal, AfterTaxGrandTotal, Currency
	// and TaxExcluded, read strictly in that order. Everything is a free
	// purchase here, so all amounts are zero.
	case "GetTaxes":
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><GetTaxesResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>2.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ServiceStandbyMode>false</ServiceStandbyMode><LocationTaxes><ItemTaxes><ItemId>1</ItemId><TaxCategory>0</TaxCategory><TotalTax>0.00</TotalTax><PreTaxAmount>1.00</PreTaxAmount><AfterTaxAmount>1.00</AfterTaxAmount><Taxes><TaxType>VAT</TaxType><TaxAmount>0.00</TaxAmount><TaxRate>0.00</TaxRate></Taxes></ItemTaxes><TaxGrandTotal>0.00</TaxGrandTotal><PreTaxGrandTotal>1.00</PreTaxGrandTotal><AfterTaxGrandTotal>1.00</AfterTaxGrandTotal><Currency>EUR</Currency><TaxExcluded>false</TaxExcluded></LocationTaxes></GetTaxesResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, now)

	default:
		// Unknown method - almost certainly the actual purchase-completion
		// call, whose real name/fields aren't publicly documented anywhere
		// we could find. Log the full raw request so the next real attempt
		// gives us the ground truth to build a real handler from, and
		// best-effort echo a generic success in the same envelope
		// conventions every other real response here uses.
		log.Printf("ECS: unrecognized SOAP method %q, full body: %s", method.XMLName.Local, string(body))
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><%sResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>2.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ServiceStandbyMode>false</ServiceStandbyMode></%sResponse></soapenv:Body></soapenv:Envelope>`,
			method.XMLName.Local, deviceID, messageID, now, method.XMLName.Local)
	}
}

// handleNUSShop. First attempt (a guessed generic-success response with no
// real TitleHash field) produced a NEW, harder failure (005-4034) than the
// clean DNS-lookup failure nim already tolerated fine before nus.c.shop.*
// was ever redirected at all - so it was reverted, which surfaced 005-4802
// instead (the same code seen before any of this eShop work existed).
// Confirmed 2026-09-16 that GetSystemTitleHash is a MANDATORY gate nim
// checks before ever reaching ninja/ECS at all (no ninja/ECS traffic was
// ever seen while this returned a clean failure) - not a side-check we can
// just ignore.
//
// Real, MIT-licensed reference (github.com/ReShop-3ds/NUS) confirms the
// exact response shape, including a working dummy TitleHash value
// (D2F8020CA37AC652691BF17CDD610182) their own working implementation
// uses - adapted here.
// nusExperimentFile lists per-device NUS overrides, one per line: "<DeviceId> <Method>=<HTTP status>",
// e.g. "17198931270 GetSystemUpdate=404". Read on every call, so it can be edited or deleted without
// a restart. Lines starting with # are comments. No file, no effect.
const nusExperimentFile = "/nico-pretendo-bridge/log/nus-experiment.txt"

func nusExperimentStatus(deviceID, method string) int {
	raw, err := os.ReadFile(nusExperimentFile)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) != 2 || strings.HasPrefix(f[0], "#") || f[0] != deviceID {
			continue
		}
		name, code, ok := strings.Cut(f[1], "=")
		if !ok || name != method {
			continue
		}
		if n, err := strconv.Atoi(code); err == nil && n >= 100 && n <= 599 {
			return n
		}
	}
	return 0
}

func handleNUSShop(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/ccs/") {
		serveCCS(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	captureShopRequest("nus", r, body)

	// Same full SOAP-ENV:Envelope/Body wrapping as ECS - confirmed via raw
	// byte capture 2026-09-16 (a prior guess that NUS was bare XML was
	// wrong, based on an unrelated earlier capture that turned out to be a
	// different caller/library version, not the one nim actually uses
	// during a real purchase attempt).
	var env soapEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		log.Printf("NUS: failed to parse SOAP body: %v (body=%s)", err, string(body))
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	method := env.Body.Method

	deviceID := soapFieldValue(method.Fields, "DeviceId")
	messageID := soapFieldValue(method.Fields, "MessageId")
	log.Printf("NUS: %s DeviceId=%s MessageId=%s", method.XMLName.Local, deviceID, messageID)

	// Per-device experiment switch (off unless the file exists): make one NUS call answer
	// with a plain HTTP status, to see how nim behaves without a reply to parse.
	if status := nusExperimentStatus(deviceID, method.XMLName.Local); status != 0 {
		log.Printf("NUS: EXPERIMENT answering %s for device %s with HTTP %d", method.XMLName.Local, deviceID, status)
		w.WriteHeader(status)
		return
	}

	// 2026-09-22: verified against a real captured reply from Nintendo's live NUS server
	// (using the console's own CTR Common client cert, one-off diagnostic capture - see
	// project_badge_arcade_buy_plays_investigation memory). Real header, byte for byte:
	// "Content-Type: text/xml;charset=utf-8".
	w.Header().Set("Content-Type", "text/xml;charset=utf-8")

	switch method.XMLName.Local {
	case "GetSystemTitleHash":
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><GetSystemTitleHashResponse xmlns="urn:nus.wsapi.broadon.com"><Version>1.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><TitleHash>D2F8020CA37AC652691BF17CDD610182</TitleHash></GetSystemTitleHashResponse></soapenv:Body></soapenv:Envelope>`,
			// TimeStamp is milliseconds (verified against a real reply 2026-09-22), not time.Now().Unix()'s seconds.
			deviceID, messageID, time.Now().UnixMilli())

	case "GetSystemUpdate":
		// 2026-09-16: the safecerthax-shaped response (ContentPrefixURL/
		// UncachedContentPrefixURL, zero TitleVersion entries) still hit
		// 009-6509, identically to the very first bare attempt, and with
		// no crash, no retry, and no follow-up ECS/Ninja call at all - nim
		// rejects this response outright, synchronously, right here. Since
		// adding the envelope-level fields changed nothing, the empty
		// TitleVersion list is the next suspect: nim asked about ~150
		// installed titles by TitleId+Version, and a real server would
		// presumably report a status for each one it was asked about, not
		// silently omit all of them. Echoing every requested TitleId back
		// with its own already-installed Version (i.e. "no update
		// available, you already have the latest") instead of omitting
		// the list entirely.
		type titleVersionXML struct {
			TitleId string `xml:"TitleId"`
			Version string `xml:"Version"`
		}
		var envelope struct {
			Body struct {
				Method struct {
					TitleVersions []titleVersionXML `xml:"TitleVersion"`
				} `xml:",any"`
			} `xml:"Body"`
		}
		if err := xml.Unmarshal(body, &envelope); err != nil {
			log.Printf("NUS: GetSystemUpdate title-list parse failed: %v", err)
		}
		titleVersions := envelope.Body.Method.TitleVersions

		// 2026-09-17 test: adding FsSize/TicketSize/TMDSize to each entry -
		// present in both the real safecerthax-server reference template
		// and a separate NetUpdateSOAP schema reference, but dropped when
		// this switched from safecerthax's single-entry template to
		// echoing back every requested title. Using the same fixed dummy
		// values safecerthax's own real-hardware-tested template uses,
		// since we have no real per-title size data of our own.
		//
		// 2026-09-22, verified against a real captured reply from Nintendo's live NUS server
		// (one-off diagnostic capture, see project_badge_arcade_buy_plays_investigation memory),
		// two real bugs found:
		//
		//  1. TitleId format: the REQUEST carries each TitleId as a decimal string
		//     (e.g. "1127205576906242"), but the real server's RESPONSE uses the standard
		//     16-char hex form ("0004001000022000"). We were echoing the request's decimal
		//     string straight back. nim's response parser (FUN_00134d74, traced via Ghidra)
		//     parses TitleId as a HEX number - decimal digits are all valid hex digits too, so
		//     this never raised a parse error, it silently produced a completely wrong 64-bit
		//     value for every single title, which most likely doesn't match anything in nim's
		//     own installed-title list and gets the whole response rejected downstream.
		//
		//  2. Title filtering: the real server silently drops a handful of titles from the
		//     echoed list - for one real device, exactly 6 of 139 requested were dropped:
		//     000401300CF00F02 and five 0004800x-prefixed titles with ASCII-looking low bits.
		//     Tried a broad "any 0004800x title" rule first, but disproved it against the same
		//     capture: 4 other 0004800x titles in the same request WERE kept by the real
		//     server, with no separating bit pattern found. This matches "0004800x" IDs an
		//     earlier session already suspected and tried excluding (see the 2026-09-21 STATUS
		//     note) but ruled out at the time - very likely because bug #1 above was still
		//     masking any effect. We don't have Nintendo's real title catalog to replicate the
		//     general rule, so this is an exact-match list of only the 6 confirmed-dropped IDs.
		//     Other players may have other odd titles the real server also drops that this
		//     doesn't yet cover.
		nusExcludedTitleIDs := map[string]bool{
			"000401300CF00F02": true,
			"00048015484E4250": true,
			"00048005484E4B50": true,
			"00048005484E4950": true,
			"00048015534C524E": true,
			"00048017484E4150": true,
		}
		var titleVersionsXML strings.Builder
		kept := 0
		for _, tv := range titleVersions {
			idNum, err := strconv.ParseUint(tv.TitleId, 10, 64)
			if err != nil {
				continue // not a well-formed decimal TitleId - drop it rather than send garbage
			}
			hexID := fmt.Sprintf("%016X", idNum)
			if nusExcludedTitleIDs[hexID] {
				continue
			}
			kept++
			fmt.Fprintf(&titleVersionsXML, `<TitleVersion><TitleId>%s</TitleId><Version>%s</Version><FsSize>262144</FsSize><TicketSize>848</TicketSize><TMDSize>4660</TMDSize></TitleVersion>`, hexID, tv.Version)
		}
		log.Printf("NUS: GetSystemUpdate echoing %d of %d requested TitleVersion entries back (%d bytes of TitleVersion XML)", kept, len(titleVersions), titleVersionsXML.Len())

		// 2026-09-17: confirmed via a real A/B test that an empty
		// TitleVersion list makes nim reject the response outright
		// (009-6509, its own structural rejection) - echoing every
		// requested title back (this full list) is what gets nim to
		// actually accept the response and proceed past its own
		// update-check stage (verified via mitmproxy: with this in place,
		// the failure moves to 005-4034 at mint's stage instead, i.e.
		// further down the real flow). Do not remove this list again.
		//
		// 2026-09-17: nim's own GetSystemUpdate response parser (traced via
		// Ghidra decompilation of code.bin) explicitly looks up a
		// <TitleHash> element and takes an error path if it's missing or
		// not exactly 32 chars long - this response never included one.
		// Reusing the same dummy value GetSystemTitleHash already returns
		// successfully, since nim calls that endpoint immediately before
		// every GetSystemUpdate and this is very likely the same value it
		// expects echoed back here.
		// 2026-09-22: field order verified against a real captured reply from Nintendo's live
		// NUS server (one-off diagnostic capture, see project_badge_arcade_buy_plays_investigation
		// memory). TitleHash comes LAST, after UploadAuditData - we had it right after ErrorCode,
		// near the start, which is very likely why nim always rejected this response (005-4034),
		// even after every other fix. Real order: Version, DeviceId, MessageId, TimeStamp,
		// ErrorCode, ContentPrefixURL, UncachedContentPrefixURL, TitleVersion..., UploadAuditData,
		// TitleHash.
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><GetSystemUpdateResponse xmlns="urn:nus.wsapi.broadon.com"><Version>1.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ContentPrefixURL>https://nus.c.shop.nicoch.net/ccs/download</ContentPrefixURL><UncachedContentPrefixURL>https://nus.c.shop.nicoch.net/ccs/download</UncachedContentPrefixURL>%s<UploadAuditData>1</UploadAuditData><TitleHash>D2F8020CA37AC652691BF17CDD610182</TitleHash></GetSystemUpdateResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, time.Now().UnixMilli(), titleVersionsXML.String())

	default:
		// Unrecognized NUS method - log the full raw request for review
		// rather than guessing at a response shape blind, same policy as
		// ECS's default case.
		log.Printf("NUS: unrecognized method %q, full body: %s", method.XMLName.Local, string(body))
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><%sResponse xmlns="urn:nus.wsapi.broadon.com"><Version>1.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode></%sResponse></soapenv:Body></soapenv:Envelope>`,
			method.XMLName.Local, deviceID, messageID, time.Now().UnixMilli(), method.XMLName.Local)
	}
}

// 2026-09-17: ias.c.shop.nicoch.net and cas.c.shop.nicoch.net (advertised in
// GetAccountStatus's IasURL/CasURL fields) had no route at all - they fell
// through to handleOLV (a completely unrelated Miiverse/OLV handler), which
// can't produce a valid SOAP response. nim's generic HTTP response parser
// (traced via Ghidra decompilation of code.bin, FUN_00113c84) returns a
// hardcoded 0xC920D086 (module=NIM, summary=Canceled) for any non-200/
// unparseable response, which is the exact "Canceled" result observed on
// every real "buy plays" attempt tonight. No public reference exists for
// IAS/CAS response shapes (unlike ECS/NUS), so this is a best-effort
// generic-success echo, same policy as ECS/NUS's own default cases.
func handleIAS(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	captureShopRequest("ias", r, body)

	var env soapEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		log.Printf("IAS: failed to parse SOAP body: %v (body=%s)", err, string(body))
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	method := env.Body.Method
	deviceID := soapFieldValue(method.Fields, "DeviceId")
	messageID := soapFieldValue(method.Fields, "MessageId")
	log.Printf("IAS: %s DeviceId=%s MessageId=%s, full body: %s", method.XMLName.Local, deviceID, messageID, string(body))

	w.Header().Set("Content-Type", soapContentType(r))
	// Namespace matches PretendoNetwork/SOAP's real WUP IAS handler (see
	// comment on the DeleteSavedCard response above) rather than a guessed
	// ias.wsapi.broadon.com - low confidence (that file shows signs of being
	// a copy-paste of their ecs.js), but plausible and doesn't hurt.
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><%sResponse xmlns="urn:ecs.wsapi.broadon.com"><Version>1.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode></%sResponse></soapenv:Body></soapenv:Envelope>`,
		method.XMLName.Local, deviceID, messageID, time.Now().Unix(), method.XMLName.Local)
}

// 2026-09-17: npvk.app.pretendo.cc/reports - the exact same URL hardcoded in
// Badge Arcade's own binary (CENTER, as "https://npvk.app.nintendo.net/reports",
// found via Ghidra string search right next to X-BOSS-TaskId/nim:aoc content) -
// times out via the generic proxy (wiiUHTTPClient's 10s timeout, same class of
// issue as the already-documented onl-npns.app.pretendo.cc hang). Right after a
// successful GetSystemUpdate during a real "buy plays" attempt, this is called
// and gets nothing back before nim's own internal timeout - very plausibly
// shorter than our 10s proxy timeout - gives up first and treats it as a
// failure, which would explain the "Canceled" result regardless of anything
// else being otherwise correct. No reference exists for this endpoint's real
// response shape (it's not a broadon SOAP service at all, likely Pretendo's
// own or a generic telemetry/violation-report sink), so respond fast with an
// empty success rather than waiting on Pretendo's real, apparently-unreliable
// server for what's very likely a fire-and-forget report anyway.
func handleNPVK(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	log.Printf("NPVK: %s %s from %s -> fast local empty-success (was timing out via generic proxy)", r.Method, r.URL.Path, realIP(r))
	w.WriteHeader(http.StatusOK)
}

func handleCAS(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	captureShopRequest("cas", r, body)

	var env soapEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		log.Printf("CAS: failed to parse SOAP body: %v (body=%s)", err, string(body))
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	method := env.Body.Method
	deviceID := soapFieldValue(method.Fields, "DeviceId")
	messageID := soapFieldValue(method.Fields, "MessageId")
	log.Printf("CAS: %s DeviceId=%s MessageId=%s, full body: %s", method.XMLName.Local, deviceID, messageID, string(body))

	w.Header().Set("Content-Type", soapContentType(r))

	// 2026-09-22: ListItems, traced via a full Ghidra decompile of nim's catalog-response parser
	// (FUN_0011ff98 -> per-item FUN_001267d0 -> per-price FUN_00136448, all in nim's code.bin).
	// The console calls this 6 times with growing backoff then gives up (005-4034) against the
	// old generic-echo reply below, which returned no item list at all. Confirmed from the
	// decompile: the response needs a top-level <ListResultTotalSize> plus one <Items> element
	// per result, each needing <TitleId> first (required - the item is skipped entirely if
	// missing); a <Prices> entry's <LicenseKind> is checked against a fixed table found in the
	// binary (PERMANENT/DEMO/TRIAL/RENTAL/SUBSCRIPT/SERVICE) - SERVICE matches our item's own
	// TitleKind. 2026-09-22 follow-up: the first attempt (flat Id/Amount/Currency under
	// <Prices>) was rejected and retried the same way as the original empty reply - a second,
	// deeper decompile (FUN_00137cc4/FUN_00127fa4) found the real shape: the item id field is
	// <ItemId> (not <Id>), and Amount/Currency are nested inside their own <Price> wrapper, not
	// flat under <Prices>. A separate optional <Limits> array (FUN_00127454) can be omitted
	// entirely - the parser treats a missing <Limits> element as zero limits, not an error.
	// 2026-09-22 follow-up #2: the console (real hardware) crashed inside CENTER (Badge Arcade,
	// title 0004000000153600) while processing this reply - a data abort reading address 0,
	// traced to code.bin @0x0022BA0C. That function walks the item's returned <Attributes>
	// list looking for one named "sys.ItemCode" (the literal string sits at 0x0022BADC in
	// Badge Arcade's own code.bin - it's one of the Attributes the request explicitly asks for
	// via <cas:Attributes>sys.ItemCode</cas:Attributes>, which we weren't returning at all). Not
	// finding it, it falls into a fallback branch that copies from a hardcoded-null source with
	// no null check - a real, unguarded bug in Badge Arcade itself, just never reachable against
	// Nintendo's real servers because they always returned a matching sys.ItemCode. Adding the
	// attribute below routed around that branch - confirmed on real hardware: the console got
	// past this crash entirely and failed later (new PC, new fault) inside FUN_00124c14, whose
	// input is a strtok-style splitter (FUN_00101490) that tokenizes on "." and returns NULL
	// with no caller-side null check if none is found - FUN_002bbee0 (a decimal-string parser)
	// then dereferences that NULL. Two follow-up guesses at *which* dot-less value fed this
	// (sys.ItemCode="0.00" backfilled with the rest of the requested Attributes, then a dotted
	// <ItemId>) both reproduced the exact same crash bit-for-bit, ruling both out. Traced fully
	// via a Ghidra headless decompile of nim's own response parser (not just CENTER's consumer
	// code): FUN_00124c14's input traces back through FUN_001248b4 -> FUN_0022af28 ->
	// FUN_00356048, which reads *(int*)(*item+0x10)+4 (a *different* accessor than the
	// Attributes-list walk at +0x18/+0x1c) - the item's <Prices> sub-object. Inside nim's own
	// per-price parser (FUN_00136448 -> FUN_00137cc4 -> FUN_0013873c -> FUN_00127fa4, all in
	// nim's code.bin), <Amount>'s text is copied verbatim - not reformatted - into that exact
	// offset, with <Currency> right after it. Our <Amount>0</Amount> is the literal string "0",
	// with no decimal point - looked like the tokenizer's cause, but three separate dotted-value
	// attempts (sys.ItemCode, ItemId, Amount) all reproduced the exact same crash bit-for-bit,
	// which live GDB (breakpoint at CENTER's FUN_00356048, Luma3DS debug stub, 2026-09-22)
	// finally explained: the live item struct's Attributes count/pointer (+0x18/+0x1c) were
	// perfect - exactly 5, matching every <Attributes> we send - but the Prices count/pointer
	// (+0x10/+0x14) were both zero, meaning nim's parser (FUN_001267d0 in nim's code.bin) never
	// found a <Prices> element at all, despite one being right there in the XML with valid
	// content (every sub-field of it was independently verified correct: LicenseKind "SERVICE"
	// matches nim's table exactly, missing <Limits> is explicitly handled as success not error).
	// nim's per-item parser checks TitleIncluded/ContentIndex, then Attributes, then Prices last
	// - if that lookup is a forward-only cursor scan rather than a full re-scan per element name
	// (typical for a lightweight embedded XML parser), and our document has <Prices> BEFORE
	// <Attributes>, looking for Attributes first walks the cursor past Prices before nim ever
	// looks for it. Reordered to put <Prices> after <Attributes>, matching nim's internal check
	// order instead of guessing at content formatting.
	if method.XMLName.Local == "ListTitlesEx" {
		if resp, ok := casListTitlesEx(body, deviceID, messageID); ok {
			w.Write([]byte(resp))
			return
		}
	}
	if method.XMLName.Local == "ListItems" {
		titleID := soapFieldValue(method.Fields, "TitleId")
		if titleID == "" {
			titleID = casServiceTitleFor(soapFieldValue(method.Fields, "ApplicationId"))
		}
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><ListItemsResponse xmlns="urn:cas.wsapi.broadon.com"><Version>1.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode><ListResultTotalSize>1</ListResultTotalSize><Items><TitleId>%s</TitleId><Attributes><Name>sys.ItemCode</Name><Value>0.00</Value></Attributes><Attributes><Name>NewSince</Name><Value>0</Value></Attributes><Attributes><Name>TitleVersion</Name><Value>0</Value></Attributes><Attributes><Name>InitialPurchaseOnly</Name><Value>false</Value></Attributes><Attributes><Name>MaxServiceDays</Name><Value>0</Value></Attributes><Prices><ItemId>1.00</ItemId><Price><Amount>1.00</Amount><Currency>EUR</Currency></Price><LicenseKind>SERVICE</LicenseKind></Prices></Items></ListItemsResponse></soapenv:Body></soapenv:Envelope>`,
			deviceID, messageID, time.Now().UnixMilli(), titleID)
		return
	}

	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><%sResponse xmlns="urn:cas.wsapi.broadon.com"><Version>1.0</Version><DeviceId>%s</DeviceId><MessageId>%s</MessageId><TimeStamp>%d</TimeStamp><ErrorCode>0</ErrorCode></%sResponse></soapenv:Body></soapenv:Envelope>`,
		method.XMLName.Local, deviceID, messageID, time.Now().UnixMilli(), method.XMLName.Local)
}

// casServiceTitleFor is the round-pack service title (0004000D...) of the game
// that asks CAS ListItems, which sends only its ApplicationId (0004000000...).
// The pack must belong to the same regional release: a US Badge Arcade
// (0004000000153500) offered the other regions' pack (0004000D00153600) shows
// "this service can not be used in your region" (HeyTay82, 2026-10-08).
func casServiceTitleFor(applicationID string) string {
	if len(applicationID) == 16 && strings.HasPrefix(strings.ToUpper(applicationID), "00040000") {
		return "0004000D" + strings.ToUpper(applicationID[8:])
	}
	return "0004000D00153600"
}
