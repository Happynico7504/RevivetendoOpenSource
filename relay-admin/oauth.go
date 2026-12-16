package main

// OAuth2 provider ("Login with Revivetendo"): authorization-code flow with
// mandatory PKCE (S256) for every client, public or confidential - there is
// no implicit flow, since PKCE alone is the real security boundary for a
// client with no secure place to hold a secret (SPA/mobile), so there is no
// need for a less-safe fallback flow for them.
//
// The dashboard's own /my/* pages are themselves a client of this: the
// reserved client_id "dashboard" (see ensureDashboardOAuthClient in
// main.go). myLoginHandler calls oauthIssueFirstPartyToken instead of a
// bespoke session format, and mySessionPID reads it back via
// oauthLookupAccessToken - one token mechanism, not two.
//
// See oauth_clients_page.go for the self-serve client registration UI at
// /my/oauth-apps.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	oauthScopeIdentity = "identity"

	oauthCodeTTL         = 2 * time.Minute
	oauthAccessTokenTTL  = 1 * time.Hour       // third-party clients
	oauthRefreshTokenTTL = 60 * 24 * time.Hour // third-party clients only

	oauthDashboardClientID = "dashboard"

	oauthSecretPrefixLen    = 12 // "rvt_" + 8 hex chars, same convention as mcp_api_keys
	oauthMaxClientsPerOwner = 10
)

func init() {
	http.HandleFunc("/oauth/authorize", oauthAuthorizeHandler)
	http.HandleFunc("/oauth/consent", oauthConsentHandler)
	http.HandleFunc("/oauth/token", oauthTokenHandler)
	http.HandleFunc("/oauth/userinfo", oauthUserinfoHandler)
	http.HandleFunc("/oauth/revoke", oauthRevokeHandler)
}

// --- client registration/lookup (Postgres) ---

type oauthClient struct {
	ClientID     string
	SecretHash   string
	SecretPrefix string
	OwnerPID     int64
	Name         string
	RedirectURIs []string
	IsPublic     bool
	CreatedAt    time.Time
}

// ensureDashboardOAuthClient upserts the reserved first-party client row.
// It has no usable secret (owner_pid 0, is_public false but never exchanged
// through /oauth/token - oauthIssueFirstPartyToken bypasses the whole
// authorize/token dance entirely) and is never listed on anyone's
// /my/oauth-apps page.
func ensureDashboardOAuthClient() {
	_, err := db.Exec(`INSERT INTO oauth_clients
		(client_id, client_secret_hash, client_secret_prefix, owner_pid, name, redirect_uris, is_public)
		VALUES ($1, '', '', 0, 'Revivetendo Dashboard', '', false)
		ON CONFLICT (client_id) DO NOTHING`, oauthDashboardClientID)
	if err != nil {
		log.Printf("ensureDashboardOAuthClient: %v", err)
	}
}

func oauthGenSecret() (full, hash, prefix string) {
	b := make([]byte, 32)
	rand.Read(b)
	full = "rvt_" + hex.EncodeToString(b)
	h := sha256.Sum256([]byte(full))
	hash = hex.EncodeToString(h[:])
	prefix = full[:oauthSecretPrefixLen]
	return
}

func oauthGenClientID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "rvtc_" + hex.EncodeToString(b)
}

func oauthHashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func joinRedirectURIs(uris []string) string {
	return strings.Join(uris, "\n")
}

func splitRedirectURIs(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func oauthLookupClient(clientID string) (*oauthClient, bool) {
	if clientID == "" {
		return nil, false
	}
	var c oauthClient
	var uris string
	err := db.QueryRow(`SELECT client_id, client_secret_hash, client_secret_prefix, owner_pid, name, redirect_uris, is_public, created_at
		FROM oauth_clients WHERE client_id = $1`, clientID).
		Scan(&c.ClientID, &c.SecretHash, &c.SecretPrefix, &c.OwnerPID, &c.Name, &uris, &c.IsPublic, &c.CreatedAt)
	if err != nil {
		return nil, false
	}
	c.RedirectURIs = splitRedirectURIs(uris)
	return &c, true
}

func oauthClientsForOwner(ownerPID int64) []oauthClient {
	rows, err := db.Query(`SELECT client_id, client_secret_prefix, owner_pid, name, redirect_uris, is_public, created_at
		FROM oauth_clients WHERE owner_pid = $1 ORDER BY created_at`, ownerPID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []oauthClient
	for rows.Next() {
		var c oauthClient
		var uris string
		if err := rows.Scan(&c.ClientID, &c.SecretPrefix, &c.OwnerPID, &c.Name, &uris, &c.IsPublic, &c.CreatedAt); err != nil {
			continue
		}
		c.RedirectURIs = splitRedirectURIs(uris)
		out = append(out, c)
	}
	return out
}

func oauthClientCountForOwner(ownerPID int64) int {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM oauth_clients WHERE owner_pid = $1`, ownerPID).Scan(&n)
	return n
}

func oauthRedirectURIAllowed(c *oauthClient, redirectURI string) bool {
	for _, u := range c.RedirectURIs {
		if u == redirectURI {
			return true
		}
	}
	return false
}

// --- consent (Postgres) ---

func oauthHasConsent(pid int64, clientID, scope string) bool {
	if clientID == oauthDashboardClientID {
		return true
	}
	var got string
	err := db.QueryRow(`SELECT scope FROM oauth_consents WHERE pid = $1 AND client_id = $2`, pid, clientID).Scan(&got)
	return err == nil && got == scope
}

func oauthGrantConsent(pid int64, clientID, scope string) {
	db.Exec(`INSERT INTO oauth_consents (pid, client_id, scope) VALUES ($1, $2, $3)
		ON CONFLICT (pid, client_id) DO UPDATE SET scope = EXCLUDED.scope, granted_at = NOW()`,
		pid, clientID, scope)
}

func oauthRevokeConsent(pid int64, clientID string) {
	db.Exec(`DELETE FROM oauth_consents WHERE pid = $1 AND client_id = $2`, pid, clientID)
}

// --- ephemeral state (Redis via runtimeCache*) ---

type oauthCodeData struct {
	PID           int64  `json:"pid"`
	ClientID      string `json:"client_id"`
	RedirectURI   string `json:"redirect_uri"`
	Scope         string `json:"scope"`
	CodeChallenge string `json:"code_challenge"`
}

// oauthTokenData is stored for both access and refresh tokens.
type oauthTokenData struct {
	PID      int64  `json:"pid"`
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
}

func oauthRandomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func oauthStoreCode(d oauthCodeData) string {
	code := oauthRandomToken()
	b, _ := json.Marshal(d)
	runtimeCacheSetBytes(context.Background(), "oauthcode:"+code, b, oauthCodeTTL)
	return code
}

// oauthRedeemCode deletes the code on lookup, whether or not it was found -
// an authorization code is single-use by definition.
func oauthRedeemCode(code string) (oauthCodeData, bool) {
	var d oauthCodeData
	b, ok := runtimeCacheGetBytes(context.Background(), "oauthcode:"+code)
	runtimeCacheClient.Del(context.Background(), "oauthcode:"+code)
	if !ok {
		return d, false
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, false
	}
	return d, true
}

func oauthIssueAccessToken(pid int64, clientID, scope string, ttl time.Duration) string {
	token := oauthRandomToken()
	b, _ := json.Marshal(oauthTokenData{PID: pid, ClientID: clientID, Scope: scope})
	runtimeCacheSetBytes(context.Background(), "oauthaccess:"+token, b, ttl)
	return token
}

func oauthIssueRefreshToken(pid int64, clientID, scope string) string {
	token := oauthRandomToken()
	b, _ := json.Marshal(oauthTokenData{PID: pid, ClientID: clientID, Scope: scope})
	runtimeCacheSetBytes(context.Background(), "oauthrefresh:"+token, b, oauthRefreshTokenTTL)
	return token
}

func oauthLookupAccessToken(token string) (oauthTokenData, bool) {
	var d oauthTokenData
	b, ok := runtimeCacheGetBytes(context.Background(), "oauthaccess:"+token)
	if !ok {
		return d, false
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, false
	}
	return d, true
}

func oauthLookupRefreshToken(token string) (oauthTokenData, bool) {
	var d oauthTokenData
	b, ok := runtimeCacheGetBytes(context.Background(), "oauthrefresh:"+token)
	if !ok {
		return d, false
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, false
	}
	return d, true
}

// oauthRevokeToken deletes a token from both namespaces - callers (logout,
// /oauth/revoke) hold either an access or a refresh token and don't need to
// know which, so just clear both possibilities.
func oauthRevokeToken(token string) {
	ctx := context.Background()
	runtimeCacheClient.Del(ctx, "oauthaccess:"+token)
	runtimeCacheClient.Del(ctx, "oauthrefresh:"+token)
}

// oauthIssueFirstPartyToken is what myLoginHandler calls instead of the old
// myNewSession: a single long-lived access token tagged to the reserved
// "dashboard" client, no refresh token (nothing to rotate - this is exactly
// today's 30-day "stay logged in" cookie, just stored under the mechanism
// third-party tokens also use).
func oauthIssueFirstPartyToken(pid int64) string {
	return oauthIssueAccessToken(pid, oauthDashboardClientID, oauthScopeIdentity, mySessionTTL)
}

// --- PKCE (S256 only) ---

func oauthVerifyPKCE(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	h := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(h[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// --- next= continuation for the login form (see myLoginHandler) ---

// oauthSafeNext only ever allows resuming an /oauth/authorize request -
// anything else is dropped rather than followed, since Next is the one
// place a login-flow redirect target comes from outside this server's own
// control, and an open redirect there would let a malicious /oauth/authorize
// link send a freshly-authenticated session anywhere.
func oauthSafeNext(next string) string {
	if next == "" {
		return ""
	}
	u, err := url.Parse(next)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/oauth/authorize") {
		return ""
	}
	return next
}

// --- redirect helpers ---

func oauthBuildRedirect(redirectURI string, params map[string]string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// oauthErrorRedirect sends the browser back to the client's redirect_uri
// with error/error_description/state, per RFC 6749 §4.1.2.1 - used once the
// redirect_uri itself is known to be registered to this client; before that
// point (bad client_id, unregistered redirect_uri) errors are shown
// directly instead, since redirecting there would itself be unsafe.
func oauthErrorRedirect(w http.ResponseWriter, r *http.Request, redirectURI, state, errCode, errDesc string) {
	params := map[string]string{"error": errCode, "state": state}
	if errDesc != "" {
		params["error_description"] = errDesc
	}
	http.Redirect(w, r, oauthBuildRedirect(redirectURI, params), http.StatusFound)
}

func writeOAuthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code})
}

// writeOAuthJSON writes the raw payload at the top level, unlike writeJSONOK
// (relay-admin's own {"ok":true,"data":...} convention for its own browser
// JS) - every /oauth/* response body is spec-defined (RFC 6749/7662) and
// read by third-party OAuth clients that know nothing about that
// convention, so it must not be wrapped.
func writeOAuthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// --- /oauth/authorize ---

type oauthConsentData struct {
	ClientName          string
	PNID                string
	ClientID            string
	RedirectURI         string
	Scope               string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
}

var oauthConsentTmpl = template.Must(template.New("oauth-consent").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Authorize — Revivetendo</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:420px;margin:4rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem;margin-bottom:.3rem}
p.sub{color:#666;font-size:.875rem;margin-top:0;margin-bottom:1.5rem}
.box{background:#f8fafc;border:1px solid #e2e8f0;border-radius:10px;padding:1rem 1.25rem;margin-bottom:1.5rem;font-size:.9rem}
.box b{color:#111}
ul{margin:.5rem 0 0 1.1rem;padding:0;font-size:.875rem;color:#444}
.btns{display:flex;gap:.75rem}
button{flex:1;border:none;border-radius:6px;padding:.65rem;font:inherit;cursor:pointer}
.approve{background:#16a34a;color:#fff}
.approve:hover{background:#15803d}
.deny{background:#e4e4e7;color:#333}
.deny:hover{background:#d4d4d8}
</style>
</head>
<body data-i18n-page-title="oauth.title">
<h1 data-i18n="oauth.h1">Authorize this app</h1>
<p class="sub" data-i18n-args='{"pnid":{{printf "%q" .PNID}}}' data-i18n="oauth.sub">Signed in as {{.PNID}}</p>
<div class="box">
  <p><b>{{.ClientName}}</b> <span data-i18n="oauth.wants">wants to know who you are on Revivetendo:</span></p>
  <ul>
    <li data-i18n="oauth.scope_pid">Your player ID</li>
    <li data-i18n="oauth.scope_pnid">Your PNID</li>
    <li data-i18n="oauth.scope_mii">Your Mii name</li>
  </ul>
</div>
<form method="post" action="/rvt/oauth/consent">
  <input type="hidden" name="client_id" value="{{.ClientID}}">
  <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
  <input type="hidden" name="scope" value="{{.Scope}}">
  <input type="hidden" name="state" value="{{.State}}">
  <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
  <div class="btns">
    <button class="deny" type="submit" name="action" value="deny" data-i18n="oauth.deny">Deny</button>
    <button class="approve" type="submit" name="action" value="approve" data-i18n="oauth.approve">Approve</button>
  </div>
</form>
</body>
</html>`))

func oauthAuthorizeHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	scope := q.Get("scope")
	if scope == "" {
		scope = oauthScopeIdentity
	}
	state := q.Get("state")
	codeChallenge := q.Get("code_challenge")
	codeChallengeMethod := q.Get("code_challenge_method")

	client, ok := oauthLookupClient(clientID)
	if !ok {
		http.Error(w, "invalid_client", http.StatusBadRequest)
		return
	}
	if !oauthRedirectURIAllowed(client, redirectURI) {
		// Never redirect here - an unregistered redirect_uri is exactly
		// the open-redirect case this check exists to prevent.
		http.Error(w, "invalid_redirect_uri", http.StatusBadRequest)
		return
	}
	if q.Get("response_type") != "code" {
		oauthErrorRedirect(w, r, redirectURI, state, "unsupported_response_type", "")
		return
	}
	if codeChallengeMethod != "S256" || codeChallenge == "" {
		oauthErrorRedirect(w, r, redirectURI, state, "invalid_request", "code_challenge (S256) is required")
		return
	}
	if scope != oauthScopeIdentity {
		oauthErrorRedirect(w, r, redirectURI, state, "invalid_scope", "")
		return
	}

	pid, ok := mySessionPID(r)
	if !ok {
		w.Header().Set("Content-Type", "text/html")
		myLoginTmpl.Execute(w, myLoginData{Next: r.URL.RequestURI()})
		return
	}

	if oauthHasConsent(pid, clientID, scope) {
		code := oauthStoreCode(oauthCodeData{PID: pid, ClientID: clientID, RedirectURI: redirectURI, Scope: scope, CodeChallenge: codeChallenge})
		http.Redirect(w, r, oauthBuildRedirect(redirectURI, map[string]string{"code": code, "state": state}), http.StatusFound)
		return
	}

	pnid, _ := pnidForPID(pid)
	w.Header().Set("Content-Type", "text/html")
	oauthConsentTmpl.Execute(w, oauthConsentData{
		ClientName: client.Name, PNID: pnid, ClientID: clientID, RedirectURI: redirectURI,
		Scope: scope, State: state, CodeChallenge: codeChallenge, CodeChallengeMethod: codeChallengeMethod,
	})
}

func oauthConsentHandler(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/rvt/my/", http.StatusFound)
		return
	}
	clientID := r.FormValue("client_id")
	redirectURI := r.FormValue("redirect_uri")
	scope := r.FormValue("scope")
	state := r.FormValue("state")
	codeChallenge := r.FormValue("code_challenge")

	client, ok := oauthLookupClient(clientID)
	if !ok || !oauthRedirectURIAllowed(client, redirectURI) {
		http.Error(w, "invalid_client", http.StatusBadRequest)
		return
	}

	if r.FormValue("action") != "approve" {
		oauthErrorRedirect(w, r, redirectURI, state, "access_denied", "")
		return
	}

	oauthGrantConsent(pid, clientID, scope)
	code := oauthStoreCode(oauthCodeData{PID: pid, ClientID: clientID, RedirectURI: redirectURI, Scope: scope, CodeChallenge: codeChallenge})
	http.Redirect(w, r, oauthBuildRedirect(redirectURI, map[string]string{"code": code, "state": state}), http.StatusFound)
}

// --- /oauth/token ---

func oauthTokenHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request")
		return
	}
	r.ParseForm()
	grantType := r.FormValue("grant_type")
	clientID := r.FormValue("client_id")
	clientSecret := r.FormValue("client_secret")

	client, ok := oauthLookupClient(clientID)
	if !ok || clientID == oauthDashboardClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	if !client.IsPublic {
		if subtle.ConstantTimeCompare([]byte(oauthHashSecret(clientSecret)), []byte(client.SecretHash)) != 1 {
			writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
			return
		}
	}

	switch grantType {
	case "authorization_code":
		code := r.FormValue("code")
		redirectURI := r.FormValue("redirect_uri")
		verifier := r.FormValue("code_verifier")

		data, ok := oauthRedeemCode(code)
		if !ok || data.ClientID != clientID || data.RedirectURI != redirectURI {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		if !oauthVerifyPKCE(verifier, data.CodeChallenge) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		oauthWriteTokenResponse(w, data.PID, clientID, data.Scope)

	case "refresh_token":
		refreshToken := r.FormValue("refresh_token")
		data, ok := oauthLookupRefreshToken(refreshToken)
		if !ok || data.ClientID != clientID {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		runtimeCacheClient.Del(context.Background(), "oauthrefresh:"+refreshToken) // rotate: old refresh token dies here
		oauthWriteTokenResponse(w, data.PID, clientID, data.Scope)

	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

func oauthWriteTokenResponse(w http.ResponseWriter, pid int64, clientID, scope string) {
	access := oauthIssueAccessToken(pid, clientID, scope, oauthAccessTokenTTL)
	refresh := oauthIssueRefreshToken(pid, clientID, scope)
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTokenTTL.Seconds()),
		"refresh_token": refresh,
		"scope":         scope,
	})
}

// --- /oauth/userinfo ---

func oauthUserinfoHandler(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_token")
		return
	}
	token := strings.TrimSpace(auth[7:])
	data, ok := oauthLookupAccessToken(token)
	if !ok {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_token")
		return
	}
	pnid, _ := pnidForPID(data.PID)
	names := lookupMiiNames([]int64{data.PID})
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"pid":      data.PID,
		"pnid":     pnid,
		"mii_name": names[data.PID],
	})
}

// --- /oauth/revoke ---

func oauthRevokeHandler(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	r.ParseForm()
	if token := r.FormValue("token"); token != "" {
		oauthRevokeToken(token)
	}
	writeJSONOKNoData(w)
}
