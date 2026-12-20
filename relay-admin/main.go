package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/redis/go-redis/v9"
)

// runtimeCache - same pattern as account-proxy's (see project_redis_runtime_cache
// memory): a small shared Redis-backed cache for routine tasks to persist
// resources across restarts, keyed/TTL'd per caller. Fails open on a Redis
// outage (reports a miss / silently no-ops) rather than breaking the caller.
var runtimeCacheClient = redis.NewClient(&redis.Options{
	Addr: "127.0.0.1:6379",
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

// pnidForPID resolves pid -> PNID via pnid_cache, behind the Redis mapping
// cache shared with account-proxy ("pnid:<pid>" / "pidof:<pnid>"). PNID <-> PID
// mappings never change, so entries live 30 days and are never invalidated.
// Only non-empty results are cached, so a not-yet-known PID is retried.
func pnidForPID(pid int64) (string, error) {
	key := "pnid:" + strconv.FormatInt(pid, 10)
	if v, ok := runtimeCacheGet(context.Background(), key); ok {
		return v, nil
	}
	var pnid string
	if err := db.QueryRow(`SELECT pnid FROM pnid_cache WHERE pid = $1`, pid).Scan(&pnid); err != nil {
		return "", err
	}
	if pnid != "" {
		runtimeCacheSet(context.Background(), key, pnid, pnidMappingTTL)
		runtimeCacheSet(context.Background(), "pidof:"+pnid, strconv.FormatInt(pid, 10), pnidMappingTTL)
	}
	return pnid, nil
}

const pnidMappingTTL = 30 * 24 * time.Hour

// pidForPNID is the reverse of pnidForPID (same shared cache keys).
func pidForPNID(pnid string) (int64, error) {
	if v, ok := runtimeCacheGet(context.Background(), "pidof:"+pnid); ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n != 0 {
			return n, nil
		}
	}
	var pid int64
	if err := db.QueryRow(`SELECT pid FROM pnid_cache WHERE pnid = $1`, pnid).Scan(&pid); err != nil {
		return 0, err
	}
	if pid != 0 {
		runtimeCacheSet(context.Background(), "pidof:"+pnid, strconv.FormatInt(pid, 10), pnidMappingTTL)
		runtimeCacheSet(context.Background(), "pnid:"+strconv.FormatInt(pid, 10), pnid, pnidMappingTTL)
	}
	return pid, nil
}

const redirectsAPICacheKey = "relay-admin:api-redirects"

// invalidateRedirectsCache must be called after every write to the redirects
// table (all writers live in this file).
func invalidateRedirectsCache() {
	runtimeCacheClient.Del(context.Background(), redirectsAPICacheKey)
	announceInvalidation("config:redirects")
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

var gameServerTitles = map[string]string{
	"00003200": "Friends / Presence",
	"1005A000": "WiiU Chat",
	"1010EB00": "Mario Kart 8",
	"1012F100": "Wii Sports Club",
	"10145E00": "Angry Birds Star Wars",
	"10100D01": "Wii Karaoke U by JOYSOUND",
	"100E4B00": "Super Smash Bros.",
	"1014B700": "Minecraft: WiiU Edition",
	"10138B00": "Pokemon Art Academy",
	"10104E00": "Animal Crossing: amiibo Festival",
	"1019EC00": "Yo-Kai Watch Blasters",
	"10189B00": "Pokémon Rumble World",
	"00134600": "Nintendo Badge Arcade",
}

// formatHMS renders a duration as hh:mm:ss (hours are not capped at 24).
func formatHMS(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int64(d.Seconds())
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, (s%3600)/60, s%60)
}

// resolveGameName tries game server hex first (current connection), then TitleID as fallback.
// Returns "" when neither resolves so templates can show a fallback.
func resolveGameName(titleID int64, serverHex string) string {
	if serverHex != "" {
		if name, ok := gameServerTitles[strings.ToUpper(serverHex)]; ok {
			return name
		}
	}
	if titleID != 0 {
		key := fmt.Sprintf("%08X", uint64(titleID)&0xFFFFFFFF)
		if name, ok := gameServerTitles[key]; ok {
			return name
		}
	}
	return ""
}

var tmplFuncs = template.FuncMap{
	// msgKey is the i18n key of a fixed ?msg= notice ("" when it has none).
	"msgKey": func(msg string) string { return msgKeys[msg] },
	// supportURL is the Discord invite (paypal.go) shown as a contact link
	// next to a handful of PayPal/gift-code error messages.
	"supportURL": func() string { return supportDiscordURL },
	// sportKey is the i18n key of a WSC sport name ("Bowling" -> "sport.bowling").
	"sportKey":        func(name string) string { return "sport." + strings.ToLower(name) },
	"wscKindLabel":    wscKindLabel,
	"wscTunnelRegion": wscTunnelRegion,
	"add1":            func(i int) int { return i + 1 },
	// connectedFor renders how long a connection established at the given unix
	// time has been up, as hh:mm:ss ("—" when unknown).
	"connectedFor": func(since int64) string {
		if since <= 0 {
			return "—"
		}
		return formatHMS(time.Since(time.Unix(since, 0)))
	},
	"gameTitle": func(id string) string {
		if id == "" {
			return "—"
		}
		upper := strings.ToUpper(id)
		if title, ok := gameServerTitles[upper]; ok {
			return title
		}
		return upper
	},
	"gameTitleFull": func(id string) string {
		if id == "" {
			return "—"
		}
		upper := strings.ToUpper(id)
		if title, ok := gameServerTitles[upper]; ok {
			return title + " (" + upper + ")"
		}
		return upper
	},
	"gameName": func(id int64) string {
		if id == 0 {
			return ""
		}
		key := fmt.Sprintf("%08X", uint64(id)&0xFFFFFFFF)
		if name, ok := gameServerTitles[key]; ok {
			return name
		}
		return fmt.Sprintf("%016X", uint64(id))
	},
	"resolveGameName": resolveGameName,
	// localTime renders a time.Time as a <span> carrying the real UTC instant plus a
	// UTC-formatted fallback (for no-JS clients / crawlers). localTimeScript then
	// rewrites it client-side to the viewer's local wall-clock time, labeled "UTC+X"
	// per the viewer's own offset — the server itself runs on Europe/Berlin time, so
	// naively formatting server-local time and slapping "UTC" on it (the previous
	// behavior) was simply wrong.
	// layout: "date" (2006-01-02), "datetime" (2006-01-02 15:04), "datetime-sec"
	// (2006-01-02 15:04:05), or "match" (15:04 if today, else "Jan 2, 15:04").
	"localTime": func(t time.Time, layout string) template.HTML {
		u := t.UTC()
		var fallback string
		switch layout {
		case "date":
			fallback = u.Format("2006-01-02")
		case "datetime-sec":
			fallback = u.Format("2006-01-02 15:04:05") + " UTC"
		case "match":
			now := time.Now().UTC()
			if u.Year() == now.Year() && u.YearDay() == now.YearDay() {
				fallback = u.Format("15:04") + " UTC"
			} else {
				fallback = u.Format("Jan 2, 15:04") + " UTC"
			}
		default:
			layout = "datetime"
			fallback = u.Format("2006-01-02 15:04") + " UTC"
		}
		return template.HTML(fmt.Sprintf(`<span class="ptime" data-utc="%s" data-layout="%s">%s</span>`,
			u.Format(time.RFC3339), layout, template.HTMLEscapeString(fallback)))
	},
}

// localTimeScript rewrites every .ptime span (see the localTime template func above)
// from its server-rendered UTC fallback to the viewer's local wall-clock time, suffixed
// with their own "UTC+X"/"UTC-X" offset. Kept as one shared snippet and appended into
// each page template rather than duplicated per page.
const localTimeScript = `<script>
(function(){
function two(n){return n<10?'0'+n:''+n;}
var months=['Jan','Feb','Mar','Apr','May','Jun','Jul','Aug','Sep','Oct','Nov','Dec'];
function offsetLabel(d){
  var m=-d.getTimezoneOffset();
  var sign=m>=0?'+':'-';
  m=Math.abs(m);
  var h=Math.floor(m/60), mm=m%60;
  return 'UTC'+sign+h+(mm?':'+two(mm):'');
}
function fmt(d, layout){
  var Y=d.getFullYear(), M=d.getMonth()+1, D=d.getDate(), h=d.getHours(), mi=d.getMinutes(), s=d.getSeconds();
  if (layout==='date') return Y+'-'+two(M)+'-'+two(D);
  if (layout==='datetime-sec') return Y+'-'+two(M)+'-'+two(D)+' '+two(h)+':'+two(mi)+':'+two(s);
  if (layout==='match'){
    var now=new Date();
    if (Y===now.getFullYear() && M===(now.getMonth()+1) && D===now.getDate()) return two(h)+':'+two(mi);
    return months[M-1]+' '+D+', '+two(h)+':'+two(mi);
  }
  return Y+'-'+two(M)+'-'+two(D)+' '+two(h)+':'+two(mi);
}
document.querySelectorAll('.ptime').forEach(function(el){
  var d = new Date(el.getAttribute('data-utc'));
  if (isNaN(d.getTime())) return;
  var layout = el.getAttribute('data-layout') || 'datetime';
  var suffix = layout==='date' ? '' : (' ' + offsetLabel(d));
  el.textContent = fmt(d, layout) + suffix;
});
})();
</script>`

const dbSchema = `
CREATE TABLE IF NOT EXISTS redirects (
	id             SERIAL      PRIMARY KEY,
	type           TEXT        NOT NULL CHECK (type IN ('iosu', 'dns')),
	address        TEXT,
	from_host      TEXT        NOT NULL,
	to_host        TEXT        NOT NULL,
	game_server_id TEXT,
	port           INTEGER,
	enabled        BOOLEAN     NOT NULL DEFAULT true,
	created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS relay_requests (
	id             BIGSERIAL   PRIMARY KEY,
	pid            BIGINT      NOT NULL,
	game_server_id TEXT        NOT NULL,
	requested_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS banned_users (
	pid            BIGINT      PRIMARY KEY,
	reason         TEXT,
	created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Real Wii U Home Menu SpotPass system announcements (sysmsg1/sysmsg2, TitleId
-- 000500101004d100) - format confirmed against a genuine decrypted 2023
-- Nintendo eShop-closure message recovered from PretendoNetwork/BOSS's own
-- seed data. Read by account-proxy's handleWiiUSysMsgTasksheet/File on every
-- console poll - no rebuild or restart needed.
CREATE TABLE IF NOT EXISTS wiiu_system_messages (
	id             SERIAL      PRIMARY KEY,
	subject        TEXT        NOT NULL,
	body           TEXT        NOT NULL,
	title_id       TEXT        NOT NULL DEFAULT '000500101004d100',
	high_priority  BOOLEAN     NOT NULL DEFAULT false,
	active         BOOLEAN     NOT NULL DEFAULT true,
	region         TEXT        NOT NULL DEFAULT '',
	created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE wiiu_system_messages ADD COLUMN IF NOT EXISTS region TEXT NOT NULL DEFAULT '';

-- 3DS's own equivalent generic system-message channel (sysmsg1/sysmsg2/
-- sysmsg3, TitleId 000400300000a102 or 000400300000b102 - likely region
-- variants) - bossAppIds/TitleIds confirmed live against Pretendo's real BOSS
-- server 2026-08-24, recovered from PretendoNetwork/BOSS's list-known-boss-
-- apps.ts registry. Unlike the Wii U version, the inner <Message> XML format
-- itself is NOT independently confirmed for 3DS (reused from the genuine
-- Wii U example as a reasonable bet, not a verified 3DS sample).
CREATE TABLE IF NOT EXISTS n3ds_system_messages (
	id             SERIAL      PRIMARY KEY,
	subject        TEXT        NOT NULL,
	body           TEXT        NOT NULL,
	title_id       TEXT        NOT NULL DEFAULT '000400300000a102',
	high_priority  BOOLEAN     NOT NULL DEFAULT false,
	active         BOOLEAN     NOT NULL DEFAULT true,
	region         TEXT        NOT NULL DEFAULT '',
	created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE n3ds_system_messages ADD COLUMN IF NOT EXISTS region TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS admin_certs (
	id         SERIAL      PRIMARY KEY,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	cert_pem   TEXT        NOT NULL,
	key_pem    TEXT        NOT NULL
);

CREATE TABLE IF NOT EXISTS pnid_cache (
	pid        BIGINT      PRIMARY KEY,
	pnid       TEXT        NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS patreon_links (
	pid             BIGINT      PRIMARY KEY,
	patreon_user_id TEXT        NOT NULL UNIQUE,
	full_name       TEXT        NOT NULL DEFAULT '',
	linked_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS patreon_pending (
	ref             TEXT        PRIMARY KEY,
	patreon_user_id TEXT        NOT NULL,
	coins           INTEGER     NOT NULL,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- PayPal one-shot coin purchases (paypal.go). The gift code minted for a
-- captured order lives in account-proxy's coin_gift_codes, next to the
-- wallet tables it owns; this table is only this purchase flow's own
-- bookkeeping of what each PayPal order was for.
CREATE TABLE IF NOT EXISTS paypal_orders (
	order_id   TEXT        PRIMARY KEY,
	cents      INTEGER     NOT NULL,
	status     TEXT        NOT NULL DEFAULT 'created',
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One MCP API key per account; only its SHA-256 is kept (shown once on reset).
CREATE TABLE IF NOT EXISTS mcp_api_keys (
	pid          BIGINT      PRIMARY KEY,
	key_hash     TEXT        NOT NULL UNIQUE,
	key_prefix   TEXT        NOT NULL,
	created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	last_used_at TIMESTAMPTZ
);

-- What an account chose to share publicly (both off by default): its Wii U's online state on
-- the stream overlay (whose URL only carries a PNID), and a listing with online status and
-- current game on the public Who's Online page.
CREATE TABLE IF NOT EXISTS presence_sharing (
	pid            BIGINT      PRIMARY KEY,
	overlay_online BOOLEAN     NOT NULL DEFAULT false,
	public_list    BOOLEAN     NOT NULL DEFAULT false,
	updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- OAuth2 clients ("Login with Revivetendo" apps), self-registered by any
-- player from /my/oauth-apps. client_secret_hash is SHA-256, same convention
-- as mcp_api_keys; redirect_uris is one URI per line, matched exactly (no
-- prefix matching) in /oauth/authorize. The reserved row client_id='dashboard'
-- is the dashboard's own first-party client (owner_pid 0, never listed, never
-- shown a consent screen).
CREATE TABLE IF NOT EXISTS oauth_clients (
	client_id             TEXT        PRIMARY KEY,
	client_secret_hash    TEXT        NOT NULL,
	client_secret_prefix  TEXT        NOT NULL,
	owner_pid             BIGINT      NOT NULL,
	name                  TEXT        NOT NULL,
	redirect_uris         TEXT        NOT NULL,
	is_public             BOOLEAN     NOT NULL DEFAULT false,
	created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Per-account, per-client consent so /oauth/authorize only has to show the
-- "this app wants to know who you are" screen once per client.
CREATE TABLE IF NOT EXISTS oauth_consents (
	pid        BIGINT      NOT NULL,
	client_id  TEXT        NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
	scope      TEXT        NOT NULL,
	granted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (pid, client_id)
);
`

const seedRedirects = `
INSERT INTO redirects (type, from_host, to_host, game_server_id, port, access_mode)
SELECT 'dns', 'account.pretendo.cc', '45.157.178.35', '1005A000', 60004, 'open'
WHERE NOT EXISTS (SELECT 1 FROM redirects WHERE game_server_id = '1005A000');

UPDATE redirects SET port = 60004 WHERE game_server_id = '1005A000' AND port IS NULL;

INSERT INTO redirects (type, from_host, to_host, game_server_id, port, access_mode)
SELECT 'dns', 'account.pretendo.cc', '45.157.178.35', '1010EB00', 60002, 'open'
WHERE NOT EXISTS (SELECT 1 FROM redirects WHERE game_server_id = '1010EB00');

INSERT INTO redirects (type, from_host, to_host, game_server_id, port, access_mode)
SELECT 'dns', 'account.pretendo.cc', '45.157.178.35', '101D9D00', 60016, 'open'
WHERE NOT EXISTS (SELECT 1 FROM redirects WHERE game_server_id = '101D9D00');

INSERT INTO redirects (type, from_host, to_host, game_server_id, port, access_mode)
SELECT 'dns', 'account.pretendo.cc', '45.157.178.35', '00134600', 60018, 'open'
WHERE NOT EXISTS (SELECT 1 FROM redirects WHERE game_server_id = '00134600');

INSERT INTO redirects (type, from_host, to_host, game_server_id, port, access_mode)
SELECT 'dns', 'account.pretendo.cc', '45.157.178.35', '10100D01', 60022, 'open'
WHERE NOT EXISTS (SELECT 1 FROM redirects WHERE game_server_id = '10100D01');
`

type Redirect struct {
	ID           int       `json:"id"`
	Type         string    `json:"type"`
	Address      string    `json:"address,omitempty"`
	FromHost     string    `json:"from_host"`
	ToHost       string    `json:"to_host"`
	GameServerID string    `json:"game_server_id,omitempty"`
	Port         int       `json:"port,omitempty"`
	AccessMode   string    `json:"access_mode"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
}

type BannedUser struct {
	PID       int64     `json:"pid"`
	PNID      string    `json:"pnid,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type AccessLevelEntry struct {
	PID         int64     `json:"pid"`
	PNID        string    `json:"pnid,omitempty"`
	AccessLevel int       `json:"access_level"`
	Note        string    `json:"note,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type RecentRequest struct {
	PID          int64     `json:"pid"`
	PNID         string    `json:"pnid,omitempty"`
	GameServerID string    `json:"game_server_id"`
	RequestedAt  time.Time `json:"requested_at"`
}

type OnlineUser struct {
	PID           int64
	PNID          string
	TitleID       int64
	GameServerHex string
	GameName      string
}

type Stats struct {
	TotalPIDs       int `json:"total_pids"`
	TotalRequests   int `json:"total_requests"`
	Requests24h     int `json:"requests_last_24h"`
	ActiveRedirects int `json:"active_redirects"`
}

var db *sql.DB

// swapdoodleDB/swapdoodleS3 are a separate connection to swapdoodle-server's
// own Postgres DB/S3 bucket (not wiiuchat) - see adminSwapdoodle* handlers.
// Credentials loaded from swapdoodle/.env at startup (see main()), same
// approach as account-proxy's swapdoodleS3() client.
var swapdoodleDB *sql.DB
var swapdoodleS3 *minio.Client
var swapdoodleS3Bucket string

// addWiiUTitleNames adds the generated WiiUBrew title list
// (wiiu_titles_wiiubrew.go, see scripts/gen_wiiu_titles.py) to gameServerTitles,
// keyed like the rest of the dashboard by the title ID's low 32 bits. The
// hand-written names above win.
func addWiiUTitleNames() {
	added := 0
	for tid, name := range wiiubrewTitleNames {
		key := fmt.Sprintf("%08X", tid&0xFFFFFFFF)
		if _, ok := gameServerTitles[key]; !ok {
			gameServerTitles[key] = name
			added++
		}
	}
	log.Printf("[titles] added %d Wii U title names", added)
}

func main() {
	godotenv.Load("/nico-pretendo-bridge/wiiu-chat-secure/.env")
	addWiiUTitleNames()

	var err error
	db, err = sql.Open("postgres", os.Getenv("PN_WUC_POSTGRES_URI"))
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer db.Close()

	if _, err = db.Exec(dbSchema); err != nil {
		log.Fatalf("schema: %v", err)
	}
	db.Exec(relaysSchema)
	ensureDashboardOAuthClient()
	db.Exec(`ALTER TABLE redirects ADD COLUMN IF NOT EXISTS game_server_id TEXT`)
	db.Exec(`ALTER TABLE redirects ADD COLUMN IF NOT EXISTS port INTEGER`)
	db.Exec(`ALTER TABLE redirects ADD COLUMN IF NOT EXISTS access_mode TEXT NOT NULL DEFAULT 'open'`)
	// Network is public now, not invite-only - new redirects (including ones added
	// through the admin panel, which don't specify access_mode explicitly) should
	// default to instant access rather than requiring a manual whitelist entry.
	db.Exec(`ALTER TABLE redirects ALTER COLUMN access_mode SET DEFAULT 'open'`)

	// swapdoodle's own DB/S3 - separate from wiiuchat, see adminSwapdoodle*.
	// Loaded via absolute path since this process's cwd is the repo root, not
	// this service's own directory (confirmed via /proc/<pid>/cwd 2026-08-24 -
	// a plain relative "../swapdoodle/.env" silently resolves outside the repo).
	if sdEnv, err := godotenv.Read("/nico-pretendo-bridge/swapdoodle/.env"); err == nil {
		swapdoodleDB, err = sql.Open("postgres", sdEnv["PN_SD_POSTGRES_URI"])
		if err != nil {
			log.Printf("swapdoodle db: %v", err)
		}
		s3Secure, err := strconv.ParseBool(strings.TrimSpace(sdEnv["PN_SD_CONFIG_S3_SECURE"]))
		if err != nil {
			s3Secure = true
		}
		swapdoodleS3, err = minio.New(sdEnv["PN_SD_CONFIG_S3_ENDPOINT"], &minio.Options{
			Creds:  credentials.NewStaticV4(sdEnv["PN_SD_CONFIG_S3_ACCESS_KEY"], sdEnv["PN_SD_CONFIG_S3_ACCESS_SECRET"], ""),
			Secure: s3Secure,
		})
		if err != nil {
			log.Printf("swapdoodle s3: %v", err)
		}
		swapdoodleS3Bucket = sdEnv["PN_SD_CONFIG_S3_BUCKET"]
		swapdoodleGRPCPort = strings.TrimSpace(sdEnv["PN_SD_GRPC_SERVER_PORT"])
		swapdoodleGRPCAPIKey = strings.TrimSpace(sdEnv["PN_SD_CONFIG_GRPC_API_KEY"])
	} else {
		log.Printf("swapdoodle .env not found, swapdoodle admin page disabled: %v", err)
	}

	if _, err = db.Exec(seedRedirects); err != nil {
		log.Fatalf("seed: %v", err)
	}

	// Ensure at least one admin client cert exists; rotate on schedule.
	if initCert, err := latestAdminCert(); err != nil {
		log.Fatalf("cert check: %v", err)
	} else if initCert == nil {
		log.Printf("no admin cert found, generating initial cert")
		if err := rotateCert(); err != nil {
			log.Printf("initial cert generation failed: %v", err)
		}
	}
	go certRotationLoop()
	loadClientCertPool()

	http.HandleFunc("/", landingUI)
	http.HandleFunc("/api/redirects", apiRedirects)
	http.HandleFunc("/api/stats", apiStats)
	http.HandleFunc("/stats/", statsUI)
	http.HandleFunc("/stats/card.svg", statsCard)
	http.HandleFunc("/my/login", myLoginHandler)
	http.HandleFunc("/my/logout", myLogoutHandler)
	http.HandleFunc("/my/discord", myDiscordHandler)
	http.HandleFunc("/my/discord/presence/start", myDiscordPresenceStart)
	http.HandleFunc("/my/discord/presence/callback", myDiscordPresenceCallback)
	http.HandleFunc("/my/discord/presence/unlink", myDiscordPresenceUnlink)
	http.HandleFunc("/my/account", myAccountHandler)
	http.HandleFunc("/my/account/api-key", myAPIKeyResetHandler)
	http.HandleFunc("/my/account/sharing", myPresenceSharingHandler)
	http.HandleFunc("/my/mcp", myMCPHandler)
	http.HandleFunc("/my/ai-tools", myAIToolsHandler)
	http.HandleFunc("/my/patreon", myPatreonHandler)
	http.HandleFunc("/my/patreon/start", myPatreonStart)
	http.HandleFunc("/my/patreon/callback", myPatreonCallback)
	http.HandleFunc("/my/patreon/unlink", myPatreonUnlink)
	http.HandleFunc("/patreon/webhook", patreonWebhook)
	http.HandleFunc("/buy-coins", buyCoinsHandler)
	http.HandleFunc("/buy-coins/start", buyCoinsStart)
	http.HandleFunc("/buy-coins/return", buyCoinsReturn)
	http.HandleFunc("/buy-coins/cancel", buyCoinsCancel)
	http.HandleFunc("/my/redeem", myRedeemHandler)
	http.HandleFunc("/my/", myHandler)
	registerBadgeEditor()
	registerSongEditor()
	registerVideos()
	registerCommunityApps()
	http.HandleFunc("/activity/random-mii", activityRandomMiiHandler)
	http.HandleFunc("/activity/bgm.mp3", activityBGMHandler)
	http.HandleFunc("/activity/logo.png", activityLogoHandler)
	http.HandleFunc("/activity/", activityHandler)
	http.HandleFunc("/admin/", requireClientCert(adminUI))
	http.HandleFunc("/admin/add", requireClientCert(adminAdd))
	http.HandleFunc("/admin/delete", requireClientCert(adminDelete))
	http.HandleFunc("/admin/toggle", requireClientCert(adminToggle))

	http.HandleFunc("/admin/relays/", requireClientCert(adminRelays))
	http.HandleFunc("/admin/relays/add", requireClientCert(adminRelaysAdd))
	http.HandleFunc("/admin/relays/toggle", requireClientCert(adminRelaysToggle))
	http.HandleFunc("/admin/relays/delete", requireClientCert(adminRelaysDelete))
	http.HandleFunc("/admin/rvta/", requireClientCert(adminRvta))
	http.HandleFunc("/admin/rvta/export.csv", requireClientCert(adminRvtaExport))
	http.HandleFunc("/admin/rvta/dump", requireClientCert(adminRvtaDump))
	http.HandleFunc("/admin/coins/", requireClientCert(adminCoins))
	http.HandleFunc("/admin/coins/adjust", requireClientCert(adminCoinsAdjust))
	http.HandleFunc("/admin/bans/", requireClientCert(adminBans))
	http.HandleFunc("/admin/bans/add", requireClientCert(adminBanAdd))
	http.HandleFunc("/admin/bans/remove", requireClientCert(adminBanRemove))
	http.HandleFunc("/admin/mk8-whitelist/", requireClientCert(adminMK8Whitelist))
	http.HandleFunc("/admin/mk8-whitelist/add", requireClientCert(adminMK8WhitelistAdd))
	http.HandleFunc("/admin/mk8-whitelist/remove", requireClientCert(adminMK8WhitelistRemove))
	http.HandleFunc("/admin/mk8-whitelist/mode", requireClientCert(adminMK8WhitelistSetMode))
	http.HandleFunc("/admin/access/", requireClientCert(adminAccess))
	http.HandleFunc("/admin/access/set", requireClientCert(adminAccessSet))
	http.HandleFunc("/admin/access/remove", requireClientCert(adminAccessRemove))
	http.HandleFunc("/admin/spotpass-wiiu/", requireClientCert(adminSpotpassWiiU))
	http.HandleFunc("/admin/spotpass-wiiu/add", requireClientCert(adminSpotpassWiiUAdd))
	http.HandleFunc("/admin/spotpass-wiiu/toggle", requireClientCert(adminSpotpassWiiUToggle))
	http.HandleFunc("/admin/spotpass-wiiu/remove", requireClientCert(adminSpotpassWiiURemove))
	http.HandleFunc("/admin/spotpass-3ds/", requireClientCert(adminSwapdoodle))
	http.HandleFunc("/admin/spotpass-3ds/detail/", requireClientCert(adminSwapdoodleNoteDetail))
	http.HandleFunc("/admin/spotpass-3ds/note/", requireClientCert(adminSwapdoodleNotePage))
	http.HandleFunc("/admin/spotpass-3ds/thumbnail/", requireClientCert(adminSwapdoodleThumbnail))
	http.HandleFunc("/admin/spotpass-3ds/lookup", requireClientCert(adminSwapdoodleLookup))
	http.HandleFunc("/admin/spotpass-3ds/raw", requireClientCert(adminSwapdoodleRaw))
	http.HandleFunc("/admin/spotpass-3ds-sysmsg/", requireClientCert(adminSpotpass3DSSysMsg))
	http.HandleFunc("/admin/spotpass-3ds-sysmsg/add", requireClientCert(adminSpotpass3DSSysMsgAdd))
	http.HandleFunc("/admin/spotpass-3ds-sysmsg/toggle", requireClientCert(adminSpotpass3DSSysMsgToggle))
	http.HandleFunc("/admin/spotpass-3ds-sysmsg/remove", requireClientCert(adminSpotpass3DSSysMsgRemove))
	http.HandleFunc("/admin/certs/rotate", requireClientCert(adminCertsRotate))
	http.HandleFunc("/admin/client-cert.p12", requireClientCert(adminClientCert))

	// JSON API for the native Android admin app - see "JSON admin API" section below.
	http.HandleFunc("/admin/api-docs/", requireClientCert(adminAPIDocs))
	http.HandleFunc("/admin/api/v1/ping", requireClientCert(apiV1Ping))
	http.HandleFunc("/admin/api/v1/game-titles", requireClientCert(apiV1GameTitles))
	http.HandleFunc("/admin/api/v1/cert-status", requireClientCert(apiV1CertStatus))
	http.HandleFunc("/admin/api/v1/redirects", requireClientCert(apiV1Redirects))
	http.HandleFunc("/admin/api/v1/redirects/add", requireClientCert(apiV1RedirectsAdd))
	http.HandleFunc("/admin/api/v1/redirects/delete", requireClientCert(apiV1RedirectsDelete))
	http.HandleFunc("/admin/api/v1/redirects/toggle", requireClientCert(apiV1RedirectsToggle))
	http.HandleFunc("/admin/api/v1/bans", requireClientCert(apiV1Bans))
	http.HandleFunc("/admin/api/v1/bans/add", requireClientCert(apiV1BansAdd))
	http.HandleFunc("/admin/api/v1/bans/remove", requireClientCert(apiV1BansRemove))
	http.HandleFunc("/admin/api/v1/mk8-whitelist", requireClientCert(apiV1MK8Whitelist))
	http.HandleFunc("/admin/api/v1/mk8-whitelist/add", requireClientCert(apiV1MK8WhitelistAdd))
	http.HandleFunc("/admin/api/v1/mk8-whitelist/remove", requireClientCert(apiV1MK8WhitelistRemove))
	http.HandleFunc("/admin/api/v1/access", requireClientCert(apiV1Access))
	http.HandleFunc("/admin/api/v1/access/set", requireClientCert(apiV1AccessSet))
	http.HandleFunc("/admin/api/v1/access/remove", requireClientCert(apiV1AccessRemove))
	http.HandleFunc("/admin/api/v1/spotpass-wiiu", requireClientCert(apiV1SpotpassWiiU))
	http.HandleFunc("/admin/api/v1/spotpass-wiiu/add", requireClientCert(apiV1SpotpassWiiUAdd))
	http.HandleFunc("/admin/api/v1/spotpass-wiiu/toggle", requireClientCert(apiV1SpotpassWiiUToggle))
	http.HandleFunc("/admin/api/v1/spotpass-wiiu/remove", requireClientCert(apiV1SpotpassWiiURemove))
	http.HandleFunc("/admin/api/v1/spotpass-3ds", requireClientCert(apiV1Spotpass3DSNotes))
	http.HandleFunc("/admin/api/v1/spotpass-3ds-sysmsg", requireClientCert(apiV1Spotpass3DSSysMsg))
	http.HandleFunc("/admin/api/v1/spotpass-3ds-sysmsg/add", requireClientCert(apiV1Spotpass3DSSysMsgAdd))
	http.HandleFunc("/admin/api/v1/spotpass-3ds-sysmsg/toggle", requireClientCert(apiV1Spotpass3DSSysMsgToggle))
	http.HandleFunc("/admin/api/v1/spotpass-3ds-sysmsg/remove", requireClientCert(apiV1Spotpass3DSSysMsgRemove))

	http.HandleFunc("/wsc-public/", adminWSC)
	http.HandleFunc("/wsc-public/nat/", wscNATInfo)
	http.HandleFunc("/wsc-public/api/players", apiWSCPlayers)
	http.HandleFunc("/wsc-public/overlay", apiWSCOverlay)
	http.HandleFunc("/wsc-public/api/online", apiWSCOverlayOnline)
	http.HandleFunc("/mk8-public/", adminMK8)
	http.HandleFunc("/mk8-public/api/players", apiMK8Players)
	http.HandleFunc("/mk8-public/clear-inactive", adminMK8ClearInactive)
	http.HandleFunc("/online/", publicOnlineHandler)
	http.HandleFunc("/online/api", apiPublicOnline)

	// My Photos gets its own dedicated port AND its own mux - account-proxy's
	// OLV dispatch (main.go's userPhotosProxy) reverse-proxies
	// 3dsphotos.nicoch.net straight here. A separate mux (not
	// http.DefaultServeMux) keeps every other /my/* page - apps, videos,
	// oauth-apps, account, the real dashboard itself - off this 3DS-facing
	// domain entirely; it should only ever show the photo library.
	go func() {
		photosMux := http.NewServeMux()
		registerUserPhotos(photosMux)
		const photosAddr = "127.0.0.1:7575"
		log.Printf("relay-admin (my-photos) listening on %s", photosAddr)
		// Dedicated to this one feature, so safe to bound generously but
		// finitely: with no timeout at all, a dropped/stalled connection
		// from the 3DS's weak WiFi mid-upload left the request hanging
		// forever instead of ever actually failing.
		srv := &http.Server{
			Addr:         photosAddr,
			Handler:      themeMiddleware(photosMux),
			ReadTimeout:  5 * time.Minute,
			WriteTimeout: 5 * time.Minute,
			IdleTimeout:  2 * time.Minute,
		}
		log.Fatal(srv.ListenAndServe())
	}()

	addr := "127.0.0.1:9004"
	log.Printf("relay-admin listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, themeMiddleware(http.DefaultServeMux)))
}

// --- API ---

func apiRedirects(w http.ResponseWriter, r *http.Request) {
	if cached, ok := runtimeCacheGetBytes(context.Background(), redirectsAPICacheKey); ok {
		w.Header().Set("Content-Type", "application/json")
		w.Write(cached)
		return
	}
	rows, err := db.Query(`
		SELECT id, type, COALESCE(address, ''), from_host, to_host, COALESCE(game_server_id, ''), COALESCE(port, 0), COALESCE(access_mode, 'whitelist'), enabled, created_at
		FROM redirects WHERE enabled = true ORDER BY id`)
	if err != nil {
		http.Error(w, "db error", 500)
		return
	}
	defer rows.Close()

	var list []Redirect
	for rows.Next() {
		var rd Redirect
		if err := rows.Scan(&rd.ID, &rd.Type, &rd.Address, &rd.FromHost, &rd.ToHost, &rd.GameServerID, &rd.Port, &rd.AccessMode, &rd.Enabled, &rd.CreatedAt); err != nil {
			continue
		}
		list = append(list, rd)
	}
	if list == nil {
		list = []Redirect{}
	}
	out, _ := json.Marshal(list)
	out = append(out, '\n')
	runtimeCacheSetBytes(context.Background(), redirectsAPICacheKey, out, 5*time.Minute)
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

func apiStats(w http.ResponseWriter, r *http.Request) {
	s := collectStats()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s)
}

func collectStats() Stats {
	var s Stats
	// Public and unauthenticated, 4 COUNT(*)s per hit: live numbers, so only
	// a 60s cache.
	if cached, ok := runtimeCacheGetBytes(context.Background(), "relay-admin:stats"); ok {
		if json.Unmarshal(cached, &s) == nil {
			return s
		}
		s = Stats{}
	}
	db.QueryRow(`SELECT COUNT(*) FROM nex_accounts`).Scan(&s.TotalPIDs)
	db.QueryRow(`SELECT COUNT(*) FROM relay_requests`).Scan(&s.TotalRequests)
	db.QueryRow(`SELECT COUNT(*) FROM relay_requests WHERE requested_at > NOW() - INTERVAL '24 hours'`).Scan(&s.Requests24h)
	db.QueryRow(`SELECT COUNT(*) FROM redirects WHERE enabled = true`).Scan(&s.ActiveRedirects)
	if blob, err := json.Marshal(s); err == nil {
		runtimeCacheSetBytes(context.Background(), "relay-admin:stats", blob, 60*time.Second)
	}
	return s
}

func recentRequests(limit int) []RecentRequest {
	rows, err := db.Query(`
		SELECT r.pid, COALESCE(p.pnid, ''), r.game_server_id, r.requested_at
		FROM relay_requests r
		LEFT JOIN pnid_cache p ON p.pid = r.pid
		ORDER BY r.requested_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []RecentRequest
	for rows.Next() {
		var rr RecentRequest
		rows.Scan(&rr.PID, &rr.PNID, &rr.GameServerID, &rr.RequestedAt)
		out = append(out, rr)
	}
	return out
}

func allRedirects() []Redirect {
	rows, err := db.Query(`
		SELECT id, type, COALESCE(address, ''), from_host, to_host, COALESCE(game_server_id, ''), COALESCE(port, 0), COALESCE(access_mode, 'whitelist'), enabled, created_at
		FROM redirects ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []Redirect
	for rows.Next() {
		var rd Redirect
		rows.Scan(&rd.ID, &rd.Type, &rd.Address, &rd.FromHost, &rd.ToHost, &rd.GameServerID, &rd.Port, &rd.AccessMode, &rd.Enabled, &rd.CreatedAt)
		list = append(list, rd)
	}
	if list == nil {
		list = []Redirect{}
	}
	return list
}

func allBans() []BannedUser {
	rows, err := db.Query(`
		SELECT b.pid, COALESCE(p.pnid, ''), COALESCE(b.reason, ''), b.created_at
		FROM banned_users b
		LEFT JOIN pnid_cache p ON p.pid = b.pid
		ORDER BY b.created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []BannedUser
	for rows.Next() {
		var b BannedUser
		rows.Scan(&b.PID, &b.PNID, &b.Reason, &b.CreatedAt)
		list = append(list, b)
	}
	if list == nil {
		list = []BannedUser{}
	}
	return list
}

func allAccessLevels() []AccessLevelEntry {
	rows, err := db.Query(`
		SELECT a.pid, COALESCE(p.pnid, ''), a.access_level, a.note, a.updated_at
		FROM account_access_levels a
		LEFT JOIN pnid_cache p ON p.pid = a.pid
		ORDER BY a.access_level DESC, a.updated_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []AccessLevelEntry
	for rows.Next() {
		var e AccessLevelEntry
		rows.Scan(&e.PID, &e.PNID, &e.AccessLevel, &e.Note, &e.UpdatedAt)
		list = append(list, e)
	}
	if list == nil {
		list = []AccessLevelEntry{}
	}
	return list
}

func onlineUsers() []OnlineUser {
	rows, err := db.Query(`
		SELECT s.pid, COALESCE(NULLIF(p.pnid,''), ''),
		       COALESCE(s.presence_title_id, 0),
		       COALESCE(s.presence_game_server_id, 0)
		FROM user_settings s
		LEFT JOIN pnid_cache p ON p.pid = s.pid
		WHERE s.is_online IS TRUE
		ORDER BY p.pnid`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []OnlineUser
	for rows.Next() {
		var u OnlineUser
		var gsid int64
		rows.Scan(&u.PID, &u.PNID, &u.TitleID, &gsid)
		if gsid != 0 {
			u.GameServerHex = fmt.Sprintf("%08X", uint64(gsid))
			u.GameName = gameServerTitles[u.GameServerHex]
		}
		list = append(list, u)
	}
	if list == nil {
		list = []OnlineUser{}
	}
	return list
}

// --- WSC dashboard ---

const wscStatusURL = "http://127.0.0.1:9015/status"

var wscSportNames = map[int64]string{
	0: "Baseball",
	1: "Tennis",
	2: "Golf",
	3: "Bowling",
	4: "Boxing",
}

type WSCPlayerRow struct {
	PID         int64
	PNID        string
	NATm        int64
	IP          string
	Port        string
	Region      string // "US"/"EU"/"JP", "" if unknown
	ConnectedAt int64  // unix seconds the connection was established, 0 if unknown
	Connection  string // the player's current gathering: "tunnel", "direct" or "" (in none / host alone)
	TunnelVia   string
	TunnelsLeft int64 // tunneled matches left in wsc-secure's rate-limit window
	TunnelLimit int64 // 0 = wsc-secure did not report a quota
	TunnelFree  time.Time
}

type WSCGatheringRow struct {
	GID         int64
	SportName   string
	Host        int64
	HostPNID    string
	PlayerCount int64
	MaxPlayers  int64
	Players     []WSCPlayerRow
	Open        bool
	InMatch     bool   // the host closed participation: the match is running
	Kind        string // "friend", "club" or "public" (wsc-secure's gatheringKind)
	ClubName    string // host's club, when wsc-secure knows its name
	Connection  string // "tunnel", "direct" or "" (host still alone)
	TunnelVia   string // tunnel host: "main" or a relay id
}

// wscKindLabel is how a session kind is shown on the dashboard and overlay.
func wscKindLabel(kind string) string {
	switch kind {
	case "friend":
		return "Friends"
	case "club":
		return "Club"
	default:
		return "Public"
	}
}

type WSCMatchRow struct {
	GID         int64
	SportName   string
	HostPNID    string
	Players     []string // PNIDs (or "PID:xxx" fallback)
	PlayerCount int64
	StartedAt   time.Time
	Connection  string // "tunnel", "direct" or "" (recorded before connection types existed)
	TunnelVia   string
}

// wscTunnelRegion is where a P2P tunnel runs, as a region label: the main is in Germany, a
// relay is named after its region ("us-1" -> "US").
func wscTunnelRegion(via string) string {
	if via == "" || via == "main" {
		return "EU"
	}
	if i := strings.IndexByte(via, '-'); i > 0 {
		return strings.ToUpper(via[:i])
	}
	return strings.ToUpper(via)
}

// --- MK8 dashboard ---
//
// mk8-secure's /status endpoint (nex/status_server.go) deliberately mirrors wsc-secure's
// shape (session/room/shame field names), so this reuses lookupPNIDs, formatHMS, and the
// shared tmplFuncs/localTimeScript/i18nScript straight from the WSC dashboard above. Left out
// for now, unlike WSC's: Mii name lookups, a match-history table (mk8-secure doesn't record
// one yet), a stream overlay, and i18n strings (plain English only - adding 25-language
// entries for a second dashboard wasn't worth doing in the same pass as building it).

const mk8StatusURL = "http://127.0.0.1:9016/status"

var mk8GameModeNames = map[int64]string{0: "VS Race", 1: "Battle"}
var mk8RegionNames = map[int64]string{0: "Worldwide", 1: "Japan", 2: "United States", 3: "Europe", 4: "Korea", 5: "China", 6: "Taiwan"}

type MK8PlayerRow struct {
	PID         int64
	PNID        string
	NATm        int64
	ConnectedAt int64
}

type MK8RoomRow struct {
	GID          int64
	Host         int64
	HostPNID     string
	GameModeName string
	RegionName   string
	PlayerCount  int64
	Players      []MK8PlayerRow
	Connection   string // "tunnel", "direct" or "" (host still alone)
	TunnelVia    string
}

type MK8ShameRow struct {
	PID          int64
	PNID         string
	BlockedUntil time.Time
	Reason       string
}

// MK8HistoryRow is a past room, archived by mk8-secure's RecordRoomHistory right before it
// would otherwise just be deleted as inactive - mirrors WSCMatchRow/the "Matches (last 24h)"
// section, except the archive trigger is "went inactive" rather than WSC's CloseParticipation
// (MK8 has no equivalent "the race really started" RMC signal to hook - see its own comment
// in mk8-secure/database/record_room_history.go).
type MK8HistoryRow struct {
	GID          int64
	HostPNID     string
	GameModeName string
	RegionName   string
	Players      []string // PNIDs (or "PID:xxx" fallback), mirrors WSCMatchRow.Players
	PlayerCount  int64
	EndedAt      time.Time
}

type MK8DashData struct {
	ServerUp bool
	Players  []MK8PlayerRow
	Rooms    []MK8RoomRow
	History  []MK8HistoryRow
	Shame    []MK8ShameRow
	Msg      string
}

func fetchMK8Status() MK8DashData {
	var data MK8DashData
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(mk8StatusURL)
	if err != nil {
		return data
	}
	defer resp.Body.Close()
	data.ServerUp = true

	var raw struct {
		Sessions []struct {
			PID         int64 `json:"pid"`
			NATm        int64 `json:"natm"`
			ConnectedAt int64 `json:"connected_at"`
		} `json:"sessions"`
		Rooms []struct {
			GID         int64   `json:"gid"`
			Host        int64   `json:"host"`
			GameMode    int64   `json:"game_mode"`
			Region      int64   `json:"region"`
			PlayerCount int64   `json:"player_count"`
			Players     []int64 `json:"players"`
			Closed      bool    `json:"closed"`
			Connection  string  `json:"connection"`
			TunnelVia   string  `json:"tunnel_via"`
		} `json:"rooms"`
		Shame []struct {
			PID          int64  `json:"pid"`
			BlockedUntil int64  `json:"blocked_until"`
			Reason       string `json:"reason"`
		} `json:"connection_hall_of_shame"`
		RoomHistory []struct {
			GID         int64   `json:"gid"`
			Host        int64   `json:"host"`
			GameMode    int64   `json:"game_mode"`
			Region      int64   `json:"region"`
			PlayerCount int64   `json:"player_count"`
			Players     []int64 `json:"players"`
			EndedAt     int64   `json:"ended_at"`
		} `json:"room_history"`
	}
	if json.NewDecoder(resp.Body).Decode(&raw) != nil {
		return data
	}

	pidSet := map[int64]struct{}{}
	for _, s := range raw.Sessions {
		pidSet[s.PID] = struct{}{}
	}
	for _, g := range raw.Rooms {
		pidSet[g.Host] = struct{}{}
		for _, p := range g.Players {
			pidSet[p] = struct{}{}
		}
	}
	for _, sh := range raw.Shame {
		pidSet[sh.PID] = struct{}{}
	}
	for _, h := range raw.RoomHistory {
		pidSet[h.Host] = struct{}{}
		for _, p := range h.Players {
			pidSet[p] = struct{}{}
		}
	}
	pids := make([]int64, 0, len(pidSet))
	for pid := range pidSet {
		pids = append(pids, pid)
	}
	pnids := lookupPNIDs(pids)

	for _, s := range raw.Sessions {
		data.Players = append(data.Players, MK8PlayerRow{PID: s.PID, PNID: pnids[s.PID], NATm: s.NATm, ConnectedAt: s.ConnectedAt})
	}
	for _, g := range raw.Rooms {
		if g.Closed {
			continue
		}
		row := MK8RoomRow{
			GID:          g.GID,
			Host:         g.Host,
			HostPNID:     pnids[g.Host],
			GameModeName: mk8GameModeNames[g.GameMode],
			RegionName:   mk8RegionNames[g.Region],
			PlayerCount:  g.PlayerCount,
			Connection:   g.Connection,
			TunnelVia:    g.TunnelVia,
		}
		if row.GameModeName == "" {
			row.GameModeName = fmt.Sprintf("Mode %d", g.GameMode)
		}
		if row.RegionName == "" {
			row.RegionName = fmt.Sprintf("Region %d", g.Region)
		}
		for _, p := range g.Players {
			row.Players = append(row.Players, MK8PlayerRow{PID: p, PNID: pnids[p]})
		}
		data.Rooms = append(data.Rooms, row)
	}
	for _, sh := range raw.Shame {
		data.Shame = append(data.Shame, MK8ShameRow{PID: sh.PID, PNID: pnids[sh.PID], BlockedUntil: time.Unix(sh.BlockedUntil, 0), Reason: sh.Reason})
	}
	for _, h := range raw.RoomHistory {
		row := MK8HistoryRow{
			GID:          h.GID,
			HostPNID:     pnids[h.Host],
			GameModeName: mk8GameModeNames[h.GameMode],
			RegionName:   mk8RegionNames[h.Region],
			PlayerCount:  h.PlayerCount,
			EndedAt:      time.Unix(h.EndedAt, 0),
		}
		if row.GameModeName == "" {
			row.GameModeName = fmt.Sprintf("Mode %d", h.GameMode)
		}
		if row.RegionName == "" {
			row.RegionName = fmt.Sprintf("Region %d", h.Region)
		}
		for _, p := range h.Players {
			if pnid := pnids[p]; pnid != "" {
				row.Players = append(row.Players, "@"+pnid)
			} else {
				row.Players = append(row.Players, fmt.Sprintf("PID:%d", p))
			}
		}
		data.History = append(data.History, row)
	}
	return data
}

var mk8Tmpl = template.Must(template.New("mk8").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>MK8 Dashboard — Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:1100px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
h2{font-size:1.1rem;margin-top:2rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:middle}
tr:last-child td{border-bottom:none}
.badge{display:inline-block;padding:.2rem .5rem;border-radius:4px;font-size:.75rem;font-weight:600}
.on{background:#dcfce7;color:#166534}.off{background:#fee2e2;color:#991b1b}
.tag{display:inline-block;padding:.15rem .4rem;border-radius:4px;font-size:.75rem;background:#e0e7ff;color:#3730a3}
.conn{display:inline-block;padding:.15rem .4rem;border-radius:4px;font-size:.75rem;background:#f4f4f5;color:#3f3f46}.conn.tunnel{background:#dbeafe;color:#1e40af}
.mono{font-family:monospace;font-size:.85rem}
.msg{background:#eff6ff;border:1px solid #bfdbfe;color:#1e40af;padding:.5rem .9rem;border-radius:6px;margin-bottom:1rem;font-size:.875rem}
button.clear{padding:.3rem .8rem;border:1px solid #d4d4d8;border-radius:4px;background:#f4f4f5;cursor:pointer;font-size:.8rem}
</style>
</head>
<body data-i18n-page-title="mk8.title">
<p><a href="/" data-i18n="common.back">← Back</a></p>
<h1 data-i18n="mk8.h1">Mario Kart 8 Dashboard</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}

<div style="display:flex;align-items:center;gap:.6rem;margin-bottom:1.5rem;font-size:.9rem">
  <span class="badge {{if .ServerUp}}on{{else}}off{{end}}">{{if .ServerUp}}<span data-i18n="wsc.up">Server online</span>{{else}}<span data-i18n="wsc.down">Server unreachable</span>{{end}}</span>
  {{if .ServerUp}}<span style="color:#666"><span data-i18n="wsc.connected" data-i18n-args='{"n":{{len .Players}}}'>{{len .Players}} connected</span>{{if .Rooms}}{{if gt (len .Rooms) 1}}<span data-i18n="mk8.rooms" data-i18n-args='{"n":{{len .Rooms}}}'>, {{len .Rooms}} rooms</span>{{else}}<span data-i18n="mk8.room1">, 1 room</span>{{end}}{{end}}</span>{{end}}
  <form method="post" action="/mk8-public/clear-inactive" style="margin:0"><button type="submit" class="clear" data-i18n="mk8.clear_inactive">Clear inactive rooms</button></form>
  <span style="margin-left:auto;font-size:.8rem;color:#aaa" id="refresh-label" data-i18n="my.refresh" data-i18n-args='{"n":15}'>refreshes in 15s</span>
</div>

<h2><span data-i18n="wsc.players">Connected Players</span>{{if .Players}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Players}}</span>{{end}}</h2>
{{if .Players}}
<table>
<tr><th>PNID</th><th>PID</th><th data-i18n="wsc.connected_for">Connected</th><th>NAT</th></tr>
{{range .Players}}
<tr>
  <td>{{if .PNID}}<strong>@{{.PNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono">{{.PID}}</td>
  <td class="mono"><span class="conn-time"{{if .ConnectedAt}} data-since="{{.ConnectedAt}}"{{end}}>{{connectedFor .ConnectedAt}}</span></td>
  <td>{{if eq .NATm 1}}<span class="badge on" data-i18n="nat.open">Open</span>{{else if eq .NATm 2}}<span class="badge" style="background:#fef9c3;color:#854d0e" data-i18n="nat.moderate">Moderate</span>{{else if eq .NATm 3}}<span class="badge off" data-i18n="nat.strict">Strict</span>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="wsc.no_players">No players connected.</p>
{{end}}

<h2><span data-i18n="mk8.rooms_h">Active Rooms</span>{{if .Rooms}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Rooms}}</span>{{end}}</h2>
{{if .Rooms}}
<table>
<tr><th>GID</th><th data-i18n="mk8.mode">Mode</th><th data-i18n="wsc.region">Region</th><th data-i18n="wsc.host">Host</th><th data-i18n="wsc.col_players">Players</th><th data-i18n="mk8.count">Count</th><th data-i18n="wsc.connection">Connection</th></tr>
{{range .Rooms}}
<tr>
  <td class="mono">{{.GID}}</td>
  <td><span class="tag">{{.GameModeName}}</span></td>
  <td>{{.RegionName}}</td>
  <td>{{if .HostPNID}}<strong>@{{.HostPNID}}</strong>{{else}}<span class="mono">{{.Host}}</span>{{end}}</td>
  <td>{{range .Players}}{{if .PNID}}@{{.PNID}}{{else}}<span class="mono">{{.PID}}</span>{{end}} {{end}}</td>
  <td class="mono">{{.PlayerCount}}</td>
  <td>{{if eq .Connection "tunnel"}}<span class="conn tunnel"><span data-i18n="conn.tunnel">Tunnel</span> · {{wscTunnelRegion .TunnelVia}}</span>{{else if eq .Connection "direct"}}<span class="conn" data-i18n="conn.direct">Direct</span>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="mk8.no_rooms">No active rooms.</p>
{{end}}

<h2><span data-i18n="mk8.history">Room History (last 24h)</span>{{if .History}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .History}}</span>{{end}}</h2>
{{if .History}}
<table>
<tr><th data-i18n="stats.time">Time</th><th data-i18n="mk8.mode">Mode</th><th data-i18n="wsc.region">Region</th><th data-i18n="wsc.host">Host</th><th data-i18n="wsc.col_players">Players</th></tr>
{{range .History}}
<tr>
  <td class="mono" style="white-space:nowrap">{{localTime .EndedAt "match"}}</td>
  <td><span class="tag">{{.GameModeName}}</span></td>
  <td>{{.RegionName}}</td>
  <td>{{if .HostPNID}}<strong>@{{.HostPNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td>{{range .Players}}{{.}} {{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="mk8.no_history">No rooms recorded yet.</p>
{{end}}

<h2><span data-i18n="wsc.shame">Connection Hall of Shame</span>{{if .Shame}} <span style="background:#fee2e2;color:#991b1b;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Shame}}</span>{{end}}</h2>
{{if .Shame}}
<p style="color:#aaa;font-size:.85rem;margin-top:0" data-i18n="wsc.shame_desc">Players temporarily excluded from matchmaking after a failed match setup.</p>
<table>
<tr><th>PNID</th><th>PID</th><th data-i18n="wsc.shame_reason">Reason</th><th data-i18n="wsc.blocked_until">Blocked Until</th></tr>
{{range .Shame}}
<tr>
  <td>{{if .PNID}}<strong>@{{.PNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono">{{.PID}}</td>
  <td>{{.Reason}}</td>
  <td class="mono" style="white-space:nowrap">{{localTime .BlockedUntil "datetime-sec"}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="wsc.no_shame">Nobody currently in the penalty box.</p>
{{end}}

<script>
var countdown = 15;
function tick() {
  countdown--;
  if (countdown <= 0) { location.reload(); return; }
  document.getElementById('refresh-label').textContent = I18N.fill(I18N.t('my.refresh', 'refreshes in {n}s'), {n: countdown});
}
setInterval(tick, 1000);
// Keep the per-player connection timers running between the 15s reloads.
function pad2(n) { return (n < 10 ? '0' : '') + n; }
function tickConn() {
  var now = Math.floor(Date.now() / 1000);
  document.querySelectorAll('.conn-time[data-since]').forEach(function(el) {
    var s = Math.max(0, now - parseInt(el.getAttribute('data-since'), 10));
    el.textContent = pad2(Math.floor(s / 3600)) + ':' + pad2(Math.floor((s % 3600) / 60)) + ':' + pad2(s % 60);
  });
}
setInterval(tickConn, 1000);
</script>
` + localTimeScript + `
</body>
</html>`))

func adminMK8(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mk8-public/" {
		http.NotFound(w, r)
		return
	}
	data := fetchMK8Status()
	data.Msg = r.URL.Query().Get("msg")
	w.Header().Set("Content-Type", "text/html")
	mk8Tmpl.Execute(w, data)
}

// adminMK8ClearInactive forwards to mk8-secure's /status/clear-inactive-rooms (a room whose
// host has disconnected, has no players left, or is simply old - see roomInactive in
// nex/status_server.go) and redirects back to the dashboard with a result message. On the
// public page by request (2026-11-09) - same exposure level as the rest of /mk8-public/.
func adminMK8ClearInactive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/mk8-public/", http.StatusSeeOther)
		return
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(mk8StatusURL+"/clear-inactive-rooms", "application/json", nil)
	if err != nil {
		http.Redirect(w, r, "/mk8-public/?msg="+url.QueryEscape("mk8-secure unreachable"), http.StatusSeeOther)
		return
	}
	defer resp.Body.Close()
	var result struct {
		Count int `json:"count"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	http.Redirect(w, r, fmt.Sprintf("/mk8-public/?msg=Cleared+%d+inactive+room(s)", result.Count), http.StatusSeeOther)
}

func apiMK8Players(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(fetchMK8Status())
}

type WSCShameRow struct {
	PID          int64
	PNID         string
	BlockedUntil time.Time
	Reason       string
}

type WSCDashData struct {
	ServerUp   bool
	Players    []WSCPlayerRow
	Gatherings []WSCGatheringRow
	Matches    []WSCMatchRow
	Shame      []WSCShameRow
}

func lookupPNIDs(pids []int64) map[int64]string {
	if len(pids) == 0 {
		return map[int64]string{}
	}
	placeholders := make([]string, len(pids))
	args := make([]interface{}, len(pids))
	for i, pid := range pids {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = pid
	}
	query := fmt.Sprintf(`SELECT pid, pnid FROM pnid_cache WHERE pid IN (%s)`,
		strings.Join(placeholders, ","))
	rows, err := db.Query(query, args...)
	result := map[int64]string{}
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var pnid string
		rows.Scan(&pid, &pnid)
		result[pid] = pnid
	}
	return result
}

func fetchWSCStatus() WSCDashData {
	var data WSCDashData
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(wscStatusURL)
	if err != nil {
		return data
	}
	defer resp.Body.Close()
	data.ServerUp = true

	var raw struct {
		Sessions []struct {
			PID         int64  `json:"pid"`
			NATm        int64  `json:"natm"`
			IP          string `json:"ip"`
			Port        string `json:"port"`
			Region      string `json:"region"`
			ConnectedAt int64  `json:"connected_at"`
			TunnelsLeft int64  `json:"tunnels_left"`
			TunnelLimit int64  `json:"tunnel_limit"`
			TunnelFree  int64  `json:"tunnel_free_at"`
		} `json:"sessions"`
		Gatherings []struct {
			GID         int64   `json:"gid"`
			Host        int64   `json:"host"`
			SportType   int64   `json:"sport_type"`
			MaxPlayers  int64   `json:"max_players"`
			PlayerCount int64   `json:"player_count"`
			Players     []int64 `json:"players"`
			Open        bool    `json:"open"`
			InMatch     bool    `json:"in_match"`
			Kind        string  `json:"kind"`
			ClubName    string  `json:"club_name"`
			Connection  string  `json:"connection"`
			TunnelVia   string  `json:"tunnel_via"`
		} `json:"gatherings"`
		Matches []struct {
			GID         int64   `json:"gid"`
			Host        int64   `json:"host"`
			SportType   int64   `json:"sport_type"`
			Players     []int64 `json:"players"`
			PlayerCount int64   `json:"player_count"`
			StartedAt   int64   `json:"started_at"`
			Connection  string  `json:"connection"`
			TunnelVia   string  `json:"tunnel_via"`
		} `json:"matches"`
		HallOfShame []struct {
			PID          int64  `json:"pid"`
			BlockedUntil int64  `json:"blocked_until"`
			Reason       string `json:"reason"`
		} `json:"connection_hall_of_shame"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return data
	}

	// Collect all PIDs for batch PNID lookup.
	pidSet := map[int64]struct{}{}
	for _, s := range raw.Sessions {
		pidSet[s.PID] = struct{}{}
	}
	for _, g := range raw.Gatherings {
		pidSet[g.Host] = struct{}{}
		for _, p := range g.Players {
			pidSet[p] = struct{}{}
		}
	}
	for _, m := range raw.Matches {
		pidSet[m.Host] = struct{}{}
		for _, p := range m.Players {
			pidSet[p] = struct{}{}
		}
	}
	for _, n := range raw.HallOfShame {
		pidSet[n.PID] = struct{}{}
	}
	pids := make([]int64, 0, len(pidSet))
	for pid := range pidSet {
		pids = append(pids, pid)
	}
	pnids := lookupPNIDs(pids)

	// Each player's live connection is that of the gathering they are in right now.
	type liveConn struct{ conn, via string }
	playerConn := map[int64]liveConn{}
	for _, g := range raw.Gatherings {
		for _, p := range g.Players {
			playerConn[p] = liveConn{g.Connection, g.TunnelVia}
		}
	}
	for _, s := range raw.Sessions {
		var free time.Time
		if s.TunnelFree > 0 {
			free = time.Unix(s.TunnelFree, 0)
		}
		data.Players = append(data.Players, WSCPlayerRow{
			TunnelsLeft: s.TunnelsLeft,
			TunnelLimit: s.TunnelLimit,
			TunnelFree:  free,
			PID:         s.PID,
			PNID:        pnids[s.PID],
			NATm:        s.NATm,
			IP:          s.IP,
			Port:        s.Port,
			Region:      s.Region,
			ConnectedAt: s.ConnectedAt,
			Connection:  playerConn[s.PID].conn,
			TunnelVia:   playerConn[s.PID].via,
		})
	}

	for _, g := range raw.Gatherings {
		sport := wscSportNames[g.SportType]
		if sport == "" {
			sport = fmt.Sprintf("Sport %d", g.SportType)
		}
		row := WSCGatheringRow{
			GID:         g.GID,
			SportName:   sport,
			Host:        g.Host,
			HostPNID:    pnids[g.Host],
			PlayerCount: g.PlayerCount,
			MaxPlayers:  g.MaxPlayers,
			Open:        g.Open,
			InMatch:     g.InMatch,
			Kind:        g.Kind,
			ClubName:    g.ClubName,
			Connection:  g.Connection,
			TunnelVia:   g.TunnelVia,
		}
		for _, pid := range g.Players {
			row.Players = append(row.Players, WSCPlayerRow{
				PID:  pid,
				PNID: pnids[pid],
			})
		}
		data.Gatherings = append(data.Gatherings, row)
	}

	for _, m := range raw.Matches {
		sport := wscSportNames[m.SportType]
		if sport == "" {
			sport = fmt.Sprintf("Sport %d", m.SportType)
		}
		row := WSCMatchRow{
			GID:         m.GID,
			SportName:   sport,
			HostPNID:    pnids[m.Host],
			PlayerCount: m.PlayerCount,
			StartedAt:   time.Unix(m.StartedAt, 0),
			Connection:  m.Connection,
			TunnelVia:   m.TunnelVia,
		}
		for _, pid := range m.Players {
			if pnid := pnids[pid]; pnid != "" {
				row.Players = append(row.Players, "@"+pnid)
			} else {
				row.Players = append(row.Players, fmt.Sprintf("PID:%d", pid))
			}
		}
		data.Matches = append(data.Matches, row)
	}

	for _, n := range raw.HallOfShame {
		data.Shame = append(data.Shame, WSCShameRow{
			PID:          n.PID,
			PNID:         pnids[n.PID],
			BlockedUntil: time.Unix(n.BlockedUntil, 0),
			Reason:       n.Reason,
		})
	}
	return data
}

var wscTmpl = template.Must(template.New("wsc").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>WSC Dashboard — Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:1100px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
h2{font-size:1.1rem;margin-top:2rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:middle}
tr:last-child td{border-bottom:none}
.badge{display:inline-block;padding:.2rem .5rem;border-radius:4px;font-size:.75rem;font-weight:600}
.on{background:#dcfce7;color:#166534}.off{background:#fee2e2;color:#991b1b}.badge.match{background:#dbeafe;color:#1e40af}
.tag{display:inline-block;padding:.15rem .4rem;border-radius:4px;font-size:.75rem;background:#e0e7ff;color:#3730a3}
.conn{display:inline-block;padding:.15rem .4rem;border-radius:4px;font-size:.75rem;background:#f4f4f5;color:#3f3f46}.conn.tunnel{background:#dbeafe;color:#1e40af}
.kind{display:inline-block;padding:.15rem .4rem;border-radius:4px;font-size:.75rem;background:#f4f4f5;color:#3f3f46}.kind.friend{background:#f3e8ff;color:#6b21a8}.kind.club{background:#fef3c7;color:#92400e}
.mono{font-family:monospace;font-size:.85rem}
</style>
</head>
<body data-i18n-page-title="wsc.title">
<p><a href="/" data-i18n="common.back">← Back</a></p>
<h1 data-i18n="wsc.h1">Wii Sports Club Dashboard</h1>
<p style="margin-bottom:1.5rem">
  <a href="/wsc-public/nat/" data-i18n="wsc.nat_guide">NAT type guide</a> &nbsp;|&nbsp;
  <a href="/wsc-public/overlay" target="_blank" data-i18n="wsc.overlay">Stream overlay</a>
</p>

<div style="display:flex;align-items:center;gap:.6rem;margin-bottom:1.5rem;font-size:.9rem">
  <span class="badge {{if .ServerUp}}on{{else}}off{{end}}">{{if .ServerUp}}<span data-i18n="wsc.up">Server online</span>{{else}}<span data-i18n="wsc.down">Server unreachable</span>{{end}}</span>
  {{if .ServerUp}}<span style="color:#666"><span data-i18n="wsc.connected" data-i18n-args='{"n":{{len .Players}}}'>{{len .Players}} connected</span>{{if .Gatherings}}{{if gt (len .Gatherings) 1}}<span data-i18n="wsc.gatherings" data-i18n-args='{"n":{{len .Gatherings}}}'>, {{len .Gatherings}} gatherings</span>{{else}}<span data-i18n="wsc.gathering1">, 1 gathering</span>{{end}}{{end}}</span>{{end}}
  <span style="margin-left:auto;font-size:.8rem;color:#aaa" id="refresh-label" data-i18n="my.refresh" data-i18n-args='{"n":15}'>refreshes in 15s</span>
</div>

<h2><span data-i18n="wsc.players">Connected Players</span>{{if .Players}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Players}}</span>{{end}}</h2>
{{if .Players}}
<table>
<tr><th>PNID</th><th>PID</th><th data-i18n="wsc.region">Region</th><th data-i18n="wsc.connected_for">Connected</th><th>NAT</th><th data-i18n="wsc.connection">Connection</th><th data-i18n="wsc.tunnel_quota">Tunnel quota</th></tr>
{{range .Players}}
<tr>
  <td>{{if .PNID}}<strong>@{{.PNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono">{{.PID}}</td>
  <td>{{if .Region}}<span class="badge" style="background:#e0e7ff;color:#3730a3">{{.Region}}</span>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono"><span class="conn-time"{{if .ConnectedAt}} data-since="{{.ConnectedAt}}"{{end}}>{{connectedFor .ConnectedAt}}</span></td>
  <td>{{if eq .NATm 1}}<span class="badge on" data-i18n="nat.open">Open</span>{{else if eq .NATm 2}}<span class="badge" style="background:#fef9c3;color:#854d0e" data-i18n="nat.moderate">Moderate</span>{{else if eq .NATm 3}}<span class="badge off" data-i18n="nat.strict">Strict</span>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td>{{if eq .Connection "tunnel"}}<span class="conn tunnel"><span data-i18n="conn.tunnel">Tunnel</span> · {{wscTunnelRegion .TunnelVia}}</span>{{else if eq .Connection "direct"}}<span class="conn" data-i18n="conn.direct">Direct</span>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono" style="white-space:nowrap">{{if .TunnelLimit}}<span{{if eq .TunnelsLeft 0}} style="color:#991b1b;font-weight:700"{{end}}>{{.TunnelsLeft}}/{{.TunnelLimit}}</span>{{if not .TunnelFree.IsZero}} <span style="color:#888">· +1 {{localTime .TunnelFree "match"}}</span>{{end}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="wsc.no_players">No players connected.</p>
{{end}}

<h2><span data-i18n="wsc.gatherings_h">Active Gatherings</span>{{if .Gatherings}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Gatherings}}</span>{{end}}</h2>
{{if .Gatherings}}
<table>
<tr><th>GID</th><th data-i18n="wsc.sport">Sport</th><th data-i18n="wsc.type">Type</th><th data-i18n="wsc.host">Host</th><th data-i18n="wsc.col_players">Players</th><th data-i18n="wsc.capacity">Capacity</th><th data-i18n="wsc.col_open">Open</th><th data-i18n="wsc.connection">Connection</th></tr>
{{range .Gatherings}}
<tr>
  <td class="mono">{{.GID}}</td>
  <td><span class="tag" data-i18n="{{sportKey .SportName}}">{{.SportName}}</span></td>
  <td><span class="kind {{.Kind}}" data-i18n="kind.{{.Kind}}">{{wscKindLabel .Kind}}</span>{{if .ClubName}}<br><span style="color:#666;font-size:.8rem">{{.ClubName}}</span>{{end}}</td>
  <td>{{if .HostPNID}}<strong>@{{.HostPNID}}</strong>{{else}}<span class="mono">{{.Host}}</span>{{end}}</td>
  <td>
    {{range .Players}}{{if .PNID}}@{{.PNID}}{{else}}<span class="mono">{{.PID}}</span>{{end}} {{end}}
  </td>
  <td class="mono">{{.PlayerCount}}/{{.MaxPlayers}}</td>
  <td>{{if .InMatch}}<span class="badge match" data-i18n="wsc.in_match">in match</span>{{else if .Open}}<span class="badge on" data-i18n="wsc.open">open</span>{{else}}<span class="badge off" data-i18n="wsc.full">full</span>{{end}}</td>
  <td>{{if eq .Connection "tunnel"}}<span class="conn tunnel"><span data-i18n="conn.tunnel">Tunnel</span> · {{wscTunnelRegion .TunnelVia}}</span>{{else if eq .Connection "direct"}}<span class="conn" data-i18n="conn.direct">Direct</span>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="wsc.no_gatherings">No active gatherings.</p>
{{end}}

<h2><span data-i18n="wsc.matches">Matches (last 24 h)</span>{{if .Matches}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Matches}}</span>{{end}}</h2>
{{if .Matches}}
<table>
<tr><th data-i18n="stats.time">Time</th><th data-i18n="wsc.sport">Sport</th><th data-i18n="wsc.host">Host</th><th data-i18n="wsc.col_players">Players</th></tr>
{{range .Matches}}
<tr>
  <td class="mono" style="white-space:nowrap">{{localTime .StartedAt "match"}}</td>
  <td><span class="tag" data-i18n="{{sportKey .SportName}}">{{.SportName}}</span></td>
  <td>{{if .HostPNID}}<strong>@{{.HostPNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td>{{range .Players}}{{.}} {{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="wsc.no_matches">No matches recorded yet.</p>
{{end}}

<h2><span data-i18n="wsc.shame">Connection Hall of Shame</span>{{if .Shame}} <span style="background:#fee2e2;color:#991b1b;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .Shame}}</span>{{end}}</h2>
{{if .Shame}}
<p style="color:#aaa;font-size:.85rem;margin-top:0" data-i18n="wsc.shame_desc">Players temporarily excluded from matchmaking after a failed match setup.</p>
<table>
<tr><th>PNID</th><th>PID</th><th data-i18n="wsc.shame_reason">Reason</th><th data-i18n="wsc.blocked_until">Blocked Until</th></tr>
{{range .Shame}}
<tr>
  <td>{{if .PNID}}<strong>@{{.PNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono">{{.PID}}</td>
  <td>{{.Reason}}</td>
  <td class="mono" style="white-space:nowrap">{{localTime .BlockedUntil "datetime-sec"}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0" data-i18n="wsc.no_shame">Nobody currently in the penalty box.</p>
{{end}}

<script>
var countdown = 15;
function tick() {
  countdown--;
  if (countdown <= 0) { location.reload(); return; }
  document.getElementById('refresh-label').textContent = I18N.fill(I18N.t('my.refresh', 'refreshes in {n}s'), {n: countdown});
}
setInterval(tick, 1000);
// Keep the per-player connection timers running between the 15s reloads.
function pad2(n) { return (n < 10 ? '0' : '') + n; }
function tickConn() {
  var now = Math.floor(Date.now() / 1000);
  document.querySelectorAll('.conn-time[data-since]').forEach(function(el) {
    var s = Math.max(0, now - parseInt(el.getAttribute('data-since'), 10));
    el.textContent = pad2(Math.floor(s / 3600)) + ':' + pad2(Math.floor((s % 3600) / 60)) + ':' + pad2(s % 60);
  });
}
setInterval(tickConn, 1000);
</script>
` + localTimeScript + `
</body>
</html>`))

var wscNATTmpl = template.Must(template.New("wsc-nat").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>NAT Types — Wii Sports Club</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:780px;margin:2rem auto;padding:0 1rem;color:#222;line-height:1.6}
h1{font-size:1.4rem;margin-bottom:.25rem}
h2{font-size:1.05rem;margin-top:2rem;margin-bottom:.5rem}
a{color:#2563eb}
p{margin:.5rem 0 1rem}
.cards{display:flex;gap:1rem;flex-wrap:wrap;margin-bottom:2rem}
.card{flex:1;min-width:180px;border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem}
.card h3{font-size:.95rem;margin:0 0 .4rem}
.card p{font-size:.875rem;color:#555;margin:0}
.badge{display:inline-block;padding:.2rem .55rem;border-radius:4px;font-size:.8rem;font-weight:600;margin-bottom:.5rem}
.open{background:#dcfce7;color:#166534}
.mod{background:#fef9c3;color:#854d0e}
.strict{background:#fee2e2;color:#991b1b}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:center;padding:.5rem .75rem;border:1px solid #e4e4e7;background:#f8fafc;font-weight:600;color:#444}
td{text-align:center;padding:.5rem .75rem;border:1px solid #e4e4e7}
td:first-child{text-align:left;font-weight:600}
.yes{color:#166534;font-weight:700}
.no{color:#991b1b;font-weight:700}
.maybe{color:#854d0e;font-weight:700}
.tip{background:#eff6ff;border:1px solid #bfdbfe;border-radius:6px;padding:.75rem 1rem;font-size:.875rem;color:#1e40af;margin-bottom:1rem}
</style>
</head>
<body data-i18n-page-title="nat.title">
<p><a href="/wsc-public/" data-i18n="nat.back">← WSC Dashboard</a></p>
<h1 data-i18n="nat.h1">NAT Types — Wii Sports Club</h1>
<p data-i18n="nat.intro">NAT (Network Address Translation) determines whether two players can establish a direct peer-to-peer connection for online play. The server matches players based on their NAT type to avoid failed connections.</p>

<h2 data-i18n="nat.yours">Your NAT Type</h2>
<div class="cards">
  <div class="card">
    <span class="badge open" data-i18n="nat.open">Open</span>
    <h3 data-i18n="nat.t1">NAT Type 1 — Open</h3>
    <p data-i18n="nat.t1_desc">Your router forwards traffic freely. You can connect with anyone. Best experience for online play.</p>
  </div>
  <div class="card">
    <span class="badge mod" data-i18n="nat.moderate">Moderate</span>
    <h3 data-i18n="nat.t2">NAT Type 2 — Moderate</h3>
    <p data-i18n="nat.t2_desc">Your router filters by IP address. You can connect with Open and Moderate players. Works well for most matches.</p>
  </div>
  <div class="card">
    <span class="badge strict" data-i18n="nat.strict">Strict</span>
    <h3 data-i18n="nat.t3">NAT Type 3 — Strict</h3>
    <p data-i18n="nat.t3_desc">Your router uses symmetric NAT. Port numbers change with each connection, making hole-punching unreliable. You can only be matched with other Strict players, and even then the connection may fail.</p>
  </div>
</div>

<h2 data-i18n="nat.table">Compatibility Table</h2>
<table>
<tr>
  <th></th>
  <th><span class="badge open" data-i18n="nat.open">Open</span></th>
  <th><span class="badge mod" data-i18n="nat.moderate">Moderate</span></th>
  <th><span class="badge strict" data-i18n="nat.strict">Strict</span></th>
</tr>
<tr>
  <td><span class="badge open" data-i18n="nat.open">Open</span></td>
  <td class="yes" data-i18n="nat.works">✓ Works</td>
  <td class="yes" data-i18n="nat.works">✓ Works</td>
  <td class="no" data-i18n="nat.blocked">✗ Blocked</td>
</tr>
<tr>
  <td><span class="badge mod" data-i18n="nat.moderate">Moderate</span></td>
  <td class="yes" data-i18n="nat.works">✓ Works</td>
  <td class="yes" data-i18n="nat.works">✓ Works</td>
  <td class="no" data-i18n="nat.blocked">✗ Blocked</td>
</tr>
<tr>
  <td><span class="badge strict" data-i18n="nat.strict">Strict</span></td>
  <td class="no" data-i18n="nat.blocked">✗ Blocked</td>
  <td class="no" data-i18n="nat.blocked">✗ Blocked</td>
  <td class="maybe" data-i18n="nat.may_fail">~ May fail</td>
</tr>
</table>
<p style="font-size:.85rem;color:#666;margin-top:-.5rem" data-i18n="nat.strict_note">Strict↔Strict matches are allowed by the server but peer-to-peer connection may still fail depending on each player's router configuration.</p>

<h2 data-i18n="nat.improve">How to Improve Your NAT Type</h2>
<div class="tip" data-i18n="nat.tip">Enable UPnP on your router, or set up a port forward for UDP port 60015 pointed at your Wii U's local IP address. This typically changes a Strict NAT to Moderate or Open.</div>
<p data-i18n="nat.steps">Steps vary by router model — search for "<em>your router model</em> UPnP" or "<em>your router model</em> port forwarding" for instructions.</p>
</body>
</html>`))

func lookupMiiNames(pids []int64) map[int64]string {
	if len(pids) == 0 {
		return map[int64]string{}
	}
	placeholders := make([]string, len(pids))
	args := make([]interface{}, len(pids))
	for i, pid := range pids {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = pid
	}
	query := fmt.Sprintf(`SELECT pid, mii_name FROM mii_names WHERE pid IN (%s)`,
		strings.Join(placeholders, ","))
	rows, err := db.Query(query, args...)
	result := map[int64]string{}
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var name string
		rows.Scan(&pid, &name)
		result[pid] = name
	}
	return result
}

func apiWSCPlayers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	data := fetchWSCStatus()

	// Collect all PIDs for Mii name lookup
	pidSet := map[int64]struct{}{}
	for _, p := range data.Players {
		pidSet[p.PID] = struct{}{}
	}
	for _, g := range data.Gatherings {
		for _, p := range g.Players {
			pidSet[p.PID] = struct{}{}
		}
	}
	for _, n := range data.Shame {
		pidSet[n.PID] = struct{}{}
	}
	pids := make([]int64, 0, len(pidSet))
	for pid := range pidSet {
		pids = append(pids, pid)
	}
	miiNames := lookupMiiNames(pids)

	type PlayerJSON struct {
		PID          int64  `json:"pid"`
		PNID         string `json:"pnid"`
		MiiName      string `json:"mii_name,omitempty"`
		Region       string `json:"region,omitempty"`
		ConnectedAt  int64  `json:"connected_at,omitempty"`  // unix seconds
		ConnectedFor string `json:"connected_for,omitempty"` // hh:mm:ss
	}
	type GatheringJSON struct {
		GID         int64        `json:"gid"`
		SportName   string       `json:"sport_name"`
		HostPNID    string       `json:"host_pnid"`
		PlayerCount int64        `json:"player_count"`
		MaxPlayers  int64        `json:"max_players"`
		Open        bool         `json:"open"`
		InMatch     bool         `json:"in_match"`
		Kind        string       `json:"kind"`
		KindLabel   string       `json:"kind_label"`
		ClubName    string       `json:"club_name,omitempty"`
		Players     []PlayerJSON `json:"players"`
	}
	type ShameJSON struct {
		PID          int64  `json:"pid"`
		PNID         string `json:"pnid"`
		MiiName      string `json:"mii_name,omitempty"`
		BlockedUntil int64  `json:"blocked_until"` // unix seconds
		Reason       string `json:"reason"`
	}
	type ResponseJSON struct {
		ServerUp   bool            `json:"server_up"`
		Players    []PlayerJSON    `json:"players"`
		Gatherings []GatheringJSON `json:"gatherings"`
		Shame      []ShameJSON     `json:"connection_hall_of_shame"`
	}

	resp := ResponseJSON{ServerUp: data.ServerUp}
	for _, p := range data.Players {
		pj := PlayerJSON{
			PID:         p.PID,
			PNID:        p.PNID,
			MiiName:     miiNames[p.PID],
			Region:      p.Region,
			ConnectedAt: p.ConnectedAt,
		}
		if p.ConnectedAt > 0 {
			pj.ConnectedFor = formatHMS(time.Since(time.Unix(p.ConnectedAt, 0)))
		}
		resp.Players = append(resp.Players, pj)
	}
	for _, g := range data.Gatherings {
		gj := GatheringJSON{
			GID:         g.GID,
			SportName:   g.SportName,
			HostPNID:    g.HostPNID,
			PlayerCount: g.PlayerCount,
			MaxPlayers:  g.MaxPlayers,
			Open:        g.Open,
			InMatch:     g.InMatch,
			Kind:        g.Kind,
			KindLabel:   wscKindLabel(g.Kind),
			ClubName:    g.ClubName,
		}
		for _, p := range g.Players {
			gj.Players = append(gj.Players, PlayerJSON{
				PID:     p.PID,
				PNID:    p.PNID,
				MiiName: miiNames[p.PID],
			})
		}
		resp.Gatherings = append(resp.Gatherings, gj)
	}
	for _, n := range data.Shame {
		resp.Shame = append(resp.Shame, ShameJSON{
			PID:          n.PID,
			PNID:         n.PNID,
			MiiName:      miiNames[n.PID],
			BlockedUntil: n.BlockedUntil.Unix(),
			Reason:       n.Reason,
		})
	}
	json.NewEncoder(w).Encode(resp)
}

const wscOverlayHTML = `<!DOCTYPE html>
<html>
<head>
` + i18nScript + `
<meta charset="utf-8">
<meta name="rvt-theme" content="off">
<title>WSC Overlay</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{background:transparent;font-family:'Segoe UI',Arial,sans-serif;padding:14px}
#overlay{display:inline-block;min-width:200px}
.card{background:rgba(0,0,0,0.72);border-radius:10px;padding:10px 14px;color:#fff;backdrop-filter:blur(4px)}
.sport{font-size:12px;font-weight:bold;letter-spacing:.5px;color:#7ecfff;margin-bottom:8px;display:flex;align-items:center;gap:6px}
.badge{font-size:10px;border-radius:3px;padding:1px 6px;font-weight:normal}
.open{background:#4caf50}.full{background:#fb8c00}.match{background:#e53935}
.kind{background:rgba(255,255,255,.18)}.kind.friend{background:#8e44ad}.kind.club{background:#f39c12}
.player{display:flex;align-items:center;gap:8px;padding:4px 0;border-bottom:1px solid rgba(255,255,255,.08)}
.player:last-child{border-bottom:none}
.mii{width:36px;height:36px;border-radius:50%;background:rgba(255,255,255,.12);flex-shrink:0;overflow:hidden}
.mii img{width:100%;height:100%}
.name{font-size:14px;font-weight:bold;line-height:1.2}
.you{color:#7ecfff}
.pnid{font-size:11px;color:rgba(255,255,255,.55)}
.offline{color:rgba(255,255,255,.5);font-size:13px;padding:4px 0}
.setup{background:rgba(0,0,0,.8);border-radius:10px;padding:16px;color:#fff;max-width:340px;font-size:13px;line-height:1.6}
.setup h2{font-size:15px;margin-bottom:8px;color:#7ecfff}
.setup code{background:rgba(255,255,255,.15);border-radius:4px;padding:2px 6px;font-family:monospace;font-size:12px;word-break:break-all}
.setup p{margin-top:8px}
#log{display:block;width:fit-content;min-width:200px;max-width:340px;margin-top:8px;transition:opacity .6s}
#log.hide{opacity:0}
#log:empty{display:none}
.ev{display:flex;gap:8px;font-size:12px;line-height:1.5}
.ev .t{color:rgba(255,255,255,.45);font-variant-numeric:tabular-nums}
</style>
</head>
<body data-no-lang-select>
<div id="overlay"></div>
<div id="log" class="card"></div>
<script>
var params=new URLSearchParams(location.search);
var PNID=(params.get('pnid')||'').trim();

if(!PNID){
  I18N.ready(function(){
    document.getElementById('overlay').innerHTML='<div class="setup"><h2>'+I18N.t('ov.h2','WSC Stream Overlay')+'</h2><p>'+I18N.t('ov.add_pnid','Add your PNID to the URL to use this overlay:')+'</p><p><code>'+location.href+(location.search?'&':'?')+'pnid=YourPNID</code></p><p>'+I18N.t('ov.obs','Then add this URL as a Browser Source in OBS with <strong>transparent background</strong>.')+'</p></div>';
  });
}else{
  // Sounds, synthesized with WebAudio so there are no files to host. ?sound=0 turns them
  // off, ?volume=0-100 sets the level. OBS browser sources may autoplay; a normal browser
  // tab only gets sound after a click on the page.
  var SOUND=params.get('sound')!=='0';
  var VOLUME=Math.max(0,Math.min(100,parseInt(params.get('volume')||'60',10)||0))/100;
  var actx=null,nextFree=0;
  function audio(){
    if(!actx){try{actx=new (window.AudioContext||window.webkitAudioContext)();}catch(e){return null;}}
    if(actx.state==='suspended')actx.resume();
    return actx;
  }
  document.addEventListener('click',audio);
  // Each sound is a list of notes: [frequency Hz, start offset s, length s, waveform].
  var SOUNDS={
    you_join:  [[523.25,0,.12,'triangle'],[783.99,.1,.22,'triangle']],
    you_leave: [[783.99,0,.12,'triangle'],[523.25,.1,.22,'triangle']],
    other_join:[[880,0,.08,'sine'],[1174.66,.07,.14,'sine']],
    other_leave:[[587.33,0,.08,'sine'],[440,.07,.14,'sine']],
    match_start:[[523.25,0,.1,'square'],[659.25,.1,.1,'square'],[783.99,.2,.1,'square'],[1046.5,.3,.35,'square']]
  };
  function play(name){
    if(!SOUND||!VOLUME)return;
    var ctx=audio();if(!ctx)return;
    var notes=SOUNDS[name],t0=Math.max(ctx.currentTime+.02,nextFree),end=t0;
    notes.forEach(function(n){
      var o=ctx.createOscillator(),g=ctx.createGain(),t=t0+n[1],peak=(n[3]==='square'?.12:.3)*VOLUME;
      o.type=n[3];o.frequency.value=n[0];
      g.gain.setValueAtTime(0,t);
      g.gain.linearRampToValueAtTime(peak,t+.01);
      g.gain.exponentialRampToValueAtTime(.0001,t+n[2]);
      o.connect(g);g.connect(ctx.destination);
      o.start(t);o.stop(t+n[2]+.02);
      end=Math.max(end,t+n[2]);
    });
    nextFree=end+.15; // queue sounds from the same poll one after another
  }

  function esc(v){var d=document.createElement('div');d.textContent=String(v);return d.innerHTML;}

  // Event log below the card: the last 5 events. It fades out 15s after the latest event,
  // but not before 45s after the overlay started.
  var LOG_MAX=5,LOG_IDLE=15000,LOG_STARTUP=45000;
  var started=Date.now(),lastEvent=0,events=[];
  function two(n){return (n<10?'0':'')+n;}
  function logEvent(key,fallback,args){
    var d=new Date();
    events.push({key:key,fallback:fallback,args:args,time:two(d.getHours())+':'+two(d.getMinutes())+':'+two(d.getSeconds())});
    if(events.length>LOG_MAX)events.shift();
    lastEvent=Date.now();
    renderLog();
  }
  function renderLog(){
    document.getElementById('log').innerHTML=events.map(function(e){
      return '<div class="ev"><span class="t">'+e.time+'</span><span>'+I18N.fill(I18N.t(e.key,e.fallback),e.args)+'</span></div>';
    }).join('');
    showLog();
  }
  function showLog(){
    var now=Date.now();
    document.getElementById('log').classList.toggle('hide',now>started+LOG_STARTUP&&now>lastEvent+LOG_IDLE);
  }
  setInterval(showLog,1000);

  // What we saw last poll: null when not in a gathering. There is no game-end sound: a match
  // ends by its players leaving, which looks the same as someone disconnecting mid-match.
  var last,lastConnected,first=true;
  function track(connected,g){
    var cur=null;
    if(g){
      var others={};
      (g.players||[]).forEach(function(p){
        if((p.pnid||'').toLowerCase()!==PNID.toLowerCase())others[p.pid]=p.mii_name||p.pnid||('PID:'+p.pid);
      });
      cur={gid:g.gid,inMatch:!!g.in_match,others:others};
    }
    // Nothing is logged or played for whatever was going on at page load.
    if(first){first=false;last=cur;lastConnected=connected;return;}
    var prev=last,wasConnected=lastConnected;last=cur;lastConnected=connected;
    if(prev&&(!cur||cur.gid!==prev.gid)){
      play('you_leave');
      logEvent('ov.ev_leave','Session left');
      prev=null;
    }
    if(wasConnected&&!connected)logEvent('ov.ev_wsc_off','WSC disconnected');
    if(!wasConnected&&connected)logEvent('ov.ev_wsc_on','WSC started');
    if(!cur)return;
    if(!prev){play('you_join');logEvent('ov.ev_join','Session joined');return;}
    var joined=Object.keys(cur.others).filter(function(p){return !(p in prev.others);});
    var left=Object.keys(prev.others).filter(function(p){return !(p in cur.others);});
    if(left.length)play('other_leave');
    left.forEach(function(p){logEvent('ov.ev_p_leave','{name} left',{name:prev.others[p]});});
    if(joined.length)play('other_join');
    joined.forEach(function(p){logEvent('ov.ev_p_join','{name} joined',{name:cur.others[p]});});
    if(!prev.inMatch&&cur.inMatch){play('match_start');logEvent('ov.ev_match','Match started');}
  }

  // Wii U online/offline, only for accounts that turned it on on My Account (the endpoint
  // says shared:false otherwise). Like above, the first answer is just the starting point.
  var lastOnline=null;
  function pollOnline(){
    fetch('/wsc-public/api/online?pnid='+encodeURIComponent(PNID)).then(function(r){return r.json();}).then(function(d){
      if(!d.shared){lastOnline=null;return;}
      var on=!!d.online;
      if(lastOnline!==null&&on!==lastOnline)logEvent(on?'ov.ev_online':'ov.ev_offline',on?'Wii U online':'Wii U offline');
      lastOnline=on;
    }).catch(function(){});
  }

  function render(data){
    var el=document.getElementById('overlay');
    // Not connected to the WSC server (or the server itself is down): show nothing at
    // all - an empty, fully transparent page - rather than an "offline" card.
    var connected=false;
    if(data&&data.server_up){
      (data.players||[]).forEach(function(p){if((p.pnid||'').toLowerCase()===PNID.toLowerCase())connected=true;});
    }
    var g=null;
    if(connected)(data.gatherings||[]).forEach(function(gg){
      (gg.players||[]).forEach(function(p){if((p.pnid||'').toLowerCase()===PNID.toLowerCase())g=gg;});
    });
    track(connected,g);
    if(!connected){el.innerHTML='';return;}
    if(!g){el.innerHTML='<div class="card"><span class="offline">'+I18N.t('ov.no_session','Not in a session')+'</span></div>';return;}
    var badge=g.in_match?'<span class="badge match">'+I18N.t('ov.in_match','In Match')+'</span>':
      g.open?'<span class="badge open">'+I18N.t('ov.open','Open')+'</span>':'<span class="badge full">'+I18N.t('ov.full','Full')+'</span>';
    badge='<span class="badge kind '+(g.kind||'public')+'">'+I18N.t('kind.'+(g.kind||'public'),g.kind_label||'Public')+'</span>'+badge;
    var rows=(g.players||[]).map(function(p){
      var you=(p.pnid||'').toLowerCase()===PNID.toLowerCase();
      var nm=p.mii_name||p.pnid||('PID:'+p.pid);
      var mii='<div class="mii"><img src="https://sos-de-fra-1.exo.io/olv-data/mii/'+p.pid+'/normal_face.png" onerror="this.style.display=\'none\'"></div>';
      return '<div class="player">'+mii+'<div><div class="name'+(you?' you':'')+'">'+(you?'&#9654; ':'')+esc(nm)+'</div>'+(p.pnid?'<div class="pnid">@'+esc(p.pnid)+'</div>':'')+'</div></div>';
    }).join('');
    el.innerHTML='<div class="card"><div class="sport">'+I18N.t('sport.'+String(g.sport_name).toLowerCase(),g.sport_name)+badge+'</div>'+rows+'</div>';
  }
  function refresh(){fetch('/wsc-public/api/players').then(function(r){return r.json();}).then(render).catch(function(){});}
  I18N.ready(function(){logEvent('ov.ev_started','Overlay started');refresh();pollOnline();});
  setInterval(refresh,3000);
  setInterval(pollOnline,3000);
}
</script>
</body>
</html>`

func apiWSCOverlay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, wscOverlayHTML)
}

func wscNATInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	wscNATTmpl.Execute(w, nil)
}

func adminWSC(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/wsc-public/" {
		http.NotFound(w, r)
		return
	}
	data := fetchWSCStatus()
	w.Header().Set("Content-Type", "text/html")
	wscTmpl.Execute(w, data)
}

// --- Admin client cert rotation ---

const (
	certRotationDays = 14
	certValidDays    = 28 // keeps newest 2 valid at all times
	caCertPath       = "/var/ca/netcup-server/client-ca.pem"
	caKeyPath        = "/var/ca/netcup-server/client-ca.key"
)

// clientCertPool holds the same CA (caCertPath) admin client certs are issued
// from (see rotateCert/generateClientCert below). Used by requireClientCert
// to independently verify certs forwarded by revivetendo-dashboard's Apache2
// reverse proxy — nginx's own $ssl_client_verify only covers requests that
// terminate TLS here directly (netcup-server.nicochristmann.net); the Apache2
// path terminates TLS itself and forwards the raw cert via a header instead,
// so the verification has to happen here rather than at the nginx layer.
var clientCertPool *x509.CertPool

func loadClientCertPool() {
	pemBytes, err := os.ReadFile(caCertPath)
	if err != nil {
		log.Printf("loadClientCertPool: could not read %s: %v (Apache2-forwarded admin access will be rejected)", caCertPath, err)
		return
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		log.Printf("loadClientCertPool: no valid certs found in %s", caCertPath)
		return
	}
	clientCertPool = pool
}

// requireClientCert gates a handler behind a verified admin client cert.
// TLS terminates on the revivetendo-dashboard.nicochristmann.net Apache2
// reverse proxy, which requests but does not itself judge the client cert
// (SSLVerifyClient optional_no_ca) — it just forwards the raw URL-encoded
// PEM via X-SSL-Client-Cert, and the actual trust decision happens here.
// parseForwardedClientCert decodes a PEM certificate forwarded via an HTTP
// header. Deliberately avoids encoding/pem's line-based scanner: a raw PEM's
// embedded newlines can't survive an HTTP header value intact (may arrive
// url-encoded, space-collapsed, or stripped entirely depending on how
// Apache/mod_headers and any intermediate proxy handle it), so this just
// locates the BEGIN/END markers directly and base64-decodes whatever's
// between them after stripping all whitespace — works regardless of which
// form the newlines survive in, or whether they survive at all.
func parseForwardedClientCert(raw string) (*x509.Certificate, error) {
	// PathUnescape (not QueryUnescape) — QueryUnescape treats '+' as a space
	// per form-encoding convention, which would corrupt legitimate '+'
	// characters in the base64 body when the value isn't actually
	// percent-encoded (e.g. Apache forwarded the raw PEM as-is).
	if unescaped, err := url.PathUnescape(raw); err == nil {
		raw = unescaped
	}
	const beginMarker = "-----BEGIN CERTIFICATE-----"
	const endMarker = "-----END CERTIFICATE-----"
	start := strings.Index(raw, beginMarker)
	end := strings.Index(raw, endMarker)
	if start == -1 || end == -1 || end < start {
		return nil, fmt.Errorf("no PEM certificate markers found")
	}
	body := raw[start+len(beginMarker) : end]
	body = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, body)
	der, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, fmt.Errorf("base64 decode: %w", err)
	}
	return x509.ParseCertificate(der)
}

func requireClientCert(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get("X-SSL-Client-Cert")
		if raw == "" || clientCertPool == nil {
			http.Error(w, "client certificate required", http.StatusForbidden)
			return
		}
		cert, err := parseForwardedClientCert(raw)
		if err != nil {
			http.Error(w, "client certificate required", http.StatusForbidden)
			return
		}
		_, err = cert.Verify(x509.VerifyOptions{
			Roots:     clientCertPool,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		})
		if err != nil {
			log.Printf("requireClientCert: verify failed for %s: %v", r.RemoteAddr, err)
			http.Error(w, "invalid client certificate", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

type AdminCert struct {
	ID        int
	CreatedAt time.Time
	CertPEM   string
	KeyPEM    string
}

func latestAdminCert() (*AdminCert, error) {
	var c AdminCert
	err := db.QueryRow(`SELECT id, created_at, cert_pem, key_pem FROM admin_certs ORDER BY created_at DESC LIMIT 1`).
		Scan(&c.ID, &c.CreatedAt, &c.CertPEM, &c.KeyPEM)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &c, err
}

// daysUntilRotation returns how many days remain before the next scheduled rotation.
// Negative means overdue.
func daysUntilRotation(cert *AdminCert) int {
	if cert == nil {
		return 0
	}
	next := cert.CreatedAt.Add(certRotationDays * 24 * time.Hour)
	return int(math.Ceil(time.Until(next).Hours() / 24))
}

func generateClientCert() (certPEM, keyPEM []byte, err error) {
	keyF, err := os.CreateTemp("", "inkay-key-*.pem")
	if err != nil {
		return nil, nil, err
	}
	defer os.Remove(keyF.Name())
	keyF.Close()

	csrF, err := os.CreateTemp("", "inkay-csr-*.pem")
	if err != nil {
		return nil, nil, err
	}
	defer os.Remove(csrF.Name())
	csrF.Close()

	certF, err := os.CreateTemp("", "inkay-cert-*.pem")
	if err != nil {
		return nil, nil, err
	}
	defer os.Remove(certF.Name())
	certF.Close()

	// Random serial avoids needing write access to the CA directory for a serial file.
	serialOut, err := exec.Command("openssl", "rand", "-hex", "16").Output()
	if err != nil {
		return nil, nil, fmt.Errorf("rand serial: %w", err)
	}
	serial := "0x" + strings.TrimSpace(string(serialOut))

	// Verify CA key is readable before proceeding.
	if _, err = os.Open(caKeyPath); err != nil {
		return nil, nil, fmt.Errorf("CA key not readable (%s) — run: sudo chown root:nico %s && sudo chmod 640 %s", caKeyPath, caKeyPath, caKeyPath)
	}

	steps := [][]string{
		{"openssl", "genrsa", "-out", keyF.Name(), "2048"},
		{"openssl", "req", "-new", "-key", keyF.Name(), "-out", csrF.Name(),
			"-subj", "/CN=Inkay Admin/O=Revivetendo"},
		{"openssl", "x509", "-req",
			"-days", strconv.Itoa(certValidDays),
			"-in", csrF.Name(),
			"-CA", caCertPath, "-CAkey", caKeyPath,
			"-set_serial", serial,
			"-out", certF.Name()},
	}
	for _, args := range steps {
		if out, err2 := exec.Command(args[0], args[1:]...).CombinedOutput(); err2 != nil {
			return nil, nil, fmt.Errorf("openssl %s: %w\n%s", args[1], err2, out)
		}
	}

	certPEM, err = os.ReadFile(certF.Name())
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = os.ReadFile(keyF.Name())
	return certPEM, keyPEM, err
}

func certToP12(certPEM, keyPEM []byte) ([]byte, error) {
	certF, err := os.CreateTemp("", "inkay-cert-*.pem")
	if err != nil {
		return nil, err
	}
	defer os.Remove(certF.Name())
	certF.Write(certPEM)
	certF.Close()

	keyF, err := os.CreateTemp("", "inkay-key-*.pem")
	if err != nil {
		return nil, err
	}
	defer os.Remove(keyF.Name())
	keyF.Write(keyPEM)
	keyF.Close()

	args := []string{"pkcs12", "-export",
		"-in", certF.Name(), "-inkey", keyF.Name(),
		"-certfile", caCertPath,
		"-passout", "pass:",
		"-legacy",
	}
	out, err := exec.Command("openssl", args...).Output()
	if err != nil {
		// OpenSSL < 3.0 doesn't have -legacy
		out, err = exec.Command("openssl", append(args[:len(args)-1])...).Output()
	}
	return out, err
}

func rotateCert() error {
	log.Printf("rotating admin client cert")
	certPEM, keyPEM, err := generateClientCert()
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}
	if _, err = db.Exec(`INSERT INTO admin_certs (cert_pem, key_pem) VALUES ($1, $2)`, string(certPEM), string(keyPEM)); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	// Keep only the newest certRotationDays/certValidDays window worth of certs.
	db.Exec(`DELETE FROM admin_certs WHERE id NOT IN (SELECT id FROM admin_certs ORDER BY created_at DESC LIMIT $1)`,
		certValidDays/certRotationDays+1)
	log.Printf("admin client cert rotated")
	return nil
}

func certRotationLoop() {
	for {
		time.Sleep(time.Hour)
		cert, err := latestAdminCert()
		if err != nil {
			log.Printf("cert check: %v", err)
			continue
		}
		if cert != nil && time.Since(cert.CreatedAt) < certRotationDays*24*time.Hour {
			continue
		}
		if err := rotateCert(); err != nil {
			log.Printf("cert rotation failed: %v", err)
		}
	}
}

// --- Landing page ---

var landingTmpl = template.Must(template.New("landing").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta property="og:type" content="website">
<meta property="og:site_name" content="Revivetendo Dashboard">
<meta property="og:title" content="Revivetendo Dashboard">
<meta property="og:description" content="Public Wii U and 3DS revival network — play Mario Kart 8, Wii Sports Club, Badge Arcade, Swapdoodle, Miiverse and more, built on Pretendo.">
<meta property="og:image" content="` + siteHost + `/rvt/stats/card.svg">
<meta property="og:image:width" content="1200">
<meta property="og:image:height" content="630">
<meta property="og:url" content="` + siteHost + `/">
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:title" content="Revivetendo Dashboard">
<meta name="twitter:description" content="Public Wii U and 3DS revival network — play Mario Kart 8, Wii Sports Club, Badge Arcade, Swapdoodle, Miiverse and more, built on Pretendo.">
<meta name="twitter:image" content="` + siteHost + `/rvt/stats/card.svg">
<style>
body{font-family:system-ui,sans-serif;max-width:640px;margin:4rem auto;padding:0 1rem;color:#222}
h1{font-size:1.6rem;margin-bottom:.25rem}
p.sub{color:#666;margin-top:0;margin-bottom:2.5rem}
.cards{display:flex;flex-direction:column;gap:1rem}
.card{border:1px solid #e4e4e7;border-radius:8px;padding:1.25rem 1.5rem;text-decoration:none;color:inherit;display:block}
.card:hover{background:#f9f9fb;border-color:#c4c4c7}
.card h2{font-size:1rem;margin:0 0 .3rem}
.card p{font-size:.875rem;color:#555;margin:0}
.api-list{margin-top:1.5rem;border-top:1px solid #e4e4e7;padding-top:1.5rem}
.api-list h2{font-size:1rem;margin-bottom:.75rem}
table{width:100%;border-collapse:collapse;font-size:.85rem}
th{text-align:left;color:#666;font-weight:600;padding:.4rem .5rem;border-bottom:1px solid #e4e4e7}
td{padding:.4rem .5rem;border-bottom:1px solid #f4f4f5;font-family:monospace}
td:last-child{font-family:system-ui,sans-serif;color:#555}
tr:last-child td{border-bottom:none}
</style>
</head>
<body>
<h1>Revivetendo Dashboard</h1>
<p class="sub">revivetendo-dashboard.nicochristmann.net</p>
<div class="cards">
  <a class="card" href="/rvt/stats/">
    <h2 data-i18n="land.stats">Stats</h2>
    <p data-i18n="land.stats_desc">Connected PIDs, request history, active redirects</p>
  </a>
  <a class="card" href="/rvt/user">
    <h2 data-i18n="land.user">My Account</h2>
    <p data-i18n="land.user_desc">Your status, coins, Badge Arcade, Revivetendo TV, apps and AI tools — sign in with your PNID and web password</p>
  </a>
  <a class="card" href="/buy-coins">
    <h2 data-i18n="land.buycoins">Buy RevivetendoCoin</h2>
    <p data-i18n="land.buycoins_desc">Pay with PayPal for a gift code worth coins — redeem it yourself or send it to another player</p>
  </a>
  <a class="card" href="/wsc-public/">
    <h2 data-i18n="land.wsc">WSC Status and Players/Sessions</h2>
    <p data-i18n="land.wsc_desc">Live Wii Sports Club players and active matchmaking sessions</p>
  </a>
  <a class="card" href="/mk8-public/">
    <h2 data-i18n="land.mk8">MK8 Status and Players/Rooms</h2>
    <p data-i18n="land.mk8_desc">Live Mario Kart 8 players and active matchmaking rooms</p>
  </a>
  <a class="card" href="/rvt/online/">
    <h2 data-i18n="land.online">Who's Online</h2>
    <p data-i18n="land.online_desc">Players who share their online status, with the game they are playing right now</p>
  </a>
  <a class="card" href="/rvt/admin/">
    <h2 data-i18n="land.admin">Admin</h2>
    <p data-i18n="land.admin_desc">Staff tools for the network — requires client certificate</p>
  </a>
</div>
<div class="api-list">
  <h2 data-i18n="land.api">API</h2>
  <table>
    <tr><th data-i18n="land.endpoint">Endpoint</th><th data-i18n="land.description">Description</th></tr>
    <tr><td>GET /rvt/api/stats</td><td data-i18n="land.api_stats">Stats as JSON</td></tr>
    <tr><td>GET /rvt/api/redirects</td><td data-i18n="land.api_redirects">Active redirects as JSON</td></tr>
    <tr><td>GET /rvt/online/api</td><td data-i18n="land.api_online">Who's Online as JSON</td></tr>
  </table>
</div>
</body>
</html>`))

func landingUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	landingTmpl.Execute(w, nil)
}

// --- Stats UI ---

const siteHost = "https://revivetendo-dashboard.nicochristmann.net"

var statsTmpl = template.Must(template.New("stats").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Revivetendo Dashboard — Stats</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta property="og:type" content="website">
<meta property="og:site_name" content="Revivetendo Dashboard">
<meta property="og:title" content="Revivetendo Dashboard — Live Stats">
<meta property="og:description" content="{{.Stats.TotalPIDs}} players · {{.Stats.Requests24h}} requests today · {{.Stats.ActiveRedirects}} active servers">
<meta property="og:image" content="{{.Host}}/rvt/stats/card.svg">
<meta property="og:image:width" content="1200">
<meta property="og:image:height" content="630">
<meta property="og:url" content="{{.Host}}/rvt/stats/">
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:title" content="Revivetendo Dashboard — Live Stats">
<meta name="twitter:description" content="{{.Stats.TotalPIDs}} players · {{.Stats.Requests24h}} requests today">
<meta name="twitter:image" content="{{.Host}}/rvt/stats/card.svg">
<style>
body{font-family:system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem;margin-bottom:1.5rem}
.cards{display:flex;gap:1rem;flex-wrap:wrap;margin-bottom:2rem}
.card{background:#f4f4f5;border-radius:8px;padding:1rem 1.5rem;flex:1;min-width:140px}
.card .num{font-size:2rem;font-weight:700}
.card .label{font-size:.8rem;color:#666;margin-top:.2rem}
table{width:100%;border-collapse:collapse;font-size:.9rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0}
tr:last-child td{border-bottom:none}
h2{font-size:1rem;margin-bottom:.75rem;margin-top:2rem}
.tag{display:inline-block;padding:.15rem .5rem;border-radius:4px;font-size:.75rem;background:#e0e7ff;color:#3730a3;font-family:monospace}
</style>
</head>
<body data-i18n-page-title="stats.title">
<p><a href="/" data-i18n="common.back">← Back</a></p>
<h1>Revivetendo Dashboard</h1>
<div class="cards">
  <div class="card"><div class="num">{{.Stats.TotalPIDs}}</div><div class="label" data-i18n="stats.players">Unique players</div></div>
  <div class="card"><div class="num">{{.Stats.TotalRequests}}</div><div class="label" data-i18n="stats.total">Total requests</div></div>
  <div class="card"><div class="num">{{.Stats.Requests24h}}</div><div class="label" data-i18n="stats.last24h">Last 24h</div></div>
  <div class="card"><div class="num">{{.Stats.ActiveRedirects}}</div><div class="label" data-i18n="stats.servers">Active servers</div></div>
</div>

<h2 data-i18n="stats.banned">Banned players</h2>
<table>
<tr><th>PNID</th><th data-i18n="stats.reason">Reason</th><th data-i18n="stats.banned_on">Banned</th></tr>
{{range .Bans}}
<tr>
  <td>{{if .PNID}}<strong>{{.PNID}}</strong>{{else}}<span style="font-family:monospace;color:#999;font-size:.85rem">{{.PID}}</span>{{end}}</td>
  <td>{{if .Reason}}{{.Reason}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td style="font-size:.85rem;color:#666">{{.CreatedAt.Format "2006-01-02"}}</td>
</tr>
{{else}}<tr><td colspan="3" style="color:#aaa" data-i18n="stats.no_bans">No banned players</td></tr>
{{end}}
</table>

<h2 data-i18n="stats.recent">Recent requests</h2>
<table>
<tr><th>PNID</th><th data-i18n="stats.game">Game</th><th data-i18n="stats.time">Time</th></tr>
{{range .Recent}}
<tr>
  <td>{{if .PNID}}<strong>{{.PNID}}</strong>{{else}}<span style="font-family:monospace;color:#999;font-size:.85rem">{{.PID}}</span>{{end}}</td>
  <td><span class="tag">{{gameTitleFull .GameServerID}}</span></td>
  <td style="font-size:.85rem;color:#666">{{localTime .RequestedAt "datetime-sec"}}</td>
</tr>
{{else}}<tr><td colspan="3" style="color:#aaa" data-i18n="stats.no_requests">No requests yet</td></tr>
{{end}}
</table>
` + localTimeScript + `
</body>
</html>`))

func statsUI(w http.ResponseWriter, r *http.Request) {
	data := struct {
		Stats  Stats
		Bans   []BannedUser
		Recent []RecentRequest
		Host   string
	}{collectStats(), allBans(), recentRequests(20), siteHost}
	w.Header().Set("Content-Type", "text/html")
	statsTmpl.Execute(w, data)
}

var cardTmpl = template.Must(template.New("card").Parse(`<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="630" viewBox="0 0 1200 630">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%" stop-color="#0f172a"/>
      <stop offset="100%" stop-color="#1e1b4b"/>
    </linearGradient>
    <linearGradient id="accent" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0%" stop-color="#6366f1"/>
      <stop offset="100%" stop-color="#8b5cf6"/>
    </linearGradient>
  </defs>

  <!-- background -->
  <rect width="1200" height="630" fill="url(#bg)"/>

  <!-- top accent bar -->
  <rect x="0" y="0" width="1200" height="6" fill="url(#accent)"/>

  <!-- logo / title -->
  <text x="80" y="120" font-family="system-ui,sans-serif" font-size="52" font-weight="700" fill="#f8fafc">Revivetendo Dashboard</text>
  <text x="80" y="168" font-family="system-ui,sans-serif" font-size="24" fill="#94a3b8">Wii U and 3DS revival network — live stats</text>

  <!-- divider -->
  <rect x="80" y="200" width="1040" height="1" fill="#334155"/>

  <!-- stat cards -->
  <!-- Players -->
  <rect x="80" y="240" width="230" height="160" rx="12" fill="#1e293b"/>
  <text x="195" y="322" font-family="system-ui,sans-serif" font-size="58" font-weight="700" fill="#f8fafc" text-anchor="middle">{{.TotalPIDs}}</text>
  <text x="195" y="368" font-family="system-ui,sans-serif" font-size="20" fill="#94a3b8" text-anchor="middle">players</text>

  <!-- Requests today -->
  <rect x="330" y="240" width="230" height="160" rx="12" fill="#1e293b"/>
  <text x="445" y="322" font-family="system-ui,sans-serif" font-size="58" font-weight="700" fill="#f8fafc" text-anchor="middle">{{.Requests24h}}</text>
  <text x="445" y="368" font-family="system-ui,sans-serif" font-size="20" fill="#94a3b8" text-anchor="middle">requests today</text>

  <!-- Total requests -->
  <rect x="580" y="240" width="230" height="160" rx="12" fill="#1e293b"/>
  <text x="695" y="322" font-family="system-ui,sans-serif" font-size="58" font-weight="700" fill="#f8fafc" text-anchor="middle">{{.TotalRequests}}</text>
  <text x="695" y="368" font-family="system-ui,sans-serif" font-size="20" fill="#94a3b8" text-anchor="middle">total</text>

  <!-- Active servers -->
  <rect x="830" y="240" width="230" height="160" rx="12" fill="#1e293b"/>
  <text x="945" y="322" font-family="system-ui,sans-serif" font-size="58" font-weight="700" fill="#a78bfa" text-anchor="middle">{{.ActiveRedirects}}</text>
  <text x="945" y="368" font-family="system-ui,sans-serif" font-size="20" fill="#94a3b8" text-anchor="middle">active servers</text>

  <!-- footer -->
  <text x="80" y="560" font-family="system-ui,sans-serif" font-size="18" fill="#475569">revivetendo-dashboard.nicochristmann.net</text>
  <text x="1120" y="560" font-family="system-ui,sans-serif" font-size="18" fill="#475569" text-anchor="end">{{.UpdatedAt}}</text>
</svg>`))

func statsCard(w http.ResponseWriter, r *http.Request) {
	s := collectStats()
	data := struct {
		TotalPIDs       int
		Requests24h     int
		TotalRequests   int
		ActiveRedirects int
		UpdatedAt       string
	}{
		s.TotalPIDs,
		s.Requests24h,
		s.TotalRequests,
		s.ActiveRedirects,
		time.Now().UTC().Format("2006-01-02 15:04 UTC"),
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-cache, max-age=60")
	cardTmpl.Execute(w, data)
}

// --- Admin UI ---

var adminTmpl = template.Must(template.New("admin").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Revivetendo Dashboard — Admin</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:1100px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
h2{font-size:1.1rem;margin-top:2rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:middle}
tr:last-child td{border-bottom:none}
.badge{display:inline-block;padding:.2rem .5rem;border-radius:4px;font-size:.75rem;font-weight:600}
.on{background:#dcfce7;color:#166534}.off{background:#fee2e2;color:#991b1b}
.tag{display:inline-block;padding:.15rem .4rem;border-radius:4px;font-size:.75rem;background:#e0e7ff;color:#3730a3}
button,input,select{font:inherit}
button{cursor:pointer;border:none;border-radius:4px;padding:.3rem .7rem;font-size:.85rem}
.btn-del{background:#fee2e2;color:#991b1b}
.btn-tog{background:#f4f4f5;color:#444}
.btn-link{background:#eff6ff;color:#1d4ed8;text-decoration:none;display:inline-block;padding:.3rem .7rem;border-radius:4px;font-size:.85rem}
.btn-ban{background:#fff7ed;color:#9a3412;text-decoration:none;display:inline-block;padding:.3rem .7rem;border-radius:4px;font-size:.85rem}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem;margin-bottom:2rem}
legend{font-weight:600;padding:0 .4rem}
.row{display:flex;gap:.75rem;flex-wrap:wrap;align-items:flex-end;margin-bottom:.75rem}
.field{display:flex;flex-direction:column;gap:.3rem;flex:1;min-width:160px}
label{font-size:.8rem;color:#666;font-weight:600}
input[type=text],select{border:1px solid #d1d5db;border-radius:4px;padding:.4rem .6rem;width:100%;box-sizing:border-box}
.submit{background:#2563eb;color:#fff;padding:.4rem 1rem}
.dl{display:inline-block;background:#f4f4f5;border:1px solid #d1d5db;border-radius:4px;padding:.3rem .8rem;font-size:.85rem;color:#222;text-decoration:none}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
</style>
</head>
<body>
<h1>Revivetendo Dashboard Admin</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
<p style="margin-bottom:1.5rem">
  <a href="/rvt/stats/" target="_blank">← Public stats</a> &nbsp;|&nbsp;
  <a class="dl" href="/rvt/admin/client-cert.p12" download="rvt-admin.p12">⬇ Download client cert</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/bans/">🚫 Banned users</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/mk8-whitelist/">🏎️ MK8 whitelist</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/coins/">🪙 Coins</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/relays/">🌍 Relays</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/access/">🔑 Access levels</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/spotpass-wiiu/">📢 Wii U SpotPass</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/spotpass-3ds/">📮 3DS Swapdoodle</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/spotpass-3ds-sysmsg/">📢 3DS notifications</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/badge-arcade/">🏅 Badge Arcade</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/videos/">📺 Revivetendo TV</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/apps/">🧩 Community Apps</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/rvta/">🔋 RvtA diagnostics</a> &nbsp;|&nbsp;
  <a href="/rvt/admin/api-docs/">📖 API docs</a> &nbsp;|&nbsp;
  <a href="/wsc-public/">🎳 WSC</a> &nbsp;|&nbsp;
  <a href="/mk8-public/">🏎️ MK8</a>
</p>
<div style="display:flex;align-items:center;gap:1rem;background:#f8fafc;border:1px solid #e2e8f0;border-radius:6px;padding:.6rem 1rem;margin-bottom:1.5rem;font-size:.875rem">
  <span>🔑 Client cert: <strong>{{.CertAge}}</strong>
  {{- if gt .DaysUntilRotation 0}} · rotates in <strong>{{.DaysUntilRotation}} day{{if ne .DaysUntilRotation 1}}s{{end}}</strong>
  {{- else}} · <span style="color:#dc2626">rotation overdue</span>{{end}}</span>
  <form method="post" action="/rvt/admin/certs/rotate" style="margin:0">
    <button class="btn-tog" type="submit" style="font-size:.8rem">Rotate now</button>
  </form>
</div>

<h2>Currently Online{{if .OnlineUsers}} <span style="background:#dcfce7;color:#166534;border-radius:999px;padding:.1rem .5rem;font-size:.75rem;font-weight:700;vertical-align:middle">{{len .OnlineUsers}}</span>{{end}}</h2>
{{if .OnlineUsers}}
<table>
<tr><th>PNID</th><th>Game</th><th>Game Server</th></tr>
{{range .OnlineUsers}}
<tr>
  <td>{{if .PNID}}<strong>@{{.PNID}}</strong>{{else}}<span style="font-family:monospace;font-size:.85rem">{{.PID}}</span>{{end}}</td>
  <td>{{with resolveGameName .TitleID .GameServerHex}}{{.}}{{else}}<span style="color:#aaa">in menu</span>{{end}}</td>
  <td>{{if .GameServerHex}}{{if .GameName}}{{.GameName}} <span style="font-family:monospace;font-size:.75rem;color:#666">({{.GameServerHex}})</span>{{else}}<span style="font-family:monospace;font-size:.85rem">{{.GameServerHex}}</span>{{end}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
</tr>
{{end}}
</table>
{{else}}
<p style="color:#aaa;font-size:.9rem;margin-top:0">No users currently online.</p>
{{end}}

<h2 style="margin-top:0">Redirects</h2>
<table>
<tr><th>ID</th><th>Type</th><th>From</th><th>To</th><th>Port</th><th>Game ID</th><th>Address</th><th>Status</th><th></th></tr>
{{range .Redirects}}
<tr>
  <td>{{.ID}}</td>
  <td><span class="tag">{{.Type}}</span></td>
  <td>{{.FromHost}}</td>
  <td>{{.ToHost}}</td>
  <td style="font-family:monospace;font-size:.8rem">{{if .Port}}{{.Port}}{{else}}—{{end}}</td>
  <td style="font-size:.8rem">{{if .GameServerID}}<span title="{{.GameServerID}}">{{gameTitle .GameServerID}}</span>{{else}}—{{end}}</td>
  <td style="font-family:monospace;font-size:.8rem">{{if .Address}}{{.Address}}{{else}}—{{end}}</td>
  <td><span class="badge {{if .Enabled}}on{{else}}off{{end}}">{{if .Enabled}}enabled{{else}}disabled{{end}}</span></td>
  <td style="white-space:nowrap">
    <form method="post" action="/rvt/admin/toggle" style="display:inline">
      <input type="hidden" name="id" value="{{.ID}}">
      <button class="btn-tog" type="submit">{{if .Enabled}}Disable{{else}}Enable{{end}}</button>
    </form>
    <form method="post" action="/rvt/admin/delete" style="display:inline" onsubmit="return confirm('Delete redirect {{.ID}}?')">
      <input type="hidden" name="id" value="{{.ID}}">
      <button class="btn-del" type="submit">Delete</button>
    </form>
  </td>
</tr>
{{else}}<tr><td colspan="10" style="color:#aaa">No redirects yet</td></tr>
{{end}}
</table>

<fieldset>
<legend>Add redirect</legend>
<form method="post" action="/rvt/admin/add">
  <div class="row">
    <div class="field" style="max-width:120px">
      <label>Type</label>
      <select name="type">
        <option value="iosu">iosu</option>
        <option value="dns">dns</option>
      </select>
    </div>
    <div class="field" style="max-width:160px">
      <label>IOSU address (hex)</label>
      <input type="text" name="address" placeholder="E31930D4">
    </div>
    <div class="field" style="max-width:140px">
      <label>Game server ID</label>
      <input type="text" name="game_server_id" placeholder="1005A000">
    </div>
    <div class="field" style="max-width:100px">
      <label>Port</label>
      <input type="text" name="port" placeholder="60004">
    </div>
    <div class="field">
      <label>From host</label>
      <input type="text" name="from_host" placeholder="account.pretendo.cc" required>
    </div>
    <div class="field">
      <label>To host</label>
      <input type="text" name="to_host" placeholder="45.157.178.35" required>
    </div>
    <div class="field" style="max-width:100px">
      <label>&nbsp;</label>
      <button class="submit" type="submit">Add</button>
    </div>
  </div>
</form>
</fieldset>
</body>
</html>`))

func adminUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	msg := r.URL.Query().Get("msg")
	cert, _ := latestAdminCert()
	data := struct {
		Redirects         []Redirect
		OnlineUsers       []OnlineUser
		Msg               string
		CertAge           string
		DaysUntilRotation int
	}{
		Redirects:         allRedirects(),
		OnlineUsers:       onlineUsers(),
		Msg:               msg,
		CertAge:           certAgeLabel(cert),
		DaysUntilRotation: daysUntilRotation(cert),
	}
	w.Header().Set("Content-Type", "text/html")
	adminTmpl.Execute(w, data)
}

func certAgeLabel(cert *AdminCert) string {
	if cert == nil {
		return "no cert"
	}
	d := int(time.Since(cert.CreatedAt).Hours() / 24)
	switch {
	case d == 0:
		return "generated today"
	case d == 1:
		return "1 day old"
	default:
		return fmt.Sprintf("%d days old", d)
	}
}

func adminAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/", http.StatusSeeOther)
		return
	}
	rType := r.FormValue("type")
	address := r.FormValue("address")
	gameServerID := r.FormValue("game_server_id")
	portStr := r.FormValue("port")
	fromHost := r.FormValue("from_host")
	toHost := r.FormValue("to_host")

	if fromHost == "" || toHost == "" || (rType != "iosu" && rType != "dns") {
		http.Redirect(w, r, "/rvt/admin/?msg=Invalid+input", http.StatusSeeOther)
		return
	}
	var addrVal, gameVal, portVal interface{}
	if address != "" {
		addrVal = address
	}
	if gameServerID != "" {
		gameVal = gameServerID
	}
	if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
		portVal = p
	}
	_, err := db.Exec(`INSERT INTO redirects (type, address, game_server_id, port, from_host, to_host) VALUES ($1, $2, $3, $4, $5, $6)`,
		rType, addrVal, gameVal, portVal, fromHost, toHost)
	invalidateRedirectsCache()
	if err != nil {
		log.Printf("add redirect: %v", err)
		http.Redirect(w, r, "/rvt/admin/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/?msg=Redirect+added", http.StatusSeeOther)
}

func adminDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/", http.StatusSeeOther)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/?msg=Invalid+ID", http.StatusSeeOther)
		return
	}
	db.Exec(`DELETE FROM redirects WHERE id = $1`, id)
	invalidateRedirectsCache()
	http.Redirect(w, r, fmt.Sprintf("/rvt/admin/?msg=Deleted+%d", id), http.StatusSeeOther)
}

func adminToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/", http.StatusSeeOther)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/?msg=Invalid+ID", http.StatusSeeOther)
		return
	}
	db.Exec(`UPDATE redirects SET enabled = NOT enabled WHERE id = $1`, id)
	invalidateRedirectsCache()
	http.Redirect(w, r, "/rvt/admin/", http.StatusSeeOther)
}

// --- Ban management ---

var bansTmpl = template.Must(template.New("bans").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Banned Users</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:700px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:middle}
tr:last-child td{border-bottom:none}
button,input{font:inherit}
button{cursor:pointer;border:none;border-radius:4px;padding:.3rem .7rem;font-size:.85rem}
.btn-del{background:#dcfce7;color:#166534}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem;margin-bottom:2rem}
legend{font-weight:600;padding:0 .4rem}
.row{display:flex;gap:.75rem;flex-wrap:wrap;align-items:flex-end}
.field{display:flex;flex-direction:column;gap:.3rem;flex:1;min-width:160px}
label{font-size:.8rem;color:#666;font-weight:600}
input[type=text]{border:1px solid #d1d5db;border-radius:4px;padding:.4rem .6rem;width:100%;box-sizing:border-box}
.submit{background:#dc2626;color:#fff;padding:.4rem 1rem;cursor:pointer;border:none;border-radius:4px}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.note{background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.75rem 1rem;margin-bottom:1.5rem;font-size:.9rem}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>Banned Users</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
<div class="note">Banned users are proxied to Pretendo's own servers instead of ours. The ban applies globally across all game servers.</div>

<table>
<tr><th>PNID</th><th>Reason</th><th>Banned at</th><th></th></tr>
{{range .Bans}}
<tr>
  <td>{{if .PNID}}<strong>{{.PNID}}</strong><br><span style="font-family:monospace;color:#999;font-size:.75rem">{{.PID}}</span>{{else}}<span style="font-family:monospace;font-size:.85rem">{{.PID}}</span>{{end}}</td>
  <td>{{if .Reason}}{{.Reason}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td style="font-size:.8rem;color:#666">{{localTime .CreatedAt "datetime"}}</td>
  <td>
    <form method="post" action="/rvt/admin/bans/remove" onsubmit="return confirm('Unban PID {{.PID}}?')">
      <input type="hidden" name="pid" value="{{.PID}}">
      <button class="btn-del" type="submit">Unban</button>
    </form>
  </td>
</tr>
{{else}}<tr><td colspan="4" style="color:#aaa">No banned users</td></tr>
{{end}}
</table>

<fieldset>
<legend>Ban user</legend>
<form method="post" action="/rvt/admin/bans/add">
  <div class="row">
    <div class="field" style="max-width:200px">
      <label>PID</label>
      <input type="text" name="pid" placeholder="1435853600" required>
    </div>
    <div class="field">
      <label>Reason (optional)</label>
      <input type="text" name="reason" placeholder="Cheating">
    </div>
    <div class="field" style="max-width:100px">
      <label>&nbsp;</label>
      <button class="submit" type="submit">Ban</button>
    </div>
  </div>
</form>
</fieldset>
` + localTimeScript + `
</body>
</html>`))

var accessTmpl = template.Must(template.New("access").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Account Access Levels</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:760px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:middle}
tr:last-child td{border-bottom:none}
button,input,select{font:inherit}
button{cursor:pointer;border:none;border-radius:4px;padding:.3rem .7rem;font-size:.85rem}
.btn-del{background:#fee2e2;color:#991b1b}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem;margin-bottom:2rem}
legend{font-weight:600;padding:0 .4rem}
.row{display:flex;gap:.75rem;flex-wrap:wrap;align-items:flex-end}
.field{display:flex;flex-direction:column;gap:.3rem;flex:1;min-width:160px}
label{font-size:.8rem;color:#666;font-weight:600}
input[type=text],select{border:1px solid #d1d5db;border-radius:4px;padding:.4rem .6rem;width:100%;box-sizing:border-box}
.submit{background:#2563eb;color:#fff;padding:.4rem 1rem;cursor:pointer;border:none;border-radius:4px}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.note{background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.75rem 1rem;margin-bottom:1.5rem;font-size:.9rem}
.badge{display:inline-block;border-radius:999px;padding:.1rem .55rem;font-size:.75rem;font-weight:700}
.badge-3{background:#ede9fe;color:#5b21b6}
.badge-2{background:#dbeafe;color:#1e40af}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>Account Access Levels</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
<div class="note">Read by account-grpc's accessLevelForPID on every login/GetUserData call - no rebuild or restart needed. 3 = developer (full admin), 2 = moderator (Juxt's accountIsModerator guard), 0/missing = normal user.</div>

<table>
<tr><th>PNID</th><th>Level</th><th>Note</th><th>Updated</th><th></th></tr>
{{range .Entries}}
<tr>
  <td>{{if .PNID}}<strong>{{.PNID}}</strong><br><span style="font-family:monospace;color:#999;font-size:.75rem">{{.PID}}</span>{{else}}<span style="font-family:monospace;font-size:.85rem">{{.PID}}</span>{{end}}</td>
  <td>{{if eq .AccessLevel 3}}<span class="badge badge-3">3 · developer</span>{{else if eq .AccessLevel 2}}<span class="badge badge-2">2 · moderator</span>{{else}}{{.AccessLevel}}{{end}}</td>
  <td>{{if .Note}}{{.Note}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td style="font-size:.8rem;color:#666">{{localTime .UpdatedAt "datetime"}}</td>
  <td>
    <form method="post" action="/rvt/admin/access/remove" onsubmit="return confirm('Remove access level for PID {{.PID}}? They will drop to a normal user (0).')">
      <input type="hidden" name="pid" value="{{.PID}}">
      <button class="btn-del" type="submit">Remove</button>
    </form>
  </td>
</tr>
{{else}}<tr><td colspan="5" style="color:#aaa">No custom access levels set</td></tr>
{{end}}
</table>

<fieldset>
<legend>Grant / update access level</legend>
<form method="post" action="/rvt/admin/access/set">
  <div class="row">
    <div class="field" style="max-width:200px">
      <label>PID</label>
      <input type="text" name="pid" placeholder="1435853600" required>
    </div>
    <div class="field" style="max-width:160px">
      <label>Level</label>
      <select name="level" required>
        <option value="3">3 - developer</option>
        <option value="2" selected>2 - moderator</option>
      </select>
    </div>
    <div class="field">
      <label>Note (optional)</label>
      <input type="text" name="note" placeholder="Juxt moderator">
    </div>
    <div class="field" style="max-width:100px">
      <label>&nbsp;</label>
      <button class="submit" type="submit">Save</button>
    </div>
  </div>
</form>
</fieldset>
` + localTimeScript + `
</body>
</html>`))

func adminAccess(w http.ResponseWriter, r *http.Request) {
	msg := r.URL.Query().Get("msg")
	data := struct {
		Entries []AccessLevelEntry
		Msg     string
	}{allAccessLevels(), msg}
	w.Header().Set("Content-Type", "text/html")
	accessTmpl.Execute(w, data)
}

func adminAccessSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/access/", http.StatusSeeOther)
		return
	}
	pid, err := strconv.ParseInt(r.FormValue("pid"), 10, 64)
	if err != nil || pid <= 0 {
		http.Redirect(w, r, "/rvt/admin/access/?msg=Invalid+PID", http.StatusSeeOther)
		return
	}
	level, err := strconv.Atoi(r.FormValue("level"))
	if err != nil || (level != 2 && level != 3) {
		http.Redirect(w, r, "/rvt/admin/access/?msg=Invalid+level", http.StatusSeeOther)
		return
	}
	note := r.FormValue("note")
	_, err = db.Exec(`INSERT INTO account_access_levels (pid, access_level, note, updated_at) VALUES ($1, $2, $3, NOW())
		ON CONFLICT (pid) DO UPDATE SET access_level = EXCLUDED.access_level, note = EXCLUDED.note, updated_at = NOW()`,
		pid, level, note)
	if err != nil {
		log.Printf("access level upsert: %v", err)
		http.Redirect(w, r, "/rvt/admin/access/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/access/?msg=Access+level+saved", http.StatusSeeOther)
}

func adminAccessRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/access/", http.StatusSeeOther)
		return
	}
	pid, err := strconv.ParseInt(r.FormValue("pid"), 10, 64)
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/access/?msg=Invalid+PID", http.StatusSeeOther)
		return
	}
	db.Exec(`DELETE FROM account_access_levels WHERE pid = $1`, pid)
	http.Redirect(w, r, "/rvt/admin/access/?msg=Access+level+removed", http.StatusSeeOther)
}

type WiiUSystemMessage struct {
	ID           int       `json:"id"`
	Subject      string    `json:"subject"`
	Body         string    `json:"body"`
	TitleID      string    `json:"title_id"`
	HighPriority bool      `json:"high_priority"`
	Active       bool      `json:"active"`
	Region       string    `json:"region,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

func allWiiUSystemMessages() []WiiUSystemMessage {
	rows, err := db.Query(`SELECT id, subject, body, title_id, high_priority, active, region, created_at FROM wiiu_system_messages ORDER BY id DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []WiiUSystemMessage
	for rows.Next() {
		var m WiiUSystemMessage
		rows.Scan(&m.ID, &m.Subject, &m.Body, &m.TitleID, &m.HighPriority, &m.Active, &m.Region, &m.CreatedAt)
		list = append(list, m)
	}
	if list == nil {
		list = []WiiUSystemMessage{}
	}
	return list
}

var sysmsgTmpl = template.Must(template.New("sysmsg").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Wii U SpotPass System Messages</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:820px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:top}
tr:last-child td{border-bottom:none}
button,input,select,textarea{font:inherit}
button{cursor:pointer;border:none;border-radius:4px;padding:.3rem .7rem;font-size:.85rem}
.btn-del{background:#fee2e2;color:#991b1b}
.btn-toggle{background:#e0e7ff;color:#3730a3}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem;margin-bottom:2rem}
legend{font-weight:600;padding:0 .4rem}
.field{display:flex;flex-direction:column;gap:.3rem;margin-bottom:.75rem}
label{font-size:.8rem;color:#666;font-weight:600}
input[type=text],textarea{border:1px solid #d1d5db;border-radius:4px;padding:.4rem .6rem;width:100%;box-sizing:border-box;font-family:inherit}
textarea{min-height:5rem;resize:vertical}
.submit{background:#2563eb;color:#fff;padding:.4rem 1rem;cursor:pointer;border:none;border-radius:4px}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.note{background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.75rem 1rem;margin-bottom:1.5rem;font-size:.9rem}
.badge{display:inline-block;border-radius:999px;padding:.1rem .55rem;font-size:.75rem;font-weight:700}
.badge-active{background:#dcfce7;color:#166534}
.badge-inactive{background:#f3f4f6;color:#6b7280}
.body-preview{white-space:pre-wrap;max-width:320px}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>Wii U SpotPass System Messages</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
<div class="note">Served via the console's own always-polled <code>sysmsg1</code>/<code>sysmsg2</code> BOSS tasks (Home Menu, TitleId 000500101004d100) - format confirmed against a genuine decrypted 2023 Nintendo message. Only <strong>active</strong> messages are sent; consoles pick these up on their next SpotPass check, no rebuild or restart needed.</div>

<table>
<tr><th>Subject / Body</th><th>Title ID</th><th>Region</th><th>Status</th><th>Created</th><th></th></tr>
{{range .Messages}}
<tr>
  <td><strong>{{.Subject}}</strong><div class="body-preview">{{.Body}}</div></td>
  <td style="font-family:monospace;font-size:.8rem">{{.TitleID}}</td>
  <td>{{if .Region}}{{.Region}}{{else}}All{{end}}</td>
  <td>{{if .Active}}<span class="badge badge-active">Active</span>{{else}}<span class="badge badge-inactive">Inactive</span>{{end}}</td>
  <td style="font-size:.8rem;color:#666">{{localTime .CreatedAt "datetime"}}</td>
  <td>
    <form method="post" action="/rvt/admin/spotpass-wiiu/toggle" style="display:inline">
      <input type="hidden" name="id" value="{{.ID}}">
      <button class="btn-toggle" type="submit">{{if .Active}}Deactivate{{else}}Activate{{end}}</button>
    </form>
    <form method="post" action="/rvt/admin/spotpass-wiiu/remove" style="display:inline" onsubmit="return confirm('Delete this message permanently?')">
      <input type="hidden" name="id" value="{{.ID}}">
      <button class="btn-del" type="submit">Delete</button>
    </form>
  </td>
</tr>
{{else}}<tr><td colspan="6" style="color:#aaa">No system messages sent yet</td></tr>
{{end}}
</table>

<fieldset>
<legend>Send a new system message</legend>
<form method="post" action="/rvt/admin/spotpass-wiiu/add">
  <div class="field">
    <label>Subject</label>
    <input type="text" name="subject" placeholder="Nintendo eShop" required>
  </div>
  <div class="field">
    <label>Body</label>
    <textarea name="body" required></textarea>
  </div>
  <div class="field" style="max-width:240px">
    <label>Region (blank = all regions)</label>
    <select name="region">
      <option value="">All regions</option>
      <option value="USA">USA</option>
      <option value="EUR">EUR</option>
      <option value="JPN">JPN</option>
    </select>
  </div>
  <button class="submit" type="submit">Send</button>
</form>
</fieldset>
` + localTimeScript + `
</body>
</html>`))

func adminSpotpassWiiU(w http.ResponseWriter, r *http.Request) {
	msg := r.URL.Query().Get("msg")
	data := struct {
		Messages []WiiUSystemMessage
		Msg      string
	}{allWiiUSystemMessages(), msg}
	w.Header().Set("Content-Type", "text/html")
	sysmsgTmpl.Execute(w, data)
}

func adminSpotpassWiiUAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/", http.StatusSeeOther)
		return
	}
	subject := strings.TrimSpace(r.FormValue("subject"))
	body := strings.TrimSpace(r.FormValue("body"))
	// * Always the generic Home Menu placeholder - account-proxy's
	// * handleWiiUSysMsgTasksheet dynamically substitutes the requesting
	// * console's own real region-specific self-id (wiiuHomeMenuTitleIDs)
	// * at serve time, so every message is correctly region-split per
	// * recipient automatically. No admin-editable title_id field anymore -
	// * a custom game-specific reference isn't something this form should
	// * produce.
	titleID := "000500101004d100"
	// * Always false, matching the one confirmed genuine real example - the
	// * real effect of true is undocumented and untested, and TaskPriority
	// * (the actually-documented BOSS priority concept) is a local,
	// * per-task client API that can't be set from a server response at
	// * all, so there's nothing meaningful to expose here.
	highPriority := false
	region := strings.ToUpper(strings.TrimSpace(r.FormValue("region")))
	if region != "USA" && region != "EUR" && region != "JPN" {
		region = ""
	}
	if subject == "" || body == "" {
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=Subject+and+body+are+required", http.StatusSeeOther)
		return
	}
	_, err := db.Exec(`INSERT INTO wiiu_system_messages (subject, body, title_id, high_priority, region, active) VALUES ($1, $2, $3, $4, $5, true)`,
		subject, body, titleID, highPriority, region)
	if err != nil {
		log.Printf("wiiu system message insert: %v", err)
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=Message+sent", http.StatusSeeOther)
}

func adminSpotpassWiiUToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/", http.StatusSeeOther)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=Invalid+ID", http.StatusSeeOther)
		return
	}
	db.Exec(`UPDATE wiiu_system_messages SET active = NOT active WHERE id = $1`, id)
	http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=Updated", http.StatusSeeOther)
}

func adminSpotpassWiiURemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/", http.StatusSeeOther)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=Invalid+ID", http.StatusSeeOther)
		return
	}
	db.Exec(`DELETE FROM wiiu_system_messages WHERE id = $1`, id)
	http.Redirect(w, r, "/rvt/admin/spotpass-wiiu/?msg=Message+deleted", http.StatusSeeOther)
}

func all3DSSystemMessages() []WiiUSystemMessage {
	rows, err := db.Query(`SELECT id, subject, body, title_id, high_priority, active, region, created_at FROM n3ds_system_messages ORDER BY id DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []WiiUSystemMessage
	for rows.Next() {
		var m WiiUSystemMessage
		rows.Scan(&m.ID, &m.Subject, &m.Body, &m.TitleID, &m.HighPriority, &m.Active, &m.Region, &m.CreatedAt)
		list = append(list, m)
	}
	if list == nil {
		list = []WiiUSystemMessage{}
	}
	return list
}

// sysmsg3dsTmpl reuses sysmsgTmpl's exact layout/styling with 3DS-specific
// copy and routes - see adminSpotpassWiiU's page for the shared design.
var sysmsg3dsTmpl = template.Must(template.New("sysmsg3ds").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>3DS HOME Menu Notifications</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:820px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:top}
tr:last-child td{border-bottom:none}
button,input,select,textarea{font:inherit}
button{cursor:pointer;border:none;border-radius:4px;padding:.3rem .7rem;font-size:.85rem}
.btn-del{background:#fee2e2;color:#991b1b}
.btn-toggle{background:#e0e7ff;color:#3730a3}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem;margin-bottom:2rem}
legend{font-weight:600;padding:0 .4rem}
.field{display:flex;flex-direction:column;gap:.3rem;margin-bottom:.75rem}
label{font-size:.8rem;color:#666;font-weight:600}
input[type=text],textarea{border:1px solid #d1d5db;border-radius:4px;padding:.4rem .6rem;width:100%;box-sizing:border-box;font-family:inherit}
textarea{min-height:5rem;resize:vertical}
.submit{background:#2563eb;color:#fff;padding:.4rem 1rem;cursor:pointer;border:none;border-radius:4px}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.note{background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.75rem 1rem;margin-bottom:1.5rem;font-size:.9rem}
.badge{display:inline-block;border-radius:999px;padding:.1rem .55rem;font-size:.75rem;font-weight:700}
.badge-active{background:#dcfce7;color:#166534}
.badge-inactive{background:#f3f4f6;color:#6b7280}
.body-preview{white-space:pre-wrap;max-width:320px}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>3DS HOME Menu Notifications</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
<div class="note">Shown as a HOME Menu notification. The format comes from Nintendo's own notifications in Swapdoodle's SpotPass files: each active message rides along in Swapdoodle's <code>RNG_NT1</code> file and in <code>NZOffPg</code>, which every 3DS polls. Consoles pick it up on their next SpotPass check and show each message once; no rebuild or restart needed. The subject is cut to 31 characters.</div>

<table>
<tr><th>Subject / Body</th><th>Title ID</th><th>Region</th><th>Status</th><th>Created</th><th></th></tr>
{{range .Messages}}
<tr>
  <td><strong>{{.Subject}}</strong><div class="body-preview">{{.Body}}</div></td>
  <td style="font-family:monospace;font-size:.8rem">{{.TitleID}}</td>
  <td>{{if .Region}}{{.Region}}{{else}}All{{end}}</td>
  <td>{{if .Active}}<span class="badge badge-active">Active</span>{{else}}<span class="badge badge-inactive">Inactive</span>{{end}}</td>
  <td style="font-size:.8rem;color:#666">{{localTime .CreatedAt "datetime"}}</td>
  <td>
    <form method="post" action="/rvt/admin/spotpass-3ds-sysmsg/toggle" style="display:inline">
      <input type="hidden" name="id" value="{{.ID}}">
      <button class="btn-toggle" type="submit">{{if .Active}}Deactivate{{else}}Activate{{end}}</button>
    </form>
    <form method="post" action="/rvt/admin/spotpass-3ds-sysmsg/remove" style="display:inline" onsubmit="return confirm('Delete this message permanently?')">
      <input type="hidden" name="id" value="{{.ID}}">
      <button class="btn-del" type="submit">Delete</button>
    </form>
  </td>
</tr>
{{else}}<tr><td colspan="6" style="color:#aaa">No system messages sent yet</td></tr>
{{end}}
</table>

<fieldset>
<legend>Send a new system message</legend>
<form method="post" action="/rvt/admin/spotpass-3ds-sysmsg/add">
  <div class="field">
    <label>Subject</label>
    <input type="text" name="subject" placeholder="Nintendo eShop" maxlength="31" required>
  </div>
  <div class="field">
    <label>Body</label>
    <textarea name="body" required></textarea>
  </div>
  <div class="field" style="max-width:280px">
    <label>Region (not enforced on 3DS yet: every message goes to all regions)</label>
    <select name="region">
      <option value="">All regions</option>
      <option value="USA">USA</option>
      <option value="EUR">EUR</option>
      <option value="JPN">JPN</option>
    </select>
  </div>
  <button class="submit" type="submit">Send</button>
</form>
</fieldset>
` + localTimeScript + `
</body>
</html>`))

func adminSpotpass3DSSysMsg(w http.ResponseWriter, r *http.Request) {
	msg := r.URL.Query().Get("msg")
	data := struct {
		Messages []WiiUSystemMessage
		Msg      string
	}{all3DSSystemMessages(), msg}
	w.Header().Set("Content-Type", "text/html")
	sysmsg3dsTmpl.Execute(w, data)
}

func adminSpotpass3DSSysMsgAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/", http.StatusSeeOther)
		return
	}
	subject := strings.TrimSpace(r.FormValue("subject"))
	body := strings.TrimSpace(r.FormValue("body"))
	// * Always the generic Home Menu placeholder - see
	// * adminSpotpassWiiUAdd's comment, same reasoning for 3DS.
	titleID := "000400300000a102"
	// * Always false - see adminSpotpassWiiUAdd's comment.
	highPriority := false
	region := strings.ToUpper(strings.TrimSpace(r.FormValue("region")))
	if region != "USA" && region != "EUR" && region != "JPN" {
		region = ""
	}
	if subject == "" || body == "" {
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=Subject+and+body+are+required", http.StatusSeeOther)
		return
	}
	_, err := db.Exec(`INSERT INTO n3ds_system_messages (subject, body, title_id, high_priority, region, active) VALUES ($1, $2, $3, $4, $5, true)`,
		subject, body, titleID, highPriority, region)
	if err != nil {
		log.Printf("3ds system message insert: %v", err)
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=Message+sent", http.StatusSeeOther)
}

func adminSpotpass3DSSysMsgToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/", http.StatusSeeOther)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=Invalid+ID", http.StatusSeeOther)
		return
	}
	db.Exec(`UPDATE n3ds_system_messages SET active = NOT active WHERE id = $1`, id)
	http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=Updated", http.StatusSeeOther)
}

func adminSpotpass3DSSysMsgRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/", http.StatusSeeOther)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=Invalid+ID", http.StatusSeeOther)
		return
	}
	db.Exec(`DELETE FROM n3ds_system_messages WHERE id = $1`, id)
	http.Redirect(w, r, "/rvt/admin/spotpass-3ds-sysmsg/?msg=Message+deleted", http.StatusSeeOther)
}

type SwapdoodleNote struct {
	DataID          int64     `json:"data_id"`
	OwnerPID        int64     `json:"owner_pid"`
	OwnerPNID       string    `json:"owner_pnid,omitempty"`
	RecipientPID    int64     `json:"recipient_pid,omitempty"`
	RecipientPNID   string    `json:"recipient_pnid,omitempty"`
	Size            int64     `json:"size"`
	UploadCompleted bool      `json:"upload_completed"`
	Read            bool      `json:"read"`
	CreatedAt       time.Time `json:"created_at"`
}

// allSwapdoodleNotes lists every real note object (owner set, data_id != 0 -
// excludes the internal dataID=0 self-check notifications GetNotificationUrl
// creates on every poll), joined against its notification row for the
// recipient. One row per (object, recipient) pair - a note broadcast to
// several friends produces several rows here, each with its own accurate
// Read status, rather than one ambiguous object-wide count.
//
// Read comes from datastore.notifications' own native "read"/"read_date"
// columns (set per-recipient by the real GetNewArrivedNotifications call -
// see get_new_arrived_notifications.go), not objects.reference_count - that
// field is shared across every recipient of a broadcast note, so it can only
// ever answer "has ANYONE fetched this", not "did THIS recipient get it".
// Confirmed live 2026-08-26 that the two can disagree (a note can show
// reference_count > 0 while a specific recipient's own notification row is
// still unread).
//
// PNIDs are resolved separately via wiiuchat's pnid_cache since swapdoodle
// lives in its own database - no cross-DB join possible.
func allSwapdoodleNotes() []SwapdoodleNote {
	if swapdoodleDB == nil {
		return nil
	}
	rows, err := swapdoodleDB.Query(`
		SELECT o.data_id, o.owner, o.size, o.upload_completed, o.creation_date, COALESCE(n.recipient_id, 0), COALESCE(n.read, false)
		FROM datastore.objects o
		LEFT JOIN datastore.notifications n ON n.data_id = o.data_id
		WHERE o.owner IS NOT NULL AND o.data_id != 0
		ORDER BY o.creation_date DESC
		LIMIT 100`)
	if err != nil {
		log.Printf("swapdoodle notes query: %v", err)
		return nil
	}
	defer rows.Close()

	var list []SwapdoodleNote
	pids := map[int64]bool{}
	for rows.Next() {
		var n SwapdoodleNote
		if err := rows.Scan(&n.DataID, &n.OwnerPID, &n.Size, &n.UploadCompleted, &n.CreatedAt, &n.RecipientPID, &n.Read); err != nil {
			continue
		}
		pids[n.OwnerPID] = true
		if n.RecipientPID != 0 {
			pids[n.RecipientPID] = true
		}
		list = append(list, n)
	}

	pnids := map[int64]string{}
	for pid := range pids {
		if pnid, err := pnidForPID(pid); err == nil {
			pnids[pid] = pnid
		}
	}
	for i := range list {
		list[i].OwnerPNID = pnids[list[i].OwnerPID]
		list[i].RecipientPNID = pnids[list[i].RecipientPID]
	}
	if list == nil {
		list = []SwapdoodleNote{}
	}
	return list
}

// swapdoodleNoteByDataID mirrors allSwapdoodleNotes' query, filtered to one
// data_id, for the dedicated note detail page - still one row per
// (object, recipient) pair, since a broadcast note can have several.
func swapdoodleNoteByDataID(dataID int64) []SwapdoodleNote {
	if swapdoodleDB == nil {
		return nil
	}
	rows, err := swapdoodleDB.Query(`
		SELECT o.data_id, o.owner, o.size, o.upload_completed, o.creation_date, COALESCE(n.recipient_id, 0), COALESCE(n.read, false)
		FROM datastore.objects o
		LEFT JOIN datastore.notifications n ON n.data_id = o.data_id
		WHERE o.data_id = $1`, dataID)
	if err != nil {
		log.Printf("swapdoodle note query: %v", err)
		return nil
	}
	defer rows.Close()

	var list []SwapdoodleNote
	pids := map[int64]bool{}
	for rows.Next() {
		var n SwapdoodleNote
		if err := rows.Scan(&n.DataID, &n.OwnerPID, &n.Size, &n.UploadCompleted, &n.CreatedAt, &n.RecipientPID, &n.Read); err != nil {
			continue
		}
		pids[n.OwnerPID] = true
		if n.RecipientPID != 0 {
			pids[n.RecipientPID] = true
		}
		list = append(list, n)
	}
	pnids := map[int64]string{}
	for pid := range pids {
		if pnid, err := pnidForPID(pid); err == nil {
			pnids[pid] = pnid
		}
	}
	for i := range list {
		list[i].OwnerPNID = pnids[list[i].OwnerPID]
		list[i].RecipientPNID = pnids[list[i].RecipientPID]
	}
	return list
}

var swapdoodleNoteTmpl = template.Must(template.New("swapdoodle-note").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Swapdoodle Note {{.DataID}}</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:820px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
.mono{font-family:monospace;font-size:.85rem}
.badge{display:inline-block;border-radius:999px;padding:.1rem .55rem;font-size:.75rem;font-weight:700}
.badge-ok{background:#dcfce7;color:#166534}
.badge-pending{background:#fef9c3;color:#854d0e}
.mii-mini{width:32px;height:32px;border-radius:6px;vertical-align:middle;margin-right:.4rem;background:#f4f4f5}
.who{display:flex;align-items:center;margin:.3rem 0}
table{width:100%;border-collapse:collapse;font-size:.85rem;margin:1rem 0}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.4rem .6rem;color:#666;font-weight:600}
td{padding:.4rem .6rem;border-bottom:1px solid #f0f0f0}
.section{margin:1.5rem 0}
.section h2{font-size:1rem;color:#666;margin-bottom:.5rem}
.thumbs{display:flex;gap:.8rem;flex-wrap:wrap}
.thumbs figure{margin:0;text-align:center}
.thumbs img{width:128px;height:128px;object-fit:cover;border-radius:8px;border:1px solid #e4e4e7;background:#fff}
.thumbs figcaption{font-size:.75rem;color:#999;margin-top:.25rem}
.err{background:#fee2e2;border:1px solid #fecaca;color:#991b1b;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
</style>
</head>
<body>
<p><a href="/rvt/admin/spotpass-3ds/">← Back to Swapdoodle notes</a></p>
<h1>Note <span class="mono">{{.DataID}}</span></h1>
{{if .NoteID}}<p>Note ID <span class="mono">{{.NoteID}}</span> &middot; <a href="/rvt/admin/spotpass-3ds/raw?note_id={{.NoteID}}">Download raw object</a></p>{{end}}

{{if .DetailErr}}<div class="err">Couldn't load note content: {{.DetailErr}}</div>{{end}}

<div class="section">
<h2>Delivery</h2>
<table>
<tr><th>Sender</th><th>Recipient (notified)</th><th>Size</th><th>Status</th><th>Received</th><th>Created</th></tr>
{{range .Rows}}
<tr>
  <td><div class="who"><img class="mii-mini" src="https://sos-de-fra-1.exo.io/revivetendo-data/mii/{{.OwnerPID}}/normal_face.png" alt="" onerror="this.style.display='none'">{{if .OwnerPNID}}<strong>{{.OwnerPNID}}</strong>{{else}}<span class="mono">{{.OwnerPID}}</span>{{end}}</div></td>
  <td>{{if .RecipientPID}}<div class="who"><img class="mii-mini" src="https://sos-de-fra-1.exo.io/revivetendo-data/mii/{{.RecipientPID}}/normal_face.png" alt="" onerror="this.style.display='none'">{{if .RecipientPNID}}<strong>{{.RecipientPNID}}</strong>{{else}}<span class="mono">{{.RecipientPID}}</span>{{end}}</div>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td>{{.Size}} bytes</td>
  <td>{{if .UploadCompleted}}<span class="badge badge-ok">Completed</span>{{else}}<span class="badge badge-pending">Pending</span>{{end}}</td>
  <td>{{if .Read}}<span class="badge badge-ok">Yes</span>{{else}}<span class="badge badge-pending">Not yet</span>{{end}}</td>
  <td style="font-size:.8rem;color:#666">{{localTime .CreatedAt "datetime"}}</td>
</tr>
{{else}}<tr><td colspan="6" style="color:#aaa">No delivery rows for this data_id</td></tr>
{{end}}
</table>
</div>

{{if .Detail}}
<div class="section">
<h2>Note's own recipient list ({{len .Detail.Recipients}})</h2>
<div class="note" style="font-size:.8rem;color:#999;margin-bottom:.5rem">From the note's own embedded DSTINF1 block, not the delivery table above - can include recipients who haven't checked in yet.</div>
{{range .Detail.Recipients}}<div class="who"><img class="mii-mini" src="https://sos-de-fra-1.exo.io/revivetendo-data/mii/{{.PID}}/normal_face.png" alt="" onerror="this.style.display='none'">{{if .PNID}}{{.PNID}}{{else}}<span class="mono">{{.PID}}</span>{{end}}</div>{{end}}
</div>

<div class="section">
<h2>{{.Detail.PageCount}} page{{if ne .Detail.PageCount 1}}s{{end}}, {{.Detail.TotalSize}} bytes total</h2>
<div class="thumbs">
{{range $i, $points := .Detail.PointsPerPage}}
<figure><img src="/rvt/admin/spotpass-3ds/thumbnail/{{$.DataID}}/{{$i}}" alt="page {{$i}}" onerror="this.style.display='none'"><figcaption>page {{add1 $i}}, {{$points}} pts</figcaption></figure>
{{end}}
</div>
</div>
{{end}}
</body>
</html>`))

func adminSwapdoodleNotePage(w http.ResponseWriter, r *http.Request) {
	dataIDStr := strings.TrimPrefix(r.URL.Path, "/admin/spotpass-3ds/note/")
	dataID, err := strconv.ParseInt(dataIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid data_id", http.StatusBadRequest)
		return
	}
	detail, _, detailErr := fetchSwapdoodleNoteDetail(dataIDStr)
	var detailErrMsg string
	if detailErr != nil {
		detailErrMsg = detailErr.Error()
	}
	data := struct {
		DataID    int64
		Rows      []SwapdoodleNote
		Detail    *swapdoodleNoteDetail
		DetailErr string
		NoteID    string
	}{dataID, swapdoodleNoteByDataID(dataID), detail, detailErrMsg, swapdoodleNoteIDForDataID(dataID)}
	w.Header().Set("Content-Type", "text/html")
	swapdoodleNoteTmpl.Execute(w, data)
}

var swapdoodleTmpl = template.Must(template.New("swapdoodle").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Swapdoodle SpotPass Notes</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:820px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.85rem;margin-bottom:2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0;vertical-align:middle}
tr:last-child td{border-bottom:none}
button,input{font:inherit}
button{cursor:pointer;border:none;border-radius:4px;padding:.4rem 1rem;font-size:.85rem}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:1rem 1.25rem;margin-bottom:2rem}
legend{font-weight:600;padding:0 .4rem}
.row{display:flex;gap:.75rem;flex-wrap:wrap;align-items:flex-end}
.field{display:flex;flex-direction:column;gap:.3rem;flex:1;min-width:160px}
label{font-size:.8rem;color:#666;font-weight:600}
input[type=text]{border:1px solid #d1d5db;border-radius:4px;padding:.4rem .6rem;width:100%;box-sizing:border-box}
.submit{background:#2563eb;color:#fff}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.err{background:#fee2e2;border:1px solid #fecaca;color:#991b1b;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.note{background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.75rem 1rem;margin-bottom:1.5rem;font-size:.9rem}
.badge{display:inline-block;border-radius:999px;padding:.1rem .55rem;font-size:.75rem;font-weight:700}
.badge-ok{background:#dcfce7;color:#166534}
.badge-pending{background:#fef9c3;color:#854d0e}
.mono{font-family:monospace;font-size:.8rem}
.mii-mini{width:32px;height:32px;border-radius:6px;vertical-align:middle;margin-right:.4rem;background:#f4f4f5}
.who{display:flex;align-items:center}
tr.note-row{cursor:pointer}
tr.note-row:hover{background:#fafafa}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>Swapdoodle SpotPass Notes</h1>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
{{if .Err}}<div class="err">{{.Err}}</div>{{end}}
<form method="get" action="/rvt/admin/spotpass-3ds/lookup" style="margin-bottom:1.5rem">
<fieldset style="margin-bottom:0">
<legend>Look up a reported note</legend>
<div class="row">
<div class="field"><label for="note_id">Note ID (as shown in-game when reporting)</label><input type="text" id="note_id" name="note_id" autocomplete="off" spellcheck="false" style="font-family:monospace;text-transform:uppercase"></div>
<button type="submit" class="submit">Open note</button>
</div>
</fieldset>
</form>
<div class="note">Real Swap Doodle notes, uploaded and delivered entirely through the console's own normal flow. "Received" reflects that specific recipient's own notification row (DataStore's native per-recipient read/read_date tracking) - a note sent to several friends shows one row and one Received status per friend. Sender/recipient avatars reuse the same Mii render pipeline as the rest of the admin panel. Click a row for the full note - per-page thumbnails, stroke-point counts, and the note's own recipient list.</div>

<table>
<tr><th>DataID</th><th>Sender</th><th>Recipient</th><th>Size</th><th>Status</th><th>Received</th><th>Created</th></tr>
{{range .Notes}}
<tr class="note-row" onclick="location.href='/rvt/admin/spotpass-3ds/note/{{.DataID}}'">
  <td class="mono">{{.DataID}}</td>
  <td><div class="who"><img class="mii-mini" src="https://sos-de-fra-1.exo.io/revivetendo-data/mii/{{.OwnerPID}}/normal_face.png" alt="" onerror="this.style.display='none'">{{if .OwnerPNID}}<strong>{{.OwnerPNID}}</strong><br><span class="mono" style="color:#999">{{.OwnerPID}}</span>{{else}}<span class="mono">{{.OwnerPID}}</span>{{end}}</div></td>
  <td>{{if .RecipientPID}}<div class="who"><img class="mii-mini" src="https://sos-de-fra-1.exo.io/revivetendo-data/mii/{{.RecipientPID}}/normal_face.png" alt="" onerror="this.style.display='none'">{{if .RecipientPNID}}<strong>{{.RecipientPNID}}</strong><br><span class="mono" style="color:#999">{{.RecipientPID}}</span>{{else}}<span class="mono">{{.RecipientPID}}</span>{{end}}</div>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td>{{.Size}} bytes</td>
  <td>{{if .UploadCompleted}}<span class="badge badge-ok">Completed</span>{{else}}<span class="badge badge-pending">Pending</span>{{end}}</td>
  <td>{{if .Read}}<span class="badge badge-ok">Yes</span>{{else}}<span class="badge badge-pending">Not yet</span>{{end}}</td>
  <td style="font-size:.8rem;color:#666">{{localTime .CreatedAt "datetime"}}</td>
</tr>
{{else}}<tr><td colspan="7" style="color:#aaa">No notes sent yet</td></tr>
{{end}}
</table>
` + localTimeScript + `
</body>
</html>`))

func adminSwapdoodle(w http.ResponseWriter, r *http.Request) {
	data := struct {
		Notes []SwapdoodleNote
		Msg   string
		Err   string
	}{allSwapdoodleNotes(), r.URL.Query().Get("msg"), r.URL.Query().Get("err")}
	w.Header().Set("Content-Type", "text/html")
	swapdoodleTmpl.Execute(w, data)
}

type swapdoodleRecipient struct {
	PID  int64  `json:"pid"`
	PNID string `json:"pnid,omitempty"`
}

type swapdoodleNoteDetail struct {
	PageCount     int                   `json:"page_count"`
	PointsPerPage []int                 `json:"points_per_page"`
	TotalSize     int                   `json:"total_size"`
	Recipients    []swapdoodleRecipient `json:"recipients"`
}

// fetchSwapdoodleNoteDetail calls account-proxy's internal per-note JSON
// endpoint (page count, per-page stroke-point counts, DSTINF1's real
// recipient list - see handleInternalSwapdoodleNoteDetail's doc comment in
// account-proxy) and resolves each recipient PID's PNID via pnid_cache
// (the same way the main notes table already does). Only account-proxy has
// the swapdoodle-data S3 credentials/LZ10+BPK1 decoder, so this can't be
// done directly from relay-admin. Shared by the JSON API endpoint (kept
// for local admin scripting) and the SSR note detail page.
func fetchSwapdoodleNoteDetail(dataID string) (*swapdoodleNoteDetail, int, error) {
	// Notes are immutable once uploaded, so the raw upstream body is cached
	// (200s only). Recipient PNIDs are resolved fresh below.
	detailKey := "swapdoodle:note-detail:" + dataID
	body, cachedDetail := runtimeCacheGetBytes(context.Background(), detailKey)
	status := http.StatusOK
	if !cachedDetail {
		resp, err := http.Get("http://127.0.0.1:9191/internal/swapdoodle-note-detail/" + dataID)
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		defer resp.Body.Close()
		body, _ = io.ReadAll(resp.Body)
		status = resp.StatusCode
		if status == http.StatusOK {
			runtimeCacheSetBytes(context.Background(), detailKey, body, 10*time.Minute)
		}
	}

	var parsed struct {
		PageCount     int     `json:"page_count"`
		PointsPerPage []int   `json:"points_per_page"`
		TotalSize     int     `json:"total_size"`
		RecipientPIDs []int64 `json:"recipient_pids"`
		Error         string  `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, status, fmt.Errorf("bad response from account-proxy: %v", err)
	}
	if status != http.StatusOK {
		return nil, status, fmt.Errorf("%s", parsed.Error)
	}

	recipients := make([]swapdoodleRecipient, len(parsed.RecipientPIDs))
	for i, pid := range parsed.RecipientPIDs {
		pnid, _ := pnidForPID(pid)
		recipients[i] = swapdoodleRecipient{PID: pid, PNID: pnid}
	}
	return &swapdoodleNoteDetail{parsed.PageCount, parsed.PointsPerPage, parsed.TotalSize, recipients}, http.StatusOK, nil
}

// adminSwapdoodleNoteDetail is the JSON API - kept alongside the SSR page
// (adminSwapdoodleNotePage) specifically so local scripting against
// /admin/api/v1/... (and this endpoint) keeps working regardless of what
// the browser/app UI does - see project_revivetendo_dashboard_apache2 and
// project_relay_admin_android_webview memories.
func adminSwapdoodleNoteDetail(w http.ResponseWriter, r *http.Request) {
	dataID := strings.TrimPrefix(r.URL.Path, "/admin/spotpass-3ds/detail/")
	detail, status, err := fetchSwapdoodleNoteDetail(dataID)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":%q}`, err.Error())
		return
	}
	out, _ := json.Marshal(detail)
	w.Write(out)
}

// adminSwapdoodleThumbnail proxies account-proxy's internal per-page JPEG
// endpoint - path shape /admin/spotpass-3ds/thumbnail/{data_id}/{page}.
func adminSwapdoodleThumbnail(w http.ResponseWriter, r *http.Request) {
	suffix := strings.TrimPrefix(r.URL.Path, "/admin/spotpass-3ds/thumbnail/")
	thumbKey := "swapdoodle:thumb:" + suffix
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	if cached, ok := runtimeCacheGetBytes(context.Background(), thumbKey); ok {
		w.Write(cached)
		return
	}
	resp, err := http.Get("http://127.0.0.1:9191/internal/swapdoodle-thumbnail/" + suffix)
	if err != nil {
		http.Error(w, "internal request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK && len(data) > 0 {
		runtimeCacheSetBytes(context.Background(), thumbKey, data, 10*time.Minute)
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(data)
}

// adminSwapdoodleSend replicates PreparePostObjectV1 -> S3 upload ->
// CompletePostObjectV1 -> SendNotification server-side, matching the fields
// real Swapdoodle uploads use (see project_swapdoodle_spotpass_working
// memory): access_permission 4 (SpecifiedFriend), raw_flags 8
// (UseNotificationOnPost), data_type 1, upload_completed true.
func adminBans(w http.ResponseWriter, r *http.Request) {
	msg := r.URL.Query().Get("msg")
	data := struct {
		Bans []BannedUser
		Msg  string
	}{allBans(), msg}
	w.Header().Set("Content-Type", "text/html")
	bansTmpl.Execute(w, data)
}

func adminBanAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/bans/", http.StatusSeeOther)
		return
	}
	pidStr := r.FormValue("pid")
	reason := r.FormValue("reason")

	pid, err := strconv.ParseInt(pidStr, 10, 64)
	if err != nil || pid <= 0 {
		http.Redirect(w, r, "/rvt/admin/bans/?msg=Invalid+PID", http.StatusSeeOther)
		return
	}
	var reasonVal interface{}
	if reason != "" {
		reasonVal = reason
	}
	_, err = db.Exec(`INSERT INTO banned_users (pid, reason) VALUES ($1, $2) ON CONFLICT (pid) DO UPDATE SET reason = EXCLUDED.reason, created_at = NOW()`,
		pid, reasonVal)
	announceInvalidation("bans")
	if err != nil {
		log.Printf("ban insert: %v", err)
		http.Redirect(w, r, "/rvt/admin/bans/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/bans/?msg=User+banned", http.StatusSeeOther)
}

func adminBanRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/bans/", http.StatusSeeOther)
		return
	}
	pidStr := r.FormValue("pid")
	pid, err := strconv.ParseInt(pidStr, 10, 64)
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/bans/?msg=Invalid+PID", http.StatusSeeOther)
		return
	}
	db.Exec(`DELETE FROM banned_users WHERE pid = $1`, pid)
	announceInvalidation("bans")
	http.Redirect(w, r, "/rvt/admin/bans/?msg=User+unbanned", http.StatusSeeOther)
}

func adminClientCert(w http.ResponseWriter, r *http.Request) {
	cert, err := latestAdminCert()
	if err != nil || cert == nil {
		http.Error(w, "no cert available yet", 503)
		return
	}
	p12, err := certToP12([]byte(cert.CertPEM), []byte(cert.KeyPEM))
	if err != nil {
		log.Printf("certToP12: %v", err)
		http.Error(w, "p12 conversion failed", 500)
		return
	}
	w.Header().Set("Content-Type", "application/x-pkcs12")
	w.Header().Set("Content-Disposition", `attachment; filename="rvt-admin.p12"`)
	w.Write(p12)
}

func adminCertsRotate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/", http.StatusSeeOther)
		return
	}
	if err := rotateCert(); err != nil {
		log.Printf("manual rotate: %v", err)
		http.Redirect(w, r, "/rvt/admin/?msg=Rotation+failed:+"+err.Error(), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/?msg=New+cert+generated+—+re-download+client-cert.p12", http.StatusSeeOther)
}

// --- JSON admin API (for local scripting) ---
//
// Mirrors every existing HTML admin action as a JSON equivalent under
// /admin/api/v1/..., reusing the exact same underlying DB logic
// (allRedirects, allBans, etc.) so the two paths can't drift. All of
// these are wrapped in requireClientCert by their registration in main(),
// same as the HTML routes. GETs return {"ok":true,"data":...}; POSTs accept
// a JSON body (not form-urlencoded) and return {"ok":true} (plus "data" for
// add endpoints, so a caller can show the fresh list without a second round
// trip); errors return {"ok":false,"error":"..."} with a non-2xx status.
//
// Originally built for the native Android admin app - that app now embeds a
// WebView pointed at the HTML admin panel directly instead (see
// project_android_admin_app_webview memory), so this API's only consumer
// today is local admin scripting. Kept fully intact and documented
// (adminAPIDocs/apiDocsTmpl below, at /admin/api-docs/) specifically so it
// stays a stable, human-usable integration point regardless of what the
// browser/app UI does.

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

func writeJSONOK(w http.ResponseWriter, data interface{}) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "data": data})
}

func writeJSONOKNoData(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]interface{}{"ok": false, "error": message})
}

func requirePOST(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return false
	}
	return true
}

func apiV1Ping(w http.ResponseWriter, r *http.Request) {
	writeJSONOKNoData(w)
}

// --- API documentation page (/admin/api-docs/) ---
//
// A hand-written reference for the JSON API above, kept next to it so drift
// gets noticed - every method/path/field name here was read directly out of
// the apiV1* handlers and their request/response structs, not guessed.
var apiDocsTmpl = template.Must(template.New("api-docs").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Admin API Docs</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;color:#222;line-height:1.5}
h1{font-size:1.4rem}
h2{font-size:1.15rem;margin-top:2.5rem;padding-top:.5rem;border-top:1px solid #e4e4e7}
h3{font-size:1rem;margin:1.5rem 0 .4rem;display:flex;align-items:center;gap:.5rem;font-family:monospace}
a{color:#2563eb}
code,pre{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.85rem}
pre{background:#f8fafc;border:1px solid #e2e8f0;border-radius:6px;padding:.75rem 1rem;overflow-x:auto}
.note{background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.75rem 1rem;margin:1rem 0;font-size:.9rem}
.method{display:inline-block;padding:.1rem .5rem;border-radius:4px;font-size:.7rem;font-weight:700;font-family:system-ui,sans-serif}
.get{background:#dbeafe;color:#1e40af}
.post{background:#dcfce7;color:#166534}
table.toc{width:100%;border-collapse:collapse;font-size:.85rem;margin:1rem 0}
table.toc td{padding:.25rem .5rem;border-bottom:1px solid #f0f0f0}
dl{margin:.5rem 0}
dt{font-weight:600;font-size:.85rem;color:#444;margin-top:.5rem}
dd{margin:.15rem 0 0;font-size:.85rem;color:#555}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>Admin JSON API</h1>

<p>Every route below lives under <code>/admin/api/v1/</code> (reachable externally at <code>https://revivetendo-dashboard.nicochristmann.net/rvt/admin/api/v1/...</code>) plus two additional read-only routes under <code>/admin/spotpass-3ds/</code>. This is the same API the Android admin app used before it moved to embedding the HTML admin panel directly in a WebView - it's kept fully intact specifically so it stays a stable way to script things locally (curl, a Python script, etc.) regardless of what the browser/app UI looks like.</p>

<div class="note">
<strong>Authentication:</strong> every route here requires the same mTLS client certificate as the HTML admin panel (see <a href="/rvt/admin/client-cert.p12">Download client cert</a> on the admin home page). With curl:
<pre>curl --cert-type P12 --cert rvt-admin.p12: \
  https://revivetendo-dashboard.nicochristmann.net/rvt/admin/api/v1/ping</pre>
(trailing colon after the filename = empty PKCS12 password, matching how this cert is issued). If you'd rather use a separate cert/key pair, any client cert signed by this deployment's admin CA works the same way over plain HTTPS to relay-admin directly, without the Apache2 hop.
</div>

<div class="note">
<strong>Response envelope:</strong> every endpoint responds with JSON in one of two shapes - GETs and successful POSTs return <code>{"ok": true, "data": ...}</code> (POSTs that mutate a list return the fresh list as <code>data</code>, so you don't need a second round trip); anything that fails returns <code>{"ok": false, "error": "..."}</code> with a non-2xx status. POST bodies are JSON (<code>Content-Type</code> doesn't matter, only valid JSON does), never form-encoded.
</div>

<table class="toc">
<tr><td><a href="#meta">Meta</a></td><td>ping, game-titles, cert-status</td></tr>
<tr><td><a href="#redirects">Redirects</a></td><td>list, add, delete, toggle</td></tr>
<tr><td><a href="#bans">Bans</a></td><td>list, add, remove</td></tr>
<tr><td><a href="#access">Access levels</a></td><td>list, set, remove</td></tr>
<tr><td><a href="#sysmsg">SpotPass system messages</a></td><td>Wii U + 3DS, each: list, add, toggle, remove</td></tr>
<tr><td><a href="#swapdoodle">Swapdoodle notes</a></td><td>list, per-note detail, per-page thumbnail</td></tr>
</table>

<h2 id="meta">Meta</h2>

<h3><span class="method get">GET</span> /admin/api/v1/ping</h3>
<p>Liveness check.</p>
<dl><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h3><span class="method get">GET</span> /admin/api/v1/game-titles</h3>
<p>Display names for every game server ID actually in use on this deployment (referenced by a redirect or a recent request) - not the full list this codebase could ever support.</p>
<dl><dt>Response <code>data</code></dt><dd><code>{"1005A000": "Wii Sports Club", ...}</code> - object keyed by uppercase game_server_id; an ID this codebase has no friendly name for maps to itself.</dd></dl>

<h3><span class="method get">GET</span> /admin/api/v1/cert-status</h3>
<p>The currently-issued admin client cert's age/rotation schedule.</p>
<dl><dt>Response <code>data</code></dt><dd><code>{"issuedAt": "2026-...", "expiresAt": "2026-...", "daysUntilRotation": 12, "rotationDays": 25, "validDays": 30}</code> (RFC3339 timestamps)</dd></dl>

<h2 id="redirects">Redirects</h2>

<h3><span class="method get">GET</span> /admin/api/v1/redirects</h3>
<dl><dt>Response <code>data</code></dt><dd>array of <code>{id, type, address?, from_host, to_host, game_server_id?, port?, access_mode, enabled, created_at}</code> - <code>type</code> is <code>"iosu"</code> or <code>"dns"</code>; <code>?</code> fields are omitted when empty.</dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/redirects/add</h3>
<dl>
<dt>Body</dt><dd><code>{"type": "iosu"|"dns", "from_host": "...", "to_host": "...", "address"?: "...", "game_server_id"?: "...", "port"?: 1234}</code> - <code>type</code>, <code>from_host</code>, <code>to_host</code> are required.</dd>
<dt>Response <code>data</code></dt><dd>the fresh redirects list (same shape as GET).</dd>
</dl>

<h3><span class="method post">POST</span> /admin/api/v1/redirects/delete</h3>
<dl><dt>Body</dt><dd><code>{"id": 1}</code></dd><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/redirects/toggle</h3>
<dl><dt>Body</dt><dd><code>{"id": 1}</code> - flips <code>enabled</code>.</dd><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h2 id="bans">Bans</h2>

<h3><span class="method get">GET</span> /admin/api/v1/bans</h3>
<dl><dt>Response <code>data</code></dt><dd>array of <code>{pid, pnid?, reason?, created_at}</code></dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/bans/add</h3>
<dl><dt>Body</dt><dd><code>{"pid": 1234567890, "reason"?: "..."}</code> - upserts.</dd>
<dt>Response <code>data</code></dt><dd>the fresh ban list.</dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/bans/remove</h3>
<dl><dt>Body</dt><dd><code>{"pid": 1234567890}</code></dd><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h2 id="access">Access levels</h2>
<p>Grants elevated access (moderator/developer) to a PID.</p>

<h3><span class="method get">GET</span> /admin/api/v1/access</h3>
<dl><dt>Response <code>data</code></dt><dd>array of <code>{pid, pnid?, access_level, note?, updated_at}</code></dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/access/set</h3>
<dl><dt>Body</dt><dd><code>{"pid": 1234567890, "level": 2|3, "note"?: "..."}</code> - 2 = moderator, 3 = developer; upserts.</dd>
<dt>Response <code>data</code></dt><dd>the fresh access-level list.</dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/access/remove</h3>
<dl><dt>Body</dt><dd><code>{"pid": 1234567890}</code></dd><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h2 id="sysmsg">SpotPass system messages</h2>
<p>Wii U (<code>/spotpass-wiiu</code>) and 3DS (<code>/spotpass-3ds-sysmsg</code>) share the exact same request/response shape - listed once, routes differ only by that path segment.</p>

<h3><span class="method get">GET</span> /admin/api/v1/spotpass-wiiu <span style="font-weight:400;font-size:.8rem;color:#999">(or .../spotpass-3ds-sysmsg)</span></h3>
<dl><dt>Response <code>data</code></dt><dd>array of <code>{id, subject, body, title_id, high_priority, active, region?, created_at}</code></dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/spotpass-wiiu/add <span style="font-weight:400;font-size:.8rem;color:#999">(or .../spotpass-3ds-sysmsg/add)</span></h3>
<dl><dt>Body</dt><dd><code>{"subject": "...", "body": "...", "region"?: "USA"|"EUR"|"JPN"}</code> - subject and body are required; an unrecognized region is silently cleared rather than rejected. <code>title_id</code> is set automatically (fixed per platform - the real console substitutes its own region-specific self-ID at serve time).</dd>
<dt>Response <code>data</code></dt><dd>the fresh message list.</dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/spotpass-wiiu/toggle <span style="font-weight:400;font-size:.8rem;color:#999">(or .../spotpass-3ds-sysmsg/toggle)</span></h3>
<dl><dt>Body</dt><dd><code>{"id": 1}</code> - flips <code>active</code>.</dd><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h3><span class="method post">POST</span> /admin/api/v1/spotpass-wiiu/remove <span style="font-weight:400;font-size:.8rem;color:#999">(or .../spotpass-3ds-sysmsg/remove)</span></h3>
<dl><dt>Body</dt><dd><code>{"id": 1}</code></dd><dt>Response</dt><dd><code>{"ok": true}</code></dd></dl>

<h2 id="swapdoodle">Swapdoodle notes</h2>
<p>Read-only - there's no admin-triggered mutation, only real console traffic creates notes.</p>

<h3><span class="method get">GET</span> /admin/api/v1/spotpass-3ds</h3>
<dl><dt>Response <code>data</code></dt><dd>array of <code>{data_id, owner_pid, owner_pnid?, recipient_pid?, recipient_pnid?, size, upload_completed, read, created_at}</code> - one row per (note, notified recipient) pair, so a note sent to several friends appears as several rows.</dd></dl>

<h3><span class="method get">GET</span> /admin/spotpass-3ds/detail/{data_id}</h3>
<p style="font-size:.85rem;color:#999;margin-top:-.5rem">Not under <code>/api/v1/</code> - a newer, separate read endpoint, same auth.</p>
<dl><dt>Response <code>data</code></dt><dd><code>{"page_count": N, "points_per_page": [...], "total_size": bytes, "recipients": [{"pid": ..., "pnid"?: "..."}]}</code> - decodes the note's own content (LZ10-compressed BPK1 container) rather than reading the delivery table: <code>recipients</code> comes from the note's own embedded destination list, which can include recipients who haven't checked in yet and so have no row in the plain notes list above.</dd></dl>

<h3><span class="method get">GET</span> /admin/spotpass-3ds/thumbnail/{data_id}/{page}</h3>
<p style="font-size:.85rem;color:#999;margin-top:-.5rem">Not under <code>/api/v1/</code> - same auth, but responds <code>image/jpeg</code> directly, not the JSON envelope.</p>
<dl><dt>Response</dt><dd>the real JPEG thumbnail embedded in that page of the note. <code>page</code> is 0-indexed, up to <code>page_count - 1</code> from the detail endpoint above.</dd></dl>


</body>
</html>`))

func adminAPIDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	apiDocsTmpl.Execute(w, nil)
}

// usedGameServerIDs returns every distinct game_server_id actually
// configured as a redirect on THIS deployment, instead of every title this
// codebase has ever supported - keeps the game-picker dropdown scoped
// accordingly.
func usedGameServerIDs() []string {
	rows, err := db.Query(`
		SELECT DISTINCT UPPER(game_server_id) AS id FROM redirects
		WHERE game_server_id IS NOT NULL AND game_server_id != ''
		ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// apiV1GameTitles exposes display names for currently-used game server IDs
// only (see usedGameServerIDs) - falls back to the raw ID as its own label
// for a used ID this codebase doesn't have a friendly name for, so it still
// shows up as a pickable option rather than silently vanishing.
func apiV1GameTitles(w http.ResponseWriter, r *http.Request) {
	used := usedGameServerIDs()
	result := make(map[string]string, len(used))
	for _, id := range used {
		if name, ok := gameServerTitles[id]; ok {
			result[id] = name
		} else {
			result[id] = id
		}
	}
	writeJSONOK(w, result)
}

func apiV1CertStatus(w http.ResponseWriter, r *http.Request) {
	cert, err := latestAdminCert()
	if err != nil || cert == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "no cert available yet")
		return
	}
	expiresAt := cert.CreatedAt.Add(time.Duration(certValidDays) * 24 * time.Hour)
	writeJSONOK(w, map[string]interface{}{
		"issuedAt":          cert.CreatedAt.UTC().Format(time.RFC3339),
		"expiresAt":         expiresAt.UTC().Format(time.RFC3339),
		"daysUntilRotation": daysUntilRotation(cert),
		"rotationDays":      certRotationDays,
		"validDays":         certValidDays,
	})
}

// --- Redirects ---

func apiV1Redirects(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, allRedirects())
}

func apiV1RedirectsAdd(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		Type         string `json:"type"`
		Address      string `json:"address"`
		GameServerID string `json:"game_server_id"`
		Port         int    `json:"port"`
		FromHost     string `json:"from_host"`
		ToHost       string `json:"to_host"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.FromHost == "" || body.ToHost == "" || (body.Type != "iosu" && body.Type != "dns") {
		writeJSONError(w, http.StatusBadRequest, "type must be 'iosu' or 'dns'; from_host and to_host are required")
		return
	}
	var addrVal, gameVal, portVal interface{}
	if body.Address != "" {
		addrVal = body.Address
	}
	if body.GameServerID != "" {
		gameVal = body.GameServerID
	}
	if body.Port > 0 {
		portVal = body.Port
	}
	_, err := db.Exec(`INSERT INTO redirects (type, address, game_server_id, port, from_host, to_host) VALUES ($1, $2, $3, $4, $5, $6)`,
		body.Type, addrVal, gameVal, portVal, body.FromHost, body.ToHost)
	invalidateRedirectsCache()
	if err != nil {
		log.Printf("api redirects add: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSONOK(w, allRedirects())
}

func apiV1RedirectsDelete(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}
	db.Exec(`DELETE FROM redirects WHERE id = $1`, body.ID)
	invalidateRedirectsCache()
	writeJSONOKNoData(w)
}

func apiV1RedirectsToggle(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}
	db.Exec(`UPDATE redirects SET enabled = NOT enabled WHERE id = $1`, body.ID)
	invalidateRedirectsCache()
	writeJSONOKNoData(w)
}

// --- Bans ---

func apiV1Bans(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, allBans())
}

func apiV1BansAdd(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		PID    int64  `json:"pid"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid pid")
		return
	}
	var reasonVal interface{}
	if body.Reason != "" {
		reasonVal = body.Reason
	}
	_, err := db.Exec(`INSERT INTO banned_users (pid, reason) VALUES ($1, $2) ON CONFLICT (pid) DO UPDATE SET reason = EXCLUDED.reason, created_at = NOW()`,
		body.PID, reasonVal)
	announceInvalidation("bans")
	if err != nil {
		log.Printf("api bans add: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSONOK(w, allBans())
}

func apiV1BansRemove(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		PID int64 `json:"pid"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid pid")
		return
	}
	db.Exec(`DELETE FROM banned_users WHERE pid = $1`, body.PID)
	announceInvalidation("bans")
	writeJSONOKNoData(w)
}

// --- MK8 whitelist ---
//
// mk8-secure's redirect can be put in access_mode = "whitelist" (see
// setMK8AccessMode below): only PIDs in this list get redirected to our own
// instance, everyone else's nex_token request falls through to real Pretendo
// servers. Built for streamers who want a cheater-free MK8 lobby - rebuilt from
// scratch and scoped to MK8 only, not a revival of the shared whitelist system
// removed network-wide 2026-09-15 (see feedback_open_access_policy).

type MK8WhitelistEntry struct {
	PID     int64     `json:"pid"`
	PNID    string    `json:"pnid,omitempty"`
	Note    string    `json:"note,omitempty"`
	AddedAt time.Time `json:"added_at"`
}

func allMK8Whitelist() []MK8WhitelistEntry {
	rows, err := db.Query(`
		SELECT m.pid, COALESCE(p.pnid, ''), m.note, m.added_at
		FROM mk8_whitelist m
		LEFT JOIN pnid_cache p ON p.pid = m.pid
		ORDER BY m.added_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []MK8WhitelistEntry
	for rows.Next() {
		var e MK8WhitelistEntry
		rows.Scan(&e.PID, &e.PNID, &e.Note, &e.AddedAt)
		list = append(list, e)
	}
	if list == nil {
		list = []MK8WhitelistEntry{}
	}
	return list
}

// mk8AccessMode reads MK8's redirect row's current access_mode ("open" or
// "whitelist"), or "" if the row doesn't exist yet.
func mk8AccessMode() string {
	var mode string
	db.QueryRow(`SELECT access_mode FROM redirects WHERE UPPER(game_server_id) = '1010EB00' LIMIT 1`).Scan(&mode)
	return mode
}

func setMK8AccessMode(mode string) error {
	_, err := db.Exec(`UPDATE redirects SET access_mode = $1 WHERE UPPER(game_server_id) = '1010EB00'`, mode)
	return err
}

var mk8WhitelistTmpl = template.Must(template.New("mk8-whitelist").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>MK8 Whitelist — Revivetendo Dashboard Admin</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:800px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
table{width:100%;border-collapse:collapse;font-size:.9rem;margin:1rem 0 2rem}
th{text-align:left;border-bottom:2px solid #e4e4e7;padding:.5rem .75rem;color:#666;font-weight:600}
td{padding:.5rem .75rem;border-bottom:1px solid #f0f0f0}
.mono{font-family:monospace;font-size:.85rem}
form.inline{display:inline}
input[type=text]{padding:.4rem .6rem;border:1px solid #d4d4d8;border-radius:4px;font-size:.9rem}
button{padding:.4rem .9rem;border:1px solid #d4d4d8;border-radius:4px;background:#f4f4f5;cursor:pointer;font-size:.85rem}
button.danger{color:#991b1b;border-color:#fca5a5}
.msg{background:#eff6ff;border:1px solid #bfdbfe;color:#1e40af;padding:.5rem .9rem;border-radius:6px;margin-bottom:1rem;font-size:.875rem}
.badge{display:inline-block;padding:.2rem .5rem;border-radius:4px;font-size:.75rem;font-weight:600}
.on{background:#dcfce7;color:#166534}.off{background:#f4f4f5;color:#3f3f46}
</style>
</head>
<body>
<p><a href="/mk8-public/">← MK8 Dashboard</a></p>
<h1>MK8 Whitelist</h1>
<p style="color:#666;font-size:.9rem">
  Access mode: <span class="badge {{if eq .AccessMode "whitelist"}}on{{else}}off{{end}}">{{.AccessMode}}</span>
  {{if eq .AccessMode "whitelist"}}
  <form class="inline" method="post" action="/rvt/admin/mk8-whitelist/mode"><input type="hidden" name="mode" value="open"><button type="submit">Switch to open (anyone redirected)</button></form>
  {{else}}
  <form class="inline" method="post" action="/rvt/admin/mk8-whitelist/mode"><input type="hidden" name="mode" value="whitelist"><button type="submit">Switch to whitelist (only listed PIDs)</button></form>
  {{end}}
</p>
{{if .Msg}}<p class="msg">{{.Msg}}</p>{{end}}

<form method="post" action="/rvt/admin/mk8-whitelist/add" style="margin-bottom:1.5rem">
  <input type="text" name="pid" placeholder="PID or PNID" required>
  <input type="text" name="note" placeholder="Note (optional, e.g. streamer name)">
  <button type="submit">Add</button>
</form>

<table>
<tr><th>PNID</th><th>PID</th><th>Note</th><th>Added</th><th></th></tr>
{{range .Entries}}
<tr>
  <td>{{if .PNID}}<strong>@{{.PNID}}</strong>{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td class="mono">{{.PID}}</td>
  <td>{{.Note}}</td>
  <td class="mono" style="white-space:nowrap">{{.AddedAt.Format "2006-01-02 15:04"}} UTC</td>
  <td><form method="post" action="/rvt/admin/mk8-whitelist/remove"><input type="hidden" name="pid" value="{{.PID}}"><button type="submit" class="danger">Remove</button></form></td>
</tr>
{{end}}
</table>
{{if not .Entries}}<p style="color:#aaa;font-size:.9rem">Nobody whitelisted yet.</p>{{end}}
</body>
</html>`))

func adminMK8Whitelist(w http.ResponseWriter, r *http.Request) {
	data := struct {
		Entries    []MK8WhitelistEntry
		AccessMode string
		Msg        string
	}{allMK8Whitelist(), mk8AccessMode(), r.URL.Query().Get("msg")}
	w.Header().Set("Content-Type", "text/html")
	mk8WhitelistTmpl.Execute(w, data)
}

// resolvePIDOrPNID accepts either a numeric PID or a PNID (stripping a leading "@", and
// matching case-insensitively since staff will type names from memory) and returns the PID.
func resolvePIDOrPNID(input string) (int64, error) {
	input = strings.TrimSpace(input)
	if pid, err := strconv.ParseInt(input, 10, 64); err == nil && pid > 0 {
		return pid, nil
	}
	pnid := strings.TrimPrefix(input, "@")
	if pnid == "" {
		return 0, fmt.Errorf("empty")
	}
	var pid int64
	err := db.QueryRow(`SELECT pid FROM pnid_cache WHERE LOWER(pnid) = LOWER($1)`, pnid).Scan(&pid)
	if err != nil {
		return 0, fmt.Errorf("no PID found for PNID %q", pnid)
	}
	return pid, nil
}

func adminMK8WhitelistAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/", http.StatusSeeOther)
		return
	}
	pid, err := resolvePIDOrPNID(r.FormValue("pid"))
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	_, err = db.Exec(`INSERT INTO mk8_whitelist (pid, note) VALUES ($1, $2) ON CONFLICT (pid) DO UPDATE SET note = EXCLUDED.note`,
		pid, r.FormValue("note"))
	if err != nil {
		log.Printf("mk8 whitelist add: %v", err)
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=Added", http.StatusSeeOther)
}

func adminMK8WhitelistRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/", http.StatusSeeOther)
		return
	}
	pid, err := strconv.ParseInt(r.FormValue("pid"), 10, 64)
	if err != nil {
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=Invalid+PID", http.StatusSeeOther)
		return
	}
	db.Exec(`DELETE FROM mk8_whitelist WHERE pid = $1`, pid)
	http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=Removed", http.StatusSeeOther)
}

func adminMK8WhitelistSetMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/", http.StatusSeeOther)
		return
	}
	mode := r.FormValue("mode")
	if mode != "open" && mode != "whitelist" {
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=Invalid+mode", http.StatusSeeOther)
		return
	}
	if err := setMK8AccessMode(mode); err != nil {
		log.Printf("mk8 access mode: %v", err)
		http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=DB+error", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/admin/mk8-whitelist/?msg=Access+mode+set+to+"+mode, http.StatusSeeOther)
}

func apiV1MK8Whitelist(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, allMK8Whitelist())
}

func apiV1MK8WhitelistAdd(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		PID  int64  `json:"pid"`
		PNID string `json:"pnid"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	pid := body.PID
	if pid <= 0 && body.PNID != "" {
		var err error
		pid, err = resolvePIDOrPNID(body.PNID)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if pid <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid pid")
		return
	}
	_, err := db.Exec(`INSERT INTO mk8_whitelist (pid, note) VALUES ($1, $2) ON CONFLICT (pid) DO UPDATE SET note = EXCLUDED.note`,
		pid, body.Note)
	if err != nil {
		log.Printf("api mk8 whitelist add: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSONOK(w, allMK8Whitelist())
}

func apiV1MK8WhitelistRemove(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		PID int64 `json:"pid"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid pid")
		return
	}
	db.Exec(`DELETE FROM mk8_whitelist WHERE pid = $1`, body.PID)
	writeJSONOKNoData(w)
}

// --- Access levels ---

func apiV1Access(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, allAccessLevels())
}

func apiV1AccessSet(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		PID   int64  `json:"pid"`
		Level int    `json:"level"`
		Note  string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PID <= 0 || (body.Level != 2 && body.Level != 3) {
		writeJSONError(w, http.StatusBadRequest, "pid must be positive and level must be 2 or 3")
		return
	}
	_, err := db.Exec(`INSERT INTO account_access_levels (pid, access_level, note, updated_at) VALUES ($1, $2, $3, NOW())
		ON CONFLICT (pid) DO UPDATE SET access_level = EXCLUDED.access_level, note = EXCLUDED.note, updated_at = NOW()`,
		body.PID, body.Level, body.Note)
	if err != nil {
		log.Printf("api access set: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSONOK(w, allAccessLevels())
}

func apiV1AccessRemove(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		PID int64 `json:"pid"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid pid")
		return
	}
	db.Exec(`DELETE FROM account_access_levels WHERE pid = $1`, body.PID)
	writeJSONOKNoData(w)
}

// --- SpotPass system messages (Wii U + 3DS share the same shape/logic,
// just different tables via allWiiUSystemMessages/all3DSSystemMessages) ---

func addSystemMessage(table, subject, body, titleID, region string) error {
	subject = strings.TrimSpace(subject)
	body = strings.TrimSpace(body)
	if subject == "" || body == "" {
		return fmt.Errorf("subject and body are required")
	}
	region = strings.ToUpper(strings.TrimSpace(region))
	if region != "USA" && region != "EUR" && region != "JPN" {
		region = ""
	}
	_, err := db.Exec(fmt.Sprintf(`INSERT INTO %s (subject, body, title_id, high_priority, region, active) VALUES ($1, $2, $3, false, $4, true)`, table),
		subject, body, titleID, region)
	return err
}

func apiV1SpotpassWiiU(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, allWiiUSystemMessages())
}

func apiV1SpotpassWiiUAdd(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
		Region  string `json:"region"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// Fixed title_id (Wii U Home Menu) - see adminSpotpassWiiUAdd's comment:
	// account-proxy substitutes the requesting console's real region-specific
	// self-id at serve time, so this placeholder is intentionally constant.
	if err := addSystemMessage("wiiu_system_messages", body.Subject, body.Body, "000500101004d100", body.Region); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONOK(w, allWiiUSystemMessages())
}

func apiV1SpotpassWiiUToggle(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}
	db.Exec(`UPDATE wiiu_system_messages SET active = NOT active WHERE id = $1`, body.ID)
	writeJSONOKNoData(w)
}

func apiV1SpotpassWiiURemove(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}
	db.Exec(`DELETE FROM wiiu_system_messages WHERE id = $1`, body.ID)
	writeJSONOKNoData(w)
}

func apiV1Spotpass3DSSysMsg(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, all3DSSystemMessages())
}

func apiV1Spotpass3DSSysMsgAdd(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
		Region  string `json:"region"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := addSystemMessage("n3ds_system_messages", body.Subject, body.Body, "000400300000a102", body.Region); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONOK(w, all3DSSystemMessages())
}

func apiV1Spotpass3DSSysMsgToggle(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}
	db.Exec(`UPDATE n3ds_system_messages SET active = NOT active WHERE id = $1`, body.ID)
	writeJSONOKNoData(w)
}

func apiV1Spotpass3DSSysMsgRemove(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid id")
		return
	}
	db.Exec(`DELETE FROM n3ds_system_messages WHERE id = $1`, body.ID)
	writeJSONOKNoData(w)
}

// apiV1Spotpass3DSNotes is read-only, matching adminSwapdoodle - there is no
// admin-triggered mutation for Swap Doodle notes, only real console traffic
// creates them.
func apiV1Spotpass3DSNotes(w http.ResponseWriter, r *http.Request) {
	writeJSONOK(w, allSwapdoodleNotes())
}

// --- My Status (per-user page, web password auth) ---

// mySessionTTL matches how sessions effectively behaved before this was
// moved to runtimeCache (2026-09-17): the in-process sync.Map never expired
// entries on its own, only losing them on a process restart - which in
// practice logged every dashboard user out on every deploy.
//
// Login itself (2026-12-16) now goes through oauthIssueFirstPartyToken,
// which uses this same TTL - the my_session cookie's value is an OAuth
// access token tagged to the reserved "dashboard" client, not a bespoke
// session format, so there is one token mechanism, not two. See oauth.go.
//
// 7 days (shortened 2026-12-16 from 30) bounds how long a stolen my_session
// cookie or access token stays usable.
const mySessionTTL = 7 * 24 * time.Hour

func mySessionPID(r *http.Request) (int64, bool) {
	// MCP tools call the /my/ handlers in-process as the API key's account (mcpDispatch).
	if pid, ok := r.Context().Value(mcpPIDContextKey{}).(int64); ok {
		return pid, true
	}
	c, err := r.Cookie("my_session")
	if err != nil {
		return 0, false
	}
	data, ok := oauthLookupAccessToken(c.Value)
	if !ok {
		return 0, false
	}
	return data.PID, true
}

type myFriendEntry struct {
	PID           int64
	PNID          string
	MiiName       string
	IsOnline      bool
	TitleID       int64
	GameServerHex string
	LastOnline    sql.NullTime
}

type myLoginData struct {
	Error     string
	ErrorKey  string // i18n key of Error (translated in the browser)
	ErrorArgs string // JSON values for the key's {placeholders}
	HelpLink  string // shown under Error, e.g. the website's web password page
	HelpText  string
	HelpKey   string
	PNID      string
	// Next, when set, is where to send the browser after a successful
	// login instead of /rvt/my/ - used by /oauth/authorize to resume the
	// authorization request once the player has signed in. Only ever set
	// to a validated "/oauth/authorize?..." path (see oauthSafeNext), so
	// html/template's contextual auto-escaping of the query value here is
	// the only thing standing between this and an open redirect, which is
	// why that validation happens before Next is ever set, not after.
	Next string
}

// loginError is a login failure message with its i18n key.
type loginError struct {
	text, key, args string
}

var (
	errLoginRequired  = loginError{"PNID and password are required.", "err.required", ""}
	errLoginCase      = loginError{pnidCaseMismatchMessage, "err.case", ""}
	errLoginNotOn     = loginError{pnidNotOnRevivetendoMessage, "err.not_on", ""}
	errLoginNoPw      = loginError{"No web password is set for this account yet.", "err.no_password", ""}
	errLoginIncorrect = loginError{"Incorrect password.", "err.incorrect", ""}
	errLoginNoAccount = loginError{"Account not found in local database.", "err.no_account", ""}
)

// lockoutLoginError is webLockoutMessage with its i18n key and minutes.
func lockoutLoginError(left time.Duration) loginError {
	m := int(left.Round(time.Minute) / time.Minute)
	if m <= 1 {
		return loginError{webLockoutMessage(left), "err.locked1", ""}
	}
	return loginError{webLockoutMessage(left), "err.locked", fmt.Sprintf(`{"n":%d}`, m)}
}

type myStatusData struct {
	PID           int64
	PNID          string
	MiiName       string
	IsOnline      bool
	TitleID       int64
	GameServerHex string
	Friends       []myFriendEntry
	DiscordLinked bool
	// ShowWiiU is true only for accounts that have a Wii U (a Wii U credential or Friends
	// server login). Friends, online status and the auto-refresh all come from the Wii U
	// Friends server, so they are hidden entirely for everyone else (e.g. 3DS-only players).
	ShowWiiU bool
	// ShowWallet: the account has a linked 3DS and a RevivetendoCoin wallet.
	ShowWallet    bool
	WalletBalance int
}

// --- Discord Link page ---

var myDiscordTmpl = template.Must(template.New("my-discord").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="rvt-theme" content="off">
<title>Discord Link — Revivetendo</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:system-ui,sans-serif;background:#0f0f11;color:#e4e4e7;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:2rem}
.card{background:#18181b;border:1px solid #27272a;border-radius:12px;padding:2rem;max-width:480px;width:100%}
h1{font-size:1.4rem;margin-bottom:.5rem}
.sub{color:#71717a;font-size:.9rem;margin-bottom:1.5rem}
.code-box{background:#09090b;border:1px solid #27272a;border-radius:8px;padding:1rem 1.2rem;font-family:monospace;font-size:1.5rem;letter-spacing:.15em;text-align:center;color:#a78bfa;margin:1.2rem 0;user-select:all}
.expiry{color:#71717a;font-size:.82rem;text-align:center;margin-bottom:1.2rem}
.steps{list-style:none;counter-reset:s}
.steps li{counter-increment:s;padding:.6rem 0 .6rem 2.2rem;position:relative;color:#d4d4d8;font-size:.9rem;border-bottom:1px solid #27272a}
.steps li:last-child{border-bottom:none}
.steps li::before{content:counter(s);position:absolute;left:0;top:.55rem;background:#7c3aed;color:#fff;width:1.4rem;height:1.4rem;border-radius:50%;display:flex;align-items:center;justify-content:center;font-size:.75rem;font-weight:700}
.steps code{background:#27272a;padding:.1em .4em;border-radius:4px;font-family:monospace;color:#a78bfa}
.linked{background:#14532d;border:1px solid #16a34a;border-radius:8px;padding:.8rem 1rem;color:#86efac;font-size:.9rem;margin-bottom:1.2rem}
.btn{display:block;width:100%;padding:.7rem;margin-top:1.2rem;background:#7c3aed;color:#fff;border:none;border-radius:8px;font-size:.95rem;cursor:pointer;text-decoration:none;text-align:center}
.btn:hover{background:#6d28d9}
.btn-sm{display:inline-block;padding:.4rem .9rem;background:#27272a;color:#e4e4e7;border:none;border-radius:6px;font-size:.82rem;cursor:pointer;margin-top:.6rem;text-decoration:none}
.msg{background:#1e1b4b;border:1px solid #4338ca;border-radius:8px;padding:.8rem 1rem;color:#c7d2fe;font-size:.9rem;margin-bottom:1.2rem}
.presence{border:1px solid #27272a;border-radius:8px;padding:1rem;margin-bottom:1.2rem}
.presence h2{font-size:1rem;margin-bottom:.4rem}
.presence p{color:#a1a1aa;font-size:.88rem}
.presence .btn{margin-top:.8rem}
</style>
</head>
<body data-i18n-page-title="disc.title">
<div class="card">
  <h1 data-i18n="disc.h1">Discord Link</h1>
  <p class="sub" data-i18n="disc.sub">Link your PNID to Discord to reset your web password from the bot, and (with a Wii U) to receive WiiU Chat call notifications via DM.</p>
  {{if .Msg}}<div class="msg"{{with msgKey .Msg}} data-i18n="{{.}}"{{end}}>{{.Msg}}</div>{{end}}
  {{if .LinkedDiscordID}}
  <div class="linked">✅ <span data-i18n="disc.linked">Your account is linked to Discord user ID</span> <strong>{{.LinkedDiscordID}}</strong></div>
  {{if .PresenceConfigured}}
  <div class="presence">
    <h2 data-i18n="disc.rp">Rich Presence</h2>
    {{if .PresenceOn}}
    <p data-i18n="disc.rp_on">On: while your console is online on Revivetendo, your Discord profile shows the game you're playing.</p>
    <form method="post" action="/rvt/my/discord/presence/unlink"><button class="btn-sm" type="submit" data-i18n="disc.rp_turn_off">Turn off</button></form>
    {{else}}
    <p data-i18n="disc.rp_off">Show the game you're playing on Revivetendo on your Discord profile. Sign in to Discord with the account linked above.</p>
    <form method="post" action="/rvt/my/discord/presence/start"><button class="btn" type="submit" data-i18n="disc.rp_turn_on">Turn on Rich Presence</button></form>
    {{end}}
  </div>
  {{end}}
  {{end}}
  <p style="color:#a1a1aa;font-size:.88rem;margin-bottom:.8rem"><span data-i18n="disc.signed_in">Signed in as</span> <strong>{{.PNID}}</strong></p>
  <div class="code-box">{{.Code}}</div>
  <p class="expiry"><span data-i18n="disc.expires">Expires in</span> {{.ExpiresIn}} · <a href="/rvt/my/discord" style="color:#a78bfa" data-i18n="disc.refresh">Refresh</a></p>
  <ol class="steps">
    <li data-i18n="disc.step1">Join the Revivetendo Discord server</li>
    <li><span data-i18n="disc.step2">Run the slash command:</span><br><code>/link_pnid {{.Code}}</code></li>
    <li data-i18n="disc.step3">Done! You can now use <code>/reset_web_password</code>, and Wii U owners get call notifications as Discord DMs.</li>
  </ol>
  <a class="btn-sm" href="/rvt/user" data-i18n="user.back_landing">← Back to the dashboard</a>
  <a class="btn-sm" href="/rvt/my/logout" style="margin-left:.4rem" data-i18n="nav.signout">Sign out</a>
</div>
</body>
</html>`))

type myDiscordData struct {
	PNID               string
	Code               string
	ExpiresIn          string
	LinkedDiscordID    string
	PresenceConfigured bool
	PresenceOn         bool
	Msg                string
}

// discordIDForPNID returns the Discord user linked to a PNID, from either the Wii U
// or the 3DS credential row (empty when not linked).
func discordIDForPNID(pnid string) string {
	var id string
	db.QueryRow(`SELECT COALESCE(NULLIF(w.discord_id,''), n.discord_id, '')
		FROM (SELECT $1::text AS u) x
		LEFT JOIN wii_devices w ON w.username = x.u
		LEFT JOIN n3ds_devices n ON n.username = x.u`, pnid).Scan(&id)
	return id
}

func myDiscordHandler(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}

	// Look up PNID and current Discord link.
	// pnid_cache is the canonical PID->PNID map (nex_accounts.username can be a numeric
	// string, and 3DS-only accounts have no nex_accounts row at all).
	var pnid string
	db.QueryRow(`SELECT COALESCE(NULLIF(pnid,''), '') FROM pnid_cache WHERE pid = $1`, pid).Scan(&pnid)
	discordID := discordIDForPNID(pnid)
	if pnid == "" {
		http.Error(w, "account not found", http.StatusInternalServerError)
		return
	}

	code, expiresAt := discordLinkCode(pnid)
	remaining := time.Until(expiresAt).Round(time.Second)
	mins := int(remaining.Minutes())
	secs := int(remaining.Seconds()) % 60
	expiresIn := fmt.Sprintf("%d:%02d", mins, secs)

	myDiscordTmpl.Execute(w, myDiscordData{
		PNID:               pnid,
		Code:               code,
		ExpiresIn:          expiresIn,
		LinkedDiscordID:    discordID,
		PresenceConfigured: discordPresenceConfigured(),
		PresenceOn:         discordID != "" && discordPresenceEnabled(pid),
		Msg:                r.URL.Query().Get("msg"),
	})
}

// discordLinkCode returns the PNID's pending /link_pnid code, creating a fresh
// one (valid 10 minutes) when there is none.
func discordLinkCode(pnid string) (string, time.Time) {
	db.Exec(`DELETE FROM discord_link_codes WHERE pnid = $1 AND expires_at <= now()`, pnid)

	var code string
	var expiresAt time.Time
	db.QueryRow(`SELECT code, expires_at FROM discord_link_codes WHERE pnid = $1`, pnid).Scan(&code, &expiresAt)

	if code == "" {
		b := make([]byte, 8)
		rand.Read(b)
		code = strings.ToUpper(hex.EncodeToString(b))
		expiresAt = time.Now().Add(10 * time.Minute)
		db.Exec(`INSERT INTO discord_link_codes (code, pnid, expires_at) VALUES ($1, $2, $3)`, code, pnid, expiresAt)
	}
	return code, expiresAt
}

var myLoginTmpl = template.Must(template.New("my-login").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>My Status — Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:400px;margin:4rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem;margin-bottom:.2rem}
p.sub{color:#666;font-size:.875rem;margin-top:0;margin-bottom:2rem}
.error{background:#fee2e2;border:1px solid #fca5a5;color:#991b1b;border-radius:6px;padding:.6rem 1rem;margin-bottom:1rem;font-size:.875rem}
label{display:block;font-size:.8rem;font-weight:600;color:#555;margin-bottom:.3rem;margin-top:1rem}
input{width:100%;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.5rem .75rem;font:inherit}
input:focus{outline:none;border-color:#6366f1;box-shadow:0 0 0 2px rgba(99,102,241,.15)}
button.submit{margin-top:1.5rem;width:100%;background:#6366f1;color:#fff;border:none;border-radius:6px;padding:.65rem;font:inherit;cursor:pointer}
button.submit:hover{background:#4f46e5}
.hint{font-size:.8rem;color:#888;margin-top:2rem;text-align:center}
</style>
</head>
<body data-i18n-page-title="login.title">
<p><a href="/" data-i18n="common.back">← Back</a></p>
<h1 data-i18n="land.my">My Status</h1>
<p class="sub" data-i18n="login.sub">Sign in with your PNID and web password.</p>
{{if .Error}}<div class="error"><span data-i18n="{{.ErrorKey}}"{{if .ErrorArgs}} data-i18n-args="{{.ErrorArgs}}"{{end}}>{{.Error}}</span>{{if .HelpLink}}<br><a href="{{.HelpLink}}" data-i18n="{{.HelpKey}}">{{.HelpText}}</a>{{end}}</div>{{end}}
<form method="post" action="/rvt/my/login{{if .Next}}?next={{.Next}}{{end}}">
  <label for="pnid">PNID</label>
  <input id="pnid" type="text" name="pnid" autocomplete="username" value="{{.PNID}}" required>
  <label for="password" data-i18n="login.password">Web Password</label>
  <input id="password" type="password" name="password" autocomplete="current-password" required>
  <button class="submit" type="submit" data-i18n="login.submit">Sign in</button>
</form>
<p class="hint" data-i18n="login.hint">No web password yet? <a href="https://revivetendo.nicochristmann.net/web-password.html">Here is how to set one</a>.</p>
</body>
</html>`))

var myStatusTmpl = template.Must(template.New("my-status").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>My Status — Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:620px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem;margin-bottom:1.5rem}
.me{display:flex;align-items:center;gap:1rem;background:#f8fafc;border:1px solid #e2e8f0;border-radius:10px;padding:1rem 1.25rem;margin-bottom:2rem}
.mii{width:52px;height:52px;border-radius:50%;background:#e2e8f0;object-fit:cover}
.me-info{flex:1;min-width:0}
.me-name{font-weight:700;font-size:1rem}
.me-pnid{font-size:.8rem;color:#888;margin-top:.1rem}
.status-line{display:flex;align-items:center;gap:.4rem;margin-top:.4rem;font-size:.85rem}
.dot{width:8px;height:8px;border-radius:50%;flex-shrink:0}
.dot-on{background:#22c55e}.dot-off{background:#d1d5db}
.game{color:#555}
h2{font-size:.95rem;color:#666;font-weight:600;margin-bottom:.75rem;margin-top:0}
table{width:100%;border-collapse:collapse;font-size:.9rem}
th{text-align:left;border-bottom:1px solid #e4e4e7;padding:.4rem .6rem;color:#888;font-size:.8rem;font-weight:600}
td{padding:.5rem .6rem;border-bottom:1px solid #f4f4f5;vertical-align:middle}
tr:last-child td{border-bottom:none}
.friend-mii{width:30px;height:30px;border-radius:50%;background:#e2e8f0;object-fit:cover}
.badge-on{display:inline-block;color:#166534;background:#dcfce7;border-radius:999px;padding:.15rem .55rem;font-size:.75rem;font-weight:600}
.badge-off{display:inline-block;color:#666;background:#f4f4f5;border-radius:999px;padding:.15rem .55rem;font-size:.75rem}
.empty{color:#aaa;font-size:.875rem;padding:.5rem 0}
.nav{display:flex;align-items:center;gap:.5rem;margin-bottom:1.5rem;font-size:.875rem}
.nav a{color:#2563eb}
form.logout-form{display:inline;margin:0}
button.logout-btn{background:none;border:none;color:#dc2626;font-size:.875rem;cursor:pointer;padding:0;text-decoration:underline}
.refresh{font-size:.75rem;color:#aaa;margin-left:auto}
.btn-verify{background:#6366f1;color:#fff;border:none;border-radius:6px;padding:.35rem .8rem;font-size:.8rem;font:inherit;cursor:pointer}
.btn-verify:hover{background:#4f46e5}
</style>
</head>
<body data-i18n-page-title="my.title">
<div class="nav" data-lang-slot>
  <a href="/rvt/user" data-i18n="user.back_landing">← Back to the dashboard</a>
  <span style="color:#d1d5db">|</span>
  <form class="logout-form" method="post" action="/rvt/my/logout">
    <button class="logout-btn" type="submit" data-i18n="nav.signout">Sign out</button>
  </form>
  {{if .ShowWiiU}}<span class="refresh" id="refresh-label" data-i18n="my.refresh" data-i18n-args='{"n":30}'>refreshes in 30s</span>{{end}}
</div>
<h1 data-i18n="land.my">My Status</h1>
{{if .DiscordLinked}}<p class="sub" style="margin:-.3rem 0 .8rem"><a href="/rvt/my/discord" data-i18n="my.discord_linked">✓ Discord linked</a></p>{{end}}
<div class="me">
  <img class="mii" src="https://sos-de-fra-1.exo.io/olv-data/mii/{{.PID}}/normal_face.png" alt="" onerror="this.style.display='none'">
  <div class="me-info">
    <div class="me-name">{{if .MiiName}}{{.MiiName}}{{else}}{{.PNID}}{{end}}</div>
    <div class="me-pnid">@{{.PNID}}</div>
    {{if .ShowWiiU}}
    <div class="status-line">
      <span class="dot {{if .IsOnline}}dot-on{{else}}dot-off{{end}}"></span>
      {{if .IsOnline}}<span data-i18n="my.online">Online</span>{{with resolveGameName .TitleID .GameServerHex}} · <span class="game">{{.}}</span>{{end}}{{else}}<span data-i18n="my.offline">Offline</span>{{end}}
    </div>
    {{end}}
  </div>
</div>
{{if .ShowWallet}}
<div class="me">
  <div class="me-info">
    <div class="me-name">{{.WalletBalance}} RevivetendoCoin</div>
    <div class="me-pnid" data-i18n="my.wallet">Badge Arcade wallet · <a href="/rvt/my/patreon">manage coins</a></div>
  </div>
</div>
{{end}}
{{if .ShowWiiU}}
<h2><span data-i18n="my.friends">Friends</span> ({{len .Friends}})</h2>
{{if .Friends}}
<table>
<tr><th></th><th data-i18n="my.col_name">Name</th><th>PNID</th><th data-i18n="my.col_status">Status</th><th data-i18n="stats.game">Game</th><th data-i18n="my.col_last">Last Online</th></tr>
{{range .Friends}}
<tr>
  <td style="width:38px;padding-right:0">
    <img class="friend-mii" src="https://sos-de-fra-1.exo.io/olv-data/mii/{{.PID}}/normal_face.png" alt="" onerror="this.style.display='none'">
  </td>
  <td>{{if .MiiName}}{{.MiiName}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td style="font-size:.8rem;color:#888">@{{.PNID}}</td>
  <td>{{if .IsOnline}}<span class="badge-on" data-i18n="my.online">Online</span>{{else}}<span class="badge-off" data-i18n="my.offline">Offline</span>{{end}}</td>
  <td style="font-size:.85rem">{{with resolveGameName .TitleID .GameServerHex}}{{.}}{{else}}<span style="color:#aaa">—</span>{{end}}</td>
  <td style="font-size:.8rem;color:#aaa">{{if .LastOnline.Valid}}{{localTime .LastOnline.Time "match"}}{{else}}—{{end}}</td>
</tr>
{{end}}
</table>
{{else}}<p class="empty" data-i18n="my.no_friends">No friends yet.</p>{{end}}
{{end}}
{{if .ShowWiiU}}<script>
var countdown = 30;
function tick() {
  countdown--;
  if (countdown <= 0) { location.reload(); return; }
  document.getElementById('refresh-label').textContent = I18N.fill(I18N.t('my.refresh', 'refreshes in {n}s'), {n: countdown});
}
setInterval(tick, 1000);
</script>{{end}}
` + localTimeScript + `
</body>
</html>`))

func myHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/my/" {
		http.NotFound(w, r)
		return
	}
	pid, ok := mySessionPID(r)
	if !ok {
		w.Header().Set("Content-Type", "text/html")
		myLoginTmpl.Execute(w, myLoginData{})
		return
	}

	myKickFriendSync(pid)
	w.Header().Set("Content-Type", "text/html")
	myStatusTmpl.Execute(w, loadMyStatus(pid))
}

// myKickFriendSync kicks off a fresh Pretendo sync in the background, rate-limited
// to once per minute. External friends' online status will be up to date on the
// next 30-second auto-refresh.
// 2026-09-17: moved to runtimeCache - the key's own TTL IS the rate limit
// (its mere existence means "synced within the last minute"), so there's
// no need to store/compare a timestamp manually. Also now survives
// restarts instead of every restart resetting everyone's rate limit.
func myKickFriendSync(pid int64) {
	const syncInterval = 60 * time.Second
	if !myCanSyncFriends(pid) {
		return
	}
	syncCtx := context.Background()
	if _, ok := runtimeCacheGet(syncCtx, "mysync:"+strconv.FormatInt(pid, 10)); !ok {
		runtimeCacheSet(syncCtx, "mysync:"+strconv.FormatInt(pid, 10), "1", syncInterval)
		go func() {
			resp, err := http.Post("http://127.0.0.1:9191/internal/sync/"+strconv.FormatInt(pid, 10), "", nil)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
}

func myCanSyncFriends(pid int64) bool {
	var ok bool
	db.QueryRow(`SELECT EXISTS(SELECT 1 FROM nex_accounts WHERE pid = $1 AND friends_nex_password IS NOT NULL AND last_auth_host IS NOT NULL)`, pid).Scan(&ok)
	return ok
}

// loadMyStatus is the account's My Status data (also served over MCP).
func loadMyStatus(pid int64) myStatusData {
	var pnid, miiName, gameServerHex string
	var isOnline bool
	var titleID int64
	db.QueryRow(`
		SELECT COALESCE(NULLIF(p.pnid,''), ''), COALESCE(NULLIF(s.mii_name,''), NULLIF(m.mii_name,''), ''),
		       (s.is_online IS TRUE),
		       COALESCE(s.presence_title_id, 0),
		       COALESCE(LPAD(UPPER(TO_HEX(NULLIF(s.presence_game_server_id, 0))), 8, '0'), '')
		FROM pnid_cache p
		LEFT JOIN user_settings s ON s.pid = p.pid
		LEFT JOIN mii_names m ON m.pid = p.pid
		WHERE p.pid = $1`, pid).Scan(&pnid, &miiName, &isOnline, &titleID, &gameServerHex)

	var hasWiiUCert, has3DS bool
	db.QueryRow(`SELECT EXISTS(SELECT 1 FROM wii_devices WHERE username = $1 AND device_cert != '')`, pnid).Scan(&hasWiiUCert)
	db.QueryRow(`SELECT EXISTS(SELECT 1 FROM n3ds_devices WHERE username = $1)`, pnid).Scan(&has3DS)
	showWiiU := myCanSyncFriends(pid) || hasWiiUCert
	var walletBalance int
	showWallet := false
	if has3DS {
		if err := db.QueryRow(`SELECT balance FROM coin_wallets WHERE pid = $1`, pid).Scan(&walletBalance); err == nil {
			showWallet = true
		}
	}

	rows, err := db.Query(`
		SELECT f.friend_pid,
		       COALESCE(NULLIF(p.pnid,''), NULLIF(f.friend_nnid,''), ''),
		       COALESCE(NULLIF(s.mii_name,''), NULLIF(f.mii_name,''), NULLIF(m.mii_name,''), ''),
		       ((s.is_online IS TRUE) OR f.is_online IS TRUE),
		       COALESCE(NULLIF(s.presence_title_id, 0), NULLIF(f.title_id, 0), 0),
		       COALESCE(LPAD(UPPER(TO_HEX(NULLIF(f.game_server_id, 0))), 8, '0'), ''),
		       GREATEST(s.last_online_at, f.last_online)
		FROM pretendo_friends f
		LEFT JOIN pnid_cache p ON p.pid = f.friend_pid
		LEFT JOIN user_settings s ON s.pid = f.friend_pid
		LEFT JOIN mii_names m ON m.pid = f.friend_pid
		WHERE f.owner_pid = $1
		ORDER BY (s.is_online IS TRUE OR f.is_online IS TRUE) DESC, f.friend_pid`, pid)
	var friends []myFriendEntry
	if err != nil {
		log.Printf("[my] friends query error for pid=%d: %v", pid, err)
	} else {
		defer rows.Close()
		for rows.Next() {
			var f myFriendEntry
			if err := rows.Scan(&f.PID, &f.PNID, &f.MiiName, &f.IsOnline, &f.TitleID, &f.GameServerHex, &f.LastOnline); err != nil {
				log.Printf("[my] scan error: %v", err)
			} else {
				friends = append(friends, f)
			}
		}
	}

	discordID := discordIDForPNID(pnid)

	return myStatusData{
		PID:           pid,
		PNID:          pnid,
		MiiName:       miiName,
		IsOnline:      isOnline,
		TitleID:       titleID,
		GameServerHex: gameServerHex,
		Friends:       friends,
		DiscordLinked: discordID != "",
		ShowWiiU:      showWiiU,
		ShowWallet:    showWallet,
		WalletBalance: walletBalance,
	}
}

func myLoginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/my/", http.StatusSeeOther)
		return
	}
	pnid := strings.TrimSpace(r.FormValue("pnid"))
	password := r.FormValue("password")
	next := oauthSafeNext(r.URL.Query().Get("next"))

	render := func(d myLoginData) {
		d.PNID = pnid
		d.Next = next
		w.Header().Set("Content-Type", "text/html")
		myLoginTmpl.Execute(w, d)
	}
	fail := func(e loginError) {
		render(myLoginData{Error: e.text, ErrorKey: e.key, ErrorArgs: e.args})
	}

	if pnid == "" || password == "" {
		fail(errLoginRequired)
		return
	}

	if left := webPasswordLocked(pnid); left > 0 {
		fail(lockoutLoginError(left))
		return
	}

	if canonicalPNID(pnid) != pnid {
		fail(errLoginCase)
		return
	}
	storedHash := webPasswordHash(pnid)
	if storedHash == "" {
		if !pnidOnRevivetendo(pnid) {
			render(myLoginData{Error: errLoginNotOn.text, ErrorKey: errLoginNotOn.key,
				HelpLink: revivetendoGuideURL, HelpText: "How to connect to Revivetendo", HelpKey: "help.connect"})
			return
		}
		render(myLoginData{Error: errLoginNoPw.text, ErrorKey: errLoginNoPw.key,
			HelpLink: webPasswordHelpURL, HelpText: "How to set your web password", HelpKey: "help.webpw"})
		return
	}

	h := sha256.Sum256([]byte(password))
	if hex.EncodeToString(h[:]) != storedHash {
		if webPasswordFailed(pnid) {
			log.Printf("[my] %q locked for %s after %d wrong web passwords", pnid, webPasswordLockout, webPasswordMaxFails)
			fail(lockoutLoginError(webPasswordLockout))
			return
		}
		fail(errLoginIncorrect)
		return
	}
	webPasswordSucceeded(pnid)

	pid, err := pidForPNID(pnid)
	if err != nil || pid == 0 {
		fail(errLoginNoAccount)
		return
	}

	token := oauthIssueFirstPartyToken(pid)
	http.SetCookie(w, &http.Cookie{
		Name:  "my_session",
		Value: token,
		// /rvt/ (not /rvt/my/): /oauth/authorize also needs to read this
		// cookie via mySessionPID to recognize an already-logged-in
		// dashboard user before showing its own login form.
		Path:     "/rvt/",
		HttpOnly: true,
		MaxAge:   86400 * 7,
	})
	if next != "" {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/rvt/my/", http.StatusSeeOther)
}

func myLogoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/my/", http.StatusSeeOther)
		return
	}
	if c, err := r.Cookie("my_session"); err == nil {
		oauthRevokeToken(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:   "my_session",
		Value:  "",
		Path:   "/rvt/",
		MaxAge: -1,
	})
	http.Redirect(w, r, "/rvt/my/", http.StatusSeeOther)
}

// --- My Account (change password, MCP API key) ---

var myAccountTmpl = template.Must(template.New("my-account").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>My Account — Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:400px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem;margin-bottom:1.5rem}
.nav{display:flex;align-items:center;gap:.5rem;margin-bottom:1.5rem;font-size:.875rem}
.nav a{color:#2563eb}
form.logout-form{display:inline;margin:0}
button.logout-btn{background:none;border:none;color:#dc2626;font-size:.875rem;cursor:pointer;padding:0;text-decoration:underline}
.error{background:#fee2e2;border:1px solid #fca5a5;color:#991b1b;border-radius:6px;padding:.6rem 1rem;margin-bottom:1rem;font-size:.875rem}
.success{background:#dcfce7;border:1px solid #86efac;color:#166534;border-radius:6px;padding:.6rem 1rem;margin-bottom:1rem;font-size:.875rem}
label{display:block;font-size:.8rem;font-weight:600;color:#555;margin-bottom:.3rem;margin-top:1rem}
input{width:100%;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.5rem .75rem;font:inherit}
input:focus{outline:none;border-color:#6366f1;box-shadow:0 0 0 2px rgba(99,102,241,.15)}
button.submit{margin-top:1.5rem;width:100%;background:#6366f1;color:#fff;border:none;border-radius:6px;padding:.65rem;font:inherit;cursor:pointer}
button.submit:hover{background:#4f46e5}
h2{font-size:1.05rem;margin:2.5rem 0 .4rem;padding-top:1.5rem;border-top:1px solid #e5e7eb}
p.hint{font-size:.85rem;color:#555;margin:.3rem 0}
input[readonly]{background:#f9fafb;font-family:ui-monospace,monospace;font-size:.85rem}
button.secondary{margin-top:1rem;width:100%;background:#fff;color:#dc2626;border:1px solid #fca5a5;border-radius:6px;padding:.6rem;font:inherit;cursor:pointer}
button.secondary:hover{background:#fef2f2}
label.check{display:flex;align-items:center;gap:.5rem;font-size:.9rem;font-weight:normal;color:#222}
label.check input{width:auto}
</style>
</head>
<body data-i18n-page-title="acct.title">
<div class="nav" data-lang-slot>
  <a href="/rvt/user" data-i18n="user.back_landing">← Back to the dashboard</a>
  <span style="color:#d1d5db">|</span>
  <form class="logout-form" method="post" action="/rvt/my/logout">
    <button class="logout-btn" type="submit" data-i18n="nav.signout">Sign out</button>
  </form>
</div>
<h1 data-i18n="acct.h1">My Account</h1>
{{if .Error}}<div class="error" data-i18n="{{.Key}}">{{.Error}}</div>{{end}}
{{if .Success}}<div class="success" data-i18n="{{.Key}}">{{.Success}}</div>{{end}}
<form method="post" action="/rvt/my/account">
  <label for="current_password" data-i18n="acct.current">Current Web Password</label>
  <input id="current_password" type="password" name="current_password" autocomplete="current-password" required>
  <label for="new_password" data-i18n="acct.new">New Web Password</label>
  <input id="new_password" type="password" name="new_password" autocomplete="new-password" minlength="8" required>
  <label for="confirm_password" data-i18n="acct.confirm">Confirm New Password</label>
  <input id="confirm_password" type="password" name="confirm_password" autocomplete="new-password" minlength="8" required>
  <button class="submit" type="submit" data-i18n="acct.submit">Change Password</button>
</form>
<h2 id="api-key" data-i18n="acct.api_h2">AI Tools (MCP)</h2>
<p class="hint" data-i18n="acct.api_desc">Connect AI assistants that support MCP to your Revivetendo account: status, friends, Badge Arcade creations, Revivetendo TV uploads and more. Send the key as a Bearer token in the Authorization header.</p>
<p class="hint"><a href="/rvt/my/ai-tools" data-i18n="acct.api_setup">Setup instructions for Claude, Cursor, VS Code and more →</a></p>
<label for="mcp_url" data-i18n="acct.api_endpoint">MCP Endpoint</label>
<input id="mcp_url" type="text" readonly value="/rvt/my/mcp" onfocus="this.select()">
<script>document.getElementById('mcp_url').value=location.origin+'/rvt/my/mcp'</script>
<label for="api_key" data-i18n="acct.api_label">API Key</label>
{{if .NewAPIKey}}<input id="api_key" type="text" readonly value="{{.NewAPIKey}}" onfocus="this.select()">
<p class="hint" data-i18n="acct.api_copy">Copy this key now, it will not be shown again.</p>
{{else if .APIKeyPrefix}}<input id="api_key" type="text" readonly value="{{.APIKeyPrefix}}…">
{{else}}<input id="api_key" type="text" readonly value="" placeholder="No API key yet" data-i18n-placeholder="acct.api_none">
{{end}}<form method="post" action="/rvt/my/account/api-key"{{if .APIKeyPrefix}} onsubmit="return confirm(I18N.t('acct.api_confirm','Reset your API key? Tools using the old key will stop working.'))"{{end}}>
  {{if .APIKeyPrefix}}<button class="secondary" type="submit" data-i18n="acct.api_reset">Reset API Key</button>
  {{else}}<button class="submit" type="submit" data-i18n="acct.api_generate">Generate API Key</button>{{end}}
</form>
<h2 id="sharing" data-i18n="acct.ov_h2">Online Status Sharing</h2>
<p class="hint" data-i18n="acct.ov_desc">The WSC stream overlay shows your Wii Sports Club session and an event log. Add it to OBS as a Browser Source.</p>
{{if .PNID}}<label for="overlay_url" data-i18n="acct.ov_url">Overlay URL</label>
<input id="overlay_url" type="text" readonly value="/wsc-public/overlay?pnid={{.PNID}}" onfocus="this.select()">
<script>(function(e){e.value=location.origin+e.value})(document.getElementById('overlay_url'))</script>
{{end}}<form method="post" action="/rvt/my/account/sharing">
  <label class="check"><input type="checkbox" name="overlay_online" value="1"{{if .OverlayOnline}} checked{{end}}> <span data-i18n="acct.ov_online">Show on the stream overlay when my Wii U goes online or offline</span></label>
  <p class="hint" data-i18n="acct.ov_online_hint">Anyone who knows your PNID can then see whether your Wii U is online.</p>
  <label class="check"><input type="checkbox" name="public_list" value="1"{{if .PublicList}} checked{{end}}> <span data-i18n="acct.ov_public">List me on the public Who's Online page</span></label>
  <p class="hint"><span data-i18n="acct.ov_public_hint">Shows your Mii, PNID, whether you are online and which game you are playing to everyone.</span> <a href="/rvt/online/" data-i18n="acct.ov_public_link">Who's Online →</a></p>
  <button class="submit" type="submit" data-i18n="acct.ov_save">Save Sharing Settings</button>
</form>
</body>
</html>`))

type myAccountData struct {
	Error   string
	Success string
	Key     string // i18n key of Error or Success

	APIKeyPrefix string // start of the current MCP key, "" when there is none
	NewAPIKey    string // the full key, only right after a reset

	PNID          string // for the stream overlay link
	OverlayOnline bool   // the stream overlay may show the Wii U's online state
	PublicList    bool   // listed on the public Who's Online page
}

// renderMyAccount fills in the account's MCP key state and renders the page.
func renderMyAccount(w http.ResponseWriter, pid int64, d myAccountData) {
	if d.APIKeyPrefix == "" {
		d.APIKeyPrefix = mcpKeyPrefix(pid)
	}
	d.PNID, _ = pnidForPID(pid)
	d.OverlayOnline, d.PublicList = presenceSharing(pid)
	w.Header().Set("Content-Type", "text/html")
	myAccountTmpl.Execute(w, d)
}

func myAPIKeyResetHandler(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/rvt/my/account", http.StatusSeeOther)
		return
	}
	key, err := resetMCPKey(pid)
	if err != nil {
		log.Printf("myAPIKeyResetHandler: pid=%d: %v", pid, err)
		renderMyAccount(w, pid, myAccountData{Error: "Failed to create an API key, try again later.", Key: "acct.api_err"})
		return
	}
	log.Printf("myAPIKeyResetHandler: MCP API key reset for PID %d", pid)
	renderMyAccount(w, pid, myAccountData{Success: "New API key created.", Key: "acct.api_ok", NewAPIKey: key})
}

func myAccountHandler(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}

	if r.Method != http.MethodPost {
		renderMyAccount(w, pid, myAccountData{})
		return
	}

	pnid, err := pnidForPID(pid)
	if err != nil || pnid == "" {
		renderMyAccount(w, pid, myAccountData{Error: "Could not resolve your account, try signing in again.", Key: "acct.err_resolve"})
		return
	}

	current := r.FormValue("current_password")
	newPassword := r.FormValue("new_password")
	confirm := r.FormValue("confirm_password")

	storedHash := webPasswordHash(pnid)
	if storedHash == "" {
		renderMyAccount(w, pid, myAccountData{Error: "No web password set for this account.", Key: "acct.err_nopw"})
		return
	}

	currentHash := sha256.Sum256([]byte(current))
	if hex.EncodeToString(currentHash[:]) != storedHash {
		renderMyAccount(w, pid, myAccountData{Error: "Current password is incorrect.", Key: "acct.err_current"})
		return
	}

	if len(newPassword) < 8 {
		renderMyAccount(w, pid, myAccountData{Error: "New password must be at least 8 characters.", Key: "acct.err_short"})
		return
	}
	if newPassword != confirm {
		renderMyAccount(w, pid, myAccountData{Error: "New passwords do not match.", Key: "acct.err_match"})
		return
	}

	newHash := sha256.Sum256([]byte(newPassword))
	if err := setWebPasswordHash(pnid, hex.EncodeToString(newHash[:])); err != nil {
		log.Printf("myAccountHandler: db error updating password for %q: %v", pnid, err)
		renderMyAccount(w, pid, myAccountData{Error: "Failed to update password, try again later.", Key: "acct.err_failed"})
		return
	}

	log.Printf("myAccountHandler: web password changed for %q (PID %d)", pnid, pid)
	renderMyAccount(w, pid, myAccountData{Success: "Password updated.", Key: "acct.ok"})
}

// ──────────────────────────────────────────────
// Discord Activity — Mii slideshow shown inside a voice channel.
// No OAuth/user-identity needed (discordSdk.ready() only), so there's no
// auth gate here; this is just a public read-only image slideshow.
// ──────────────────────────────────────────────

func pickRandomMiiForActivity() (pnid, miiName string, miiData []byte, ok bool) {
	rows, err := db.Query(`
		SELECT DISTINCT ON (pnid) pnid, mii_name, mii_data FROM (
			SELECT nnid AS pnid, mii_name, mii_data FROM user_settings
				WHERE mii_data IS NOT NULL AND nnid <> ''
			UNION ALL
			SELECT friend_nnid AS pnid, mii_name, mii_data FROM pretendo_friends
				WHERE mii_data IS NOT NULL AND friend_nnid <> ''
			UNION ALL
			SELECT pnid, mii_name, mii_data FROM mii_cache
				WHERE mii_data IS NOT NULL AND pnid <> ''
		) AS all_miis
		ORDER BY pnid
	`)
	if err != nil {
		log.Printf("pickRandomMiiForActivity: query error: %v", err)
		return "", "", nil, false
	}
	defer rows.Close()

	type candidate struct {
		pnid, miiName string
		miiData       []byte
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		var name sql.NullString
		if err := rows.Scan(&c.pnid, &name, &c.miiData); err != nil {
			continue
		}
		c.miiName = name.String
		if c.miiName == "" {
			c.miiName = c.pnid
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		return "", "", nil, false
	}
	pick := candidates[mrand.IntN(len(candidates))]
	return pick.pnid, pick.miiName, pick.miiData, true
}

func renderMiiPNGForActivity(miiData []byte) ([]byte, error) {
	dataB64 := base64.RawURLEncoding.EncodeToString(miiData)
	renderURL := "https://mii-unsecure.ariankordi.net/miis/image.png?data=" + dataB64 + "&width=512&type=face&api_id=1"

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(renderURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mii render API returned HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func activityRandomMiiHandler(w http.ResponseWriter, r *http.Request) {
	pnid, miiName, miiData, ok := pickRandomMiiForActivity()
	if !ok {
		http.Error(w, `{"error":"no Mii data found"}`, http.StatusNotFound)
		return
	}
	imgData, err := renderMiiPNGForActivity(miiData)
	if err != nil {
		log.Printf("activityRandomMiiHandler: render failed for %q: %v", pnid, err)
		http.Error(w, `{"error":"render failed"}`, http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]string{
		"pnid":     pnid,
		"mii_name": miiName,
		"image":    "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgData),
	})
}

// Not committed to the repo - see .gitignore ("Mii TV Activity background music").
const activityBGMPath = "/nico-pretendo-bridge/miitvbgm.mp3"
const activityLogoPath = "/nico-pretendo-bridge/miitv_logo.png"

var activityTmpl = template.Must(template.New("activity").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Mii TV</title><meta name="rvt-theme" content="off">
<style>
  html,body{margin:0;height:100%;background:#cdeeff;color:#1b2a3a;font-family:system-ui,sans-serif;overflow:hidden}
  #logo{position:absolute;top:2vh;left:50%;transform:translateX(-50%);max-width:60vmin;max-height:22vmin}
  #wrap{position:absolute;top:56%;left:50%;text-align:center;
    transition:left 300ms ease, transform 300ms ease;transform:translate(-50%,-50%) scale(1)}
  #wrap.pos-right{left:110%;transform:translate(-50%,-50%) scale(0.5)}
  #wrap.pos-left{left:-10%;transform:translate(-50%,-50%) scale(0.5)}
  #wrap.no-anim{transition:none}
  #mii{max-width:80vmin;max-height:60vmin;image-rendering:pixelated}
  #name{margin-top:1rem;font-size:1.4rem;font-weight:600}
  #pnid{opacity:.6;font-size:.9rem}
  #volume-ctl{position:fixed;bottom:1rem;right:1rem;display:flex;align-items:center;gap:.5rem;
    opacity:.5;transition:opacity 150ms}
  #volume-ctl:hover{opacity:1}
  #volume{width:120px;accent-color:#1e3a8a}
</style></head>
<body>
<img id="logo" src="logo.png" alt="Mii TV">
<div id="wrap">
  <img id="mii" src="" alt="">
  <div id="name">Loading…</div>
  <div id="pnid"></div>
</div>
<div id="volume-ctl">
  <span>🔊</span>
  <input type="range" id="volume" min="0" max="1" step="0.01" value="0.25">
</div>
<audio id="bgm" src="bgm.mp3" loop preload="auto"></audio>
<script type="module">
  import { DiscordSDK } from "https://cdn.jsdelivr.net/npm/@discord/embedded-app-sdk/+esm";

  const ENTER_MS = 300, EXIT_MS = 300, CYCLE_MS = 5000;
  const wrap = document.getElementById("wrap");
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

  function setPos(cls, animate) {
    if (!animate) wrap.classList.add("no-anim");
    wrap.classList.remove("pos-right", "pos-left");
    if (cls) wrap.classList.add(cls);
    if (!animate) {
      void wrap.offsetWidth; // force reflow so the jump applies before re-enabling transitions
      wrap.classList.remove("no-anim");
    }
  }

  async function next() {
    try {
      const res = await fetch("random-mii");
      const data = await res.json();
      document.getElementById("mii").src = data.image;
      document.getElementById("name").textContent = data.mii_name;
      document.getElementById("pnid").textContent = "PNID: " + data.pnid;
    } catch (e) {
      console.error("slideshow fetch failed", e);
    }
  }

  async function cycle() {
    setPos("pos-right", false); // start off-screen, no animation
    while (true) {
      await next(); // swap content while off-screen (invisible)
      setPos(null, true); // slide in + grow to 100%
      await sleep(ENTER_MS);
      await sleep(CYCLE_MS - ENTER_MS - EXIT_MS); // hold at full size
      setPos("pos-left", true); // shrink to 50% + slide out
      await sleep(EXIT_MS);
      setPos("pos-right", false); // jump back to the right, ready for the next entrance
    }
  }

  function startBGM() {
    const bgm = document.getElementById("bgm");
    const volumeSlider = document.getElementById("volume");
    bgm.volume = parseFloat(volumeSlider.value);
    volumeSlider.addEventListener("input", () => {
      bgm.volume = parseFloat(volumeSlider.value);
    });
    bgm.play().catch(() => {
      // Autoplay-with-sound blocked until a user interacts with the page -
      // retry on the first click/key/tap anywhere in the Activity.
      const retry = () => { bgm.play().catch(() => {}); };
      ["click", "keydown", "pointerdown"].forEach(ev =>
        document.addEventListener(ev, retry, { once: true }));
    });
  }

  (async () => {
    try {
      const clientId = {{.ClientID}};
      if (clientId) {
        const sdk = new DiscordSDK(clientId);
        await sdk.ready();
      }
    } catch (e) {
      console.error("Discord SDK init failed (running outside Discord?)", e);
    }
    cycle();
    startBGM();
  })();
</script>
</body></html>`))

func activityHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	activityTmpl.Execute(w, struct{ ClientID template.JS }{
		ClientID: template.JS(fmt.Sprintf("%q", os.Getenv("DISCORD_ACTIVITY_CLIENT_ID"))),
	})
}

func activityBGMHandler(w http.ResponseWriter, r *http.Request) {
	http.ServeFile(w, r, activityBGMPath)
}

func activityLogoHandler(w http.ResponseWriter, r *http.Request) {
	http.ServeFile(w, r, activityLogoPath)
}
