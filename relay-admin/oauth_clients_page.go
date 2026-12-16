package main

// Player-facing "Developer Apps" page: self-serve OAuth2 client
// registration for "Login with Revivetendo" (see oauth.go for the actual
// protocol endpoints). Unlike Community Apps, everything here lives
// directly in relay-admin's own DB/Redis - there's no sandboxed build or
// catalog step, so no reason to go through account-proxy.
//
//	GET  /my/oauth-apps                    the page
//	GET  /my/oauth-apps/api/list            own clients
//	POST /my/oauth-apps/api/create          {name, redirect_uris, is_public} -> {client_id, client_secret}
//	POST /my/oauth-apps/api/update          {client_id, name, redirect_uris, is_public}
//	POST /my/oauth-apps/api/reset-secret    {client_id} -> {client_secret}
//	POST /my/oauth-apps/api/delete/request  {client_id} -> {code}
//	POST /my/oauth-apps/api/delete/confirm  {client_id, code}

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func init() {
	http.HandleFunc("/my/oauth-apps", myOAuthAppsPage)
	http.HandleFunc("/my/oauth-apps/", myOAuthAppsPage)
	http.HandleFunc("/my/oauth-apps/api/list", myOAuthAppsList)
	http.HandleFunc("/my/oauth-apps/api/create", myOAuthAppsCreate)
	http.HandleFunc("/my/oauth-apps/api/update", myOAuthAppsUpdate)
	http.HandleFunc("/my/oauth-apps/api/reset-secret", myOAuthAppsResetSecret)
	http.HandleFunc("/my/oauth-apps/api/delete/request", myOAuthAppsDeleteRequest)
	http.HandleFunc("/my/oauth-apps/api/delete/confirm", myOAuthAppsDeleteConfirm)
}

func myOAuthAppsPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/my/oauth-apps" && r.URL.Path != "/my/oauth-apps/" {
		http.NotFound(w, r)
		return
	}
	if _, ok := mySessionPID(r); !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Cache-Control", "no-store")
	myOAuthAppsTmpl.Execute(w, nil)
}

// --- delete-confirmation codes (Redis, 10 min TTL, same pattern as discordLinkCode) ---

func oauthDeleteCodeKey(pid int64, clientID string) string {
	return "oauthdelcode:" + strconv.FormatInt(pid, 10) + ":" + clientID
}

func oauthDeleteCode(pid int64, clientID string) string {
	key := oauthDeleteCodeKey(pid, clientID)
	if v, ok := runtimeCacheGet(context.Background(), key); ok {
		return v
	}
	b := make([]byte, 4)
	rand.Read(b)
	code := strings.ToUpper(hex.EncodeToString(b))
	runtimeCacheSet(context.Background(), key, code, 10*time.Minute)
	return code
}

func oauthCheckDeleteCode(pid int64, clientID, code string) bool {
	v, ok := runtimeCacheGet(context.Background(), oauthDeleteCodeKey(pid, clientID))
	return ok && code != "" && strings.EqualFold(v, code)
}

// --- JSON API ---

func myOAuthAppsList(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	clients := oauthClientsForOwner(pid)
	out := make([]map[string]any, 0, len(clients))
	for _, c := range clients {
		out = append(out, map[string]any{
			"client_id":     c.ClientID,
			"name":          c.Name,
			"redirect_uris": joinRedirectURIs(c.RedirectURIs),
			"is_public":     c.IsPublic,
			"secret_prefix": c.SecretPrefix,
			"created_at":    c.CreatedAt,
		})
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "clients": out})
}

func myOAuthAppsCreate(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	if oauthClientCountForOwner(pid) >= oauthMaxClientsPerOwner {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "you've reached the limit of 10 apps"})
		return
	}
	var req struct {
		Name         string `json:"name"`
		RedirectURIs string `json:"redirect_uris"`
		IsPublic     bool   `json:"is_public"`
	}
	if err := decodeBodyRA(r, &req); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	uris := splitRedirectURIs(req.RedirectURIs)
	if req.Name == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "a name is required"})
		return
	}
	if len(uris) == 0 || !allRedirectURIsValid(uris) {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "at least one https:// (or http://localhost) redirect URI is required"})
		return
	}

	clientID := oauthGenClientID()
	secret, secretHash, secretPrefix := oauthGenSecret()
	_, err := db.Exec(`INSERT INTO oauth_clients (client_id, client_secret_hash, client_secret_prefix, owner_pid, name, redirect_uris, is_public)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		clientID, secretHash, secretPrefix, pid, req.Name, joinRedirectURIs(uris), req.IsPublic)
	if err != nil {
		jsonOutRA(w, http.StatusInternalServerError, map[string]any{"error": "failed to create the app"})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "client_id": clientID, "client_secret": secret})
}

func myOAuthAppsUpdate(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ClientID     string `json:"client_id"`
		Name         string `json:"name"`
		RedirectURIs string `json:"redirect_uris"`
		IsPublic     bool   `json:"is_public"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ClientID == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	uris := splitRedirectURIs(req.RedirectURIs)
	if req.Name == "" || len(uris) == 0 || !allRedirectURIsValid(uris) {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "a name and at least one valid redirect URI are required"})
		return
	}
	res, err := db.Exec(`UPDATE oauth_clients SET name = $1, redirect_uris = $2, is_public = $3
		WHERE client_id = $4 AND owner_pid = $5`,
		req.Name, joinRedirectURIs(uris), req.IsPublic, req.ClientID, pid)
	if err != nil {
		jsonOutRA(w, http.StatusInternalServerError, map[string]any{"error": "failed to save"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		jsonOutRA(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true})
}

func myOAuthAppsResetSecret(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ClientID string `json:"client_id"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ClientID == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	secret, secretHash, secretPrefix := oauthGenSecret()
	res, err := db.Exec(`UPDATE oauth_clients SET client_secret_hash = $1, client_secret_prefix = $2
		WHERE client_id = $3 AND owner_pid = $4`, secretHash, secretPrefix, req.ClientID, pid)
	if err != nil {
		jsonOutRA(w, http.StatusInternalServerError, map[string]any{"error": "failed to reset the secret"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		jsonOutRA(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "client_secret": secret})
}

func myOAuthAppsDeleteRequest(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ClientID string `json:"client_id"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ClientID == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if c, ok := oauthLookupClient(req.ClientID); !ok || c.OwnerPID != pid {
		jsonOutRA(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "code": oauthDeleteCode(pid, req.ClientID)})
}

func myOAuthAppsDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ClientID string `json:"client_id"`
		Code     string `json:"code"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ClientID == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if c, ok := oauthLookupClient(req.ClientID); !ok || c.OwnerPID != pid {
		jsonOutRA(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if !oauthCheckDeleteCode(pid, req.ClientID, req.Code) {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "that code is wrong or expired"})
		return
	}
	db.Exec(`DELETE FROM oauth_clients WHERE client_id = $1 AND owner_pid = $2`, req.ClientID, pid)
	runtimeCacheClient.Del(context.Background(), oauthDeleteCodeKey(pid, req.ClientID))
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true})
}

// allRedirectURIsValid requires https://, or http://localhost for local
// development - the same exact-match-only check /oauth/authorize applies
// is the real security boundary; this is just sanity-checking input.
func allRedirectURIsValid(uris []string) bool {
	for _, u := range uris {
		if strings.HasPrefix(u, "https://") {
			continue
		}
		if strings.HasPrefix(u, "http://localhost:") || u == "http://localhost" || strings.HasPrefix(u, "http://127.0.0.1") {
			continue
		}
		return false
	}
	return true
}

// --- page ---

var myOAuthAppsTmpl = template.Must(template.New("my-oauth-apps").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Developer Apps — Revivetendo</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:720px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem;margin-bottom:.5rem}
h2{font-size:1.05rem;margin:2rem 0 .75rem}
.nav{display:flex;align-items:center;gap:.5rem;margin-bottom:1.5rem;font-size:.875rem}
.nav a{color:#2563eb}
form.logout-form{display:inline;margin:0}
button.logout-btn{background:none;border:none;color:#dc2626;font-size:.875rem;cursor:pointer;padding:0;text-decoration:underline}
.intro{color:#444;font-size:.9rem;line-height:1.45}
label{display:block;font-size:.8rem;font-weight:600;color:#555;margin:1rem 0 .3rem}
input[type=text],textarea{width:100%;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.5rem .75rem;font:inherit}
textarea{min-height:3.5rem;resize:vertical;font-family:monospace;font-size:.85rem}
label.check{display:flex;gap:.4rem;align-items:center;font-weight:400;font-size:.875rem;margin-top:.75rem}
button.submit{margin-top:1.25rem;background:#2563eb;color:#fff;border:none;border-radius:6px;padding:.6rem 1.1rem;font:inherit;cursor:pointer}
.msg{font-size:.875rem;margin-top:.6rem;min-height:1.2em}
.msg.err{color:#991b1b}.msg.ok{color:#166534}
.app{border:1px solid #e4e4e7;border-radius:10px;padding:1rem;margin-bottom:1rem}
.app h3{font-size:1.05rem;margin:0 0 .25rem;word-break:break-word}
.meta{font-size:.8rem;color:#666;margin-bottom:.4rem;font-family:monospace}
.secret-box{background:#fffbeb;border:1px solid #fde68a;border-radius:8px;padding:.6rem .75rem;font-size:.85rem;margin:.5rem 0}
.secret-box code{font-weight:700;word-break:break-all}
.gitlink{font-family:monospace;font-size:.8rem;word-break:break-all;color:#555;white-space:pre-wrap}
.acts{display:flex;gap:.5rem;flex-wrap:wrap;margin-top:.6rem}
.acts button{font:inherit;font-size:.85rem;cursor:pointer;border:none;border-radius:6px;padding:.35rem .8rem;color:#222}
.btn-reset{background:#e0e7ff;color:#3730a3}
.btn-del{background:#fee2e2;color:#991b1b}
.del-confirm{margin-top:.5rem;background:#fff1f2;border:1px solid #fecdd3;border-radius:8px;padding:.6rem .75rem;font-size:.85rem}
.del-confirm input{width:8rem;display:inline-block;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.3rem .5rem;font:inherit;text-transform:uppercase;margin-right:.4rem}
.del-code{font-family:monospace;font-weight:700;letter-spacing:.1em;background:#fff;border:1px solid #fecdd3;border-radius:4px;padding:.1rem .4rem}
.empty{color:#666;font-size:.9rem}
</style>
</head>
<body data-i18n-page-title="oauthapps.title">
<div class="nav">
  <a href="/rvt/user" data-i18n="user.back_landing">← Back to the dashboard</a>
  <span style="color:#d1d5db">|</span>
  <form class="logout-form" method="post" action="/rvt/my/logout">
    <button class="logout-btn" type="submit" data-i18n="nav.signout">Sign out</button>
  </form>
</div>
<h1 data-i18n="oauthapps.h1">Developer Apps</h1>
<p class="intro" data-i18n="oauthapps.intro">Register an app here to add "Login with Revivetendo" to your own site: players sign in with their PNID and your app gets back their player ID, PNID and Mii name, with their explicit approval. Authorization uses the OAuth2 code flow with PKCE (S256) - no client secret is required for a public client (an SPA or mobile app with no secure backend).</p>
<p class="intro"><a href="/rvt/oauth/docs" data-i18n="oauthapps.docs_link">Full endpoint documentation →</a></p>

<h2 data-i18n="oauthapps.new_h2">New app</h2>
<form id="create">
  <label for="name" data-i18n="oauthapps.f_name">App name</label>
  <input id="name" type="text" maxlength="60" required>
  <label for="uris" data-i18n="oauthapps.f_uris">Redirect URIs (one per line)</label>
  <textarea id="uris" placeholder="https://example.com/auth/callback" required></textarea>
  <label class="check"><input id="public" type="checkbox"> <span data-i18n="oauthapps.f_public">Public client (no client secret - for an SPA or mobile app)</span></label>
  <button class="submit" type="submit" data-i18n="oauthapps.create_btn">Create app</button>
  <p class="msg" id="create-msg"></p>
</form>

<h2 data-i18n="oauthapps.yours_h2">Your apps</h2>
<div id="list"><p class="empty" data-i18n="oauthapps.loading">Loading…</p></div>

<script>
function t(k, f) { return window.I18N ? I18N.t(k, f) : f; }
function fmt(s, a) { return s.replace(/\{(\w+)\}/g, function (m, k) { return k in a ? String(a[k]) : m; }); }
function el(tag, attrs, children) {
  var e = document.createElement(tag);
  for (var k in (attrs || {})) {
    if (k === 'text') e.textContent = attrs[k]; else e.setAttribute(k, attrs[k]);
  }
  (children || []).forEach(function (c) { e.appendChild(c); });
  return e;
}
function apiErr(j) { return (j && j.error) ? j.error : t('oauthapps.err_generic', 'Something went wrong, please try again.'); }

document.getElementById('create').addEventListener('submit', function (e) {
  e.preventDefault();
  var msg = document.getElementById('create-msg');
  msg.className = 'msg'; msg.textContent = '';
  fetch('/rvt/my/oauth-apps/api/create', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      name: document.getElementById('name').value,
      redirect_uris: document.getElementById('uris').value,
      is_public: document.getElementById('public').checked
    })
  }).then(function (r) { return r.json().then(function (j) { return { ok: r.ok, j: j }; }); })
    .then(function (res) {
      if (!res.ok) { msg.className = 'msg err'; msg.textContent = apiErr(res.j); return; }
      msg.className = 'msg ok';
      msg.textContent = t('oauthapps.created', 'Created - save this client secret now, it will not be shown again: ') + res.j.client_secret;
      document.getElementById('name').value = '';
      document.getElementById('uris').value = '';
      document.getElementById('public').checked = false;
      load();
    });
});

function appBox(c) {
  var box = el('div', { class: 'app' });
  box.appendChild(el('h3', { text: c.name }));
  box.appendChild(el('div', { class: 'meta', text: 'client_id: ' + c.client_id + (c.is_public ? ' (public)' : ' · secret: ' + c.secret_prefix + '…') }));
  box.appendChild(el('div', { class: 'gitlink', text: c.redirect_uris }));

  var acts = el('div', { class: 'acts' });
  if (!c.is_public) {
    var resetBtn = el('button', { class: 'btn-reset', text: t('oauthapps.reset_btn', 'Reset secret') });
    resetBtn.addEventListener('click', function () {
      if (!confirm(t('oauthapps.reset_confirm', 'Reset the secret? Anything using the old one will stop working.'))) return;
      fetch('/rvt/my/oauth-apps/api/reset-secret', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ client_id: c.client_id }) })
        .then(function (r) { return r.json().then(function (j) { return { ok: r.ok, j: j }; }); })
        .then(function (res) {
          if (!res.ok) { alert(apiErr(res.j)); return; }
          alert(t('oauthapps.new_secret', 'New secret (save it now, it will not be shown again): ') + res.j.client_secret);
        });
    });
    acts.appendChild(resetBtn);
  }

  var delBtn = el('button', { class: 'btn-del', text: t('oauthapps.delete_btn', 'Delete app') });
  var delConfirm = el('div', { class: 'del-confirm' });
  delConfirm.style.display = 'none';
  acts.appendChild(delBtn);
  box.appendChild(acts);
  box.appendChild(delConfirm);

  delBtn.addEventListener('click', function () {
    fetch('/rvt/my/oauth-apps/api/delete/request', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ client_id: c.client_id }) })
      .then(function (r) { return r.json(); })
      .then(function (j) {
        if (!j.ok) { alert(apiErr(j)); return; }
        delConfirm.innerHTML = '';
        delConfirm.appendChild(el('span', { text: fmt(t('oauthapps.delete_warning', 'Deleting "{name}" is permanent - anyone using it to sign in will be logged out.'), { name: c.name }) }));
        delConfirm.appendChild(document.createElement('br'));
        delConfirm.appendChild(el('span', { text: t('oauthapps.delete_type_code', 'Type this code to confirm: ') }));
        delConfirm.appendChild(el('span', { class: 'del-code', text: j.code }));
        delConfirm.appendChild(document.createElement('br'));
        var codeInput = el('input', { type: 'text', placeholder: t('oauthapps.delete_code_ph', 'CODE') });
        var confirmBtn = el('button', { class: 'btn-del', text: t('oauthapps.delete_confirm_btn', 'Permanently delete') });
        var cancelBtn = el('button', { text: t('oauthapps.cancel_btn', 'Cancel') });
        delConfirm.appendChild(codeInput);
        delConfirm.appendChild(confirmBtn);
        delConfirm.appendChild(cancelBtn);
        delConfirm.style.display = 'block';
        cancelBtn.addEventListener('click', function () { delConfirm.style.display = 'none'; });
        confirmBtn.addEventListener('click', function () {
          fetch('/rvt/my/oauth-apps/api/delete/confirm', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ client_id: c.client_id, code: codeInput.value }) })
            .then(function (r) { return r.json().then(function (jj) { return { ok: r.ok, j: jj }; }); })
            .then(function (res) {
              if (!res.ok) { alert(apiErr(res.j)); return; }
              load();
            });
        });
      });
  });

  return box;
}

function load() {
  fetch('/rvt/my/oauth-apps/api/list').then(function (r) { return r.json(); }).then(function (j) {
    var list = document.getElementById('list');
    list.innerHTML = '';
    if (!j.clients || !j.clients.length) {
      list.appendChild(el('p', { class: 'empty', text: t('oauthapps.none', "You haven't registered an app yet.") }));
      return;
    }
    j.clients.forEach(function (c) { list.appendChild(appBox(c)); });
  }).catch(function () {
    var list = document.getElementById('list');
    list.innerHTML = '';
    list.appendChild(el('p', { class: 'msg err', text: t('oauthapps.err_generic', 'Something went wrong, please try again.') }));
  });
}
if (window.I18N) I18N.ready(load); else load();
</script>
</body>
</html>`))
