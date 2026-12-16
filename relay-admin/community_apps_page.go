package main

// Player-facing "My Apps" page: configure a community 3DS homebrew app,
// download the Revivetendo SDK, point it at a git repo, sync the source and
// trigger a sandboxed build (dev -> raw downloadable .cia, release -> goes
// to account-proxy's review queue, or straight live if the developer is
// already verified). All real work happens in account-proxy
// (/internal/community-apps/...); this page is a thin JSON client of it,
// same pattern as My Videos.
//
//	GET  /my/apps                     the page
//	GET  /my/apps/api/list             own apps
//	POST /my/apps/api/create            {name, description, git_url, price} -> app
//	POST /my/apps/api/config            {id, name, description, git_url, price} -> app
//	POST /my/apps/api/sync               {id} -> {build_id}
//	POST /my/apps/api/build               {id, kind: dev|release} -> {build_id}
//	GET  /my/apps/api/builds?id=N        recent builds for an app
//	POST /my/apps/api/delete/request     {id} -> {code}   (random code to type back)
//	POST /my/apps/api/delete/confirm     {id, code} -> deletes the app for good
//	GET  /my/apps/download/{id}           own dev build .cia
//	GET  /my/apps/sdk                     the Revivetendo SDK .zip

import (
	"html/template"
	"net/http"
	"strconv"
	"strings"
)

func registerCommunityApps() {
	http.HandleFunc("/my/apps", myAppsPage)
	http.HandleFunc("/my/apps/", myAppsPage)
	http.HandleFunc("/my/apps/api/list", myAppsList)
	http.HandleFunc("/my/apps/api/create", myAppsCreate)
	http.HandleFunc("/my/apps/api/config", myAppsConfig)
	http.HandleFunc("/my/apps/api/sync", myAppsSync)
	http.HandleFunc("/my/apps/api/build", myAppsBuild)
	http.HandleFunc("/my/apps/api/builds", myAppsBuilds)
	http.HandleFunc("/my/apps/api/delete/request", myAppsDeleteRequest)
	http.HandleFunc("/my/apps/api/delete/confirm", myAppsDeleteConfirm)
	http.HandleFunc("/my/apps/download/", myAppsDownload)
	http.HandleFunc("/my/apps/sdk", myAppsSDK)

	registerCommunityAppsAdmin()
}

func myAppsPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/my/apps" && r.URL.Path != "/my/apps/" {
		http.NotFound(w, r)
		return
	}
	if _, ok := mySessionPID(r); !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Cache-Control", "no-store")
	myAppsTmpl.Execute(w, nil)
}

func myAppsList(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var apps []communityApp
	if err := communityAppsCall("GET", "?pid="+strconv.FormatInt(pid, 10), nil, &apps); err != nil {
		jsonOutRA(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "apps": apps})
}

func myAppsCreate(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		GitURL      string `json:"git_url"`
		Price       int    `json:"price"`
	}
	if err := decodeBodyRA(r, &req); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	var app communityApp
	body := map[string]any{"pid": pid, "name": req.Name, "description": req.Description, "git_url": req.GitURL, "price": req.Price}
	if err := communityAppsCall("POST", "/create", body, &app); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "app": app})
}

func myAppsConfig(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		GitURL      string `json:"git_url"`
		Price       int    `json:"price"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ID == 0 {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	var app communityApp
	body := map[string]any{"pid": pid, "name": req.Name, "description": req.Description, "git_url": req.GitURL, "price": req.Price}
	if err := communityAppsCall("POST", "/"+strconv.FormatInt(req.ID, 10)+"/config", body, &app); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "app": app})
}

func myAppsSync(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ID == 0 {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	var res struct {
		BuildID int64 `json:"build_id"`
	}
	if err := communityAppsCall("POST", "/"+strconv.FormatInt(req.ID, 10)+"/sync", map[string]any{"pid": pid}, &res); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "build_id": res.BuildID})
}

func myAppsBuild(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ID   int64  `json:"id"`
		Kind string `json:"kind"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ID == 0 {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	var res struct {
		BuildID int64 `json:"build_id"`
	}
	if err := communityAppsCall("POST", "/"+strconv.FormatInt(req.ID, 10)+"/build", map[string]any{"pid": pid, "kind": req.Kind}, &res); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "build_id": res.BuildID})
}

func myAppsBuilds(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "id required"})
		return
	}
	var builds []communityAppBuild
	if err := communityAppsCall("GET", "/"+id+"/builds?pid="+strconv.FormatInt(pid, 10), nil, &builds); err != nil {
		jsonOutRA(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "builds": builds})
}

func myAppsDeleteRequest(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ID == 0 {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	var res struct {
		Code string `json:"code"`
	}
	if err := communityAppsCall("POST", "/"+strconv.FormatInt(req.ID, 10)+"/delete/request", map[string]any{"pid": pid}, &res); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "code": res.Code})
}

func myAppsDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var req struct {
		ID   int64  `json:"id"`
		Code string `json:"code"`
	}
	if err := decodeBodyRA(r, &req); err != nil || req.ID == 0 {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if err := communityAppsCall("POST", "/"+strconv.FormatInt(req.ID, 10)+"/delete/confirm", map[string]any{"pid": pid, "code": req.Code}, nil); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true})
}

func myAppsDownload(w http.ResponseWriter, r *http.Request) {
	pid, ok := parsePID(r)
	if !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/my/apps/download/")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	communityAppsProxyDownload(w, r, "/"+id+"/download?pid="+strconv.FormatInt(pid, 10))
}

func myAppsSDK(w http.ResponseWriter, r *http.Request) {
	if _, ok := mySessionPID(r); !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}
	communityAppsProxyDownload(w, r, "/sdk/download")
}

var myAppsTmpl = template.Must(template.New("my-apps").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>My Apps — Revivetendo</title>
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
.sdk{display:flex;align-items:center;gap:.75rem;background:#f8fafc;border:1px solid #e2e8f0;border-radius:8px;padding:.75rem 1rem;margin:1rem 0 1.5rem;font-size:.9rem}
.sdk a{background:#2563eb;color:#fff;text-decoration:none;border-radius:6px;padding:.4rem .9rem;font-size:.85rem}
label{display:block;font-size:.8rem;font-weight:600;color:#555;margin:1rem 0 .3rem}
input[type=text],textarea,select{width:100%;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.5rem .75rem;font:inherit}
textarea{min-height:3.5rem;resize:vertical}
.price-row{display:flex;gap:.6rem;align-items:center}
.price-row input[type=number]{width:7rem;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.5rem .6rem;font:inherit}
.price-row label.check{display:flex;gap:.4rem;align-items:center;font-weight:400;font-size:.875rem;margin:0}
button.submit{margin-top:1.25rem;background:#2563eb;color:#fff;border:none;border-radius:6px;padding:.6rem 1.1rem;font:inherit;cursor:pointer}
button.submit:disabled{opacity:.6;cursor:default}
.msg{font-size:.875rem;margin-top:.6rem;min-height:1.2em}
.msg.err{color:#991b1b}.msg.ok{color:#166534}
.app{border:1px solid #e4e4e7;border-radius:10px;padding:1rem;margin-bottom:1rem}
.app h3{font-size:1.05rem;margin:0 0 .25rem;word-break:break-word}
.st{display:inline-block;font-size:.75rem;border-radius:999px;padding:.1rem .6rem;margin-bottom:.35rem}
.st-draft{background:#f4f4f5;color:#52525b}.st-pending_review{background:#fef9c3;color:#854d0e}
.st-live{background:#dcfce7;color:#166534}.st-rejected,.st-disabled{background:#fee2e2;color:#991b1b}
.meta{font-size:.8rem;color:#666;margin-bottom:.4rem}
.note{font-size:.85rem;background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.35rem .6rem;margin:.4rem 0;white-space:pre-wrap}
.verified{color:#4f46e5;font-weight:600}
fieldset{border:1px solid #e4e4e7;border-radius:8px;padding:.75rem 1rem;margin-top:.5rem}
legend{font-size:.8rem;color:#666;padding:0 .4rem}
.acts{display:flex;gap:.5rem;flex-wrap:wrap;margin-top:.6rem}
.acts button,.acts a{font:inherit;font-size:.85rem;cursor:pointer;border:none;border-radius:6px;padding:.35rem .8rem;text-decoration:none;color:#222}
.btn-sync{background:#e0e7ff;color:#3730a3}.btn-dev{background:#f4f4f5;color:#333}.btn-rel{background:#2563eb;color:#fff}
.builds{margin-top:.6rem;font-size:.8rem;color:#555}
.builds .b{display:flex;gap:.5rem;padding:.2rem 0;border-top:1px solid #f4f4f5}
.b-success{color:#166534}.b-failed{color:#991b1b}.b-queued,.b-building{color:#854d0e}
.empty{color:#666;font-size:.9rem}
.gitlink{font-family:monospace;font-size:.8rem;word-break:break-all;color:#555}
.btn-del{background:#fee2e2;color:#991b1b}
.del-confirm{margin-top:.5rem;background:#fff1f2;border:1px solid #fecdd3;border-radius:8px;padding:.6rem .75rem;font-size:.85rem}
.del-confirm input{width:8rem;display:inline-block;box-sizing:border-box;border:1px solid #d1d5db;border-radius:6px;padding:.3rem .5rem;font:inherit;text-transform:uppercase;margin-right:.4rem}
.del-code{font-family:monospace;font-weight:700;letter-spacing:.1em;background:#fff;border:1px solid #fecdd3;border-radius:4px;padding:.1rem .4rem}
</style>
</head>
<body data-i18n-page-title="apps.title">
<div class="nav">
  <a href="/rvt/user" data-i18n="user.back_landing">← Back to the dashboard</a>
  <span style="color:#d1d5db">|</span>
  <form class="logout-form" method="post" action="/rvt/my/logout">
    <button class="logout-btn" type="submit" data-i18n="nav.signout">Sign out</button>
  </form>
</div>
<h1 data-i18n="apps.h1">My Apps</h1>
<p class="intro" data-i18n="apps.intro">Build your own homebrew with the Revivetendo SDK and ship it through the Community Apps channel on the 3DS eShop. Each app gets its own title ID; releases go through staff review until you've had one app approved, after which future releases go live right away.</p>
<div class="sdk">
  <span data-i18n="apps.sdk_desc">Revivetendo — the SDK that wraps makerom/smdhtool/bannertool and fills in your app's metadata at build time.</span>
  <a href="/rvt/my/apps/sdk" download="revivetendo-sdk.zip" data-i18n="apps.sdk_download">Download SDK</a>
</div>

<h2 data-i18n="apps.new_h2">New app</h2>
<form id="create">
  <label for="name" data-i18n="apps.f_name">App name</label>
  <input id="name" type="text" maxlength="60" required>
  <label for="desc" data-i18n="apps.f_desc">Description</label>
  <textarea id="desc" maxlength="500"></textarea>
  <label for="git" data-i18n="apps.f_git">Git URL (https://)</label>
  <input id="git" type="text" placeholder="https://github.com/you/your-app.git" data-i18n-placeholder="apps.f_git_ph">
  <div class="price-row" style="margin-top:1rem">
    <label class="check"><input id="free" type="checkbox" checked> <span data-i18n="apps.f_free">Free download</span></label>
    <input id="price" type="number" min="1" max="10000" value="100" style="display:none">
    <span id="coinlabel" style="display:none;font-size:.875rem;color:#555">RevivetendoCoin</span>
  </div>
  <button class="submit" id="creategoBtn" type="submit" data-i18n="apps.create_btn">Create app</button>
  <div class="msg" id="createmsg"></div>
</form>

<h2 data-i18n="apps.yours_h2">Your apps</h2>
<div id="list"><p class="empty" data-i18n="apps.loading">Loading…</p></div>

<script>
(function () {
  function $(id) { return document.getElementById(id); }
  function api(method, url, body) {
    return fetch('/rvt/my/apps/api/' + url, {
      method: method, credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body)
    }).then(function (r) { return r.json().catch(function () { return {}; }).then(function (j) { j._status = r.status; return j; }); });
  }
  function el(tag, cls, text) { var e = document.createElement(tag); if (cls) e.className = cls; if (text !== undefined) e.textContent = text; return e; }
  function t(k, f) { return window.I18N ? I18N.t(k, f) : f; }
  function fmt(s, a) { return s.replace(/\{(\w+)\}/g, function (m, k) { return k in a ? String(a[k]) : m; }); }
  function apiErr(j) { return j.error || t('apps.err_generic', 'Something went wrong, please try again.'); }

  var STATUS = {
    draft: ['apps.st_draft', 'Draft'], pending_review: ['apps.st_pending', 'Waiting for staff review'],
    live: ['apps.st_live', 'Live on the eShop'], rejected: ['apps.st_rejected', 'Rejected'],
    disabled: ['apps.st_disabled', 'Disabled by staff']
  };
  function statusLabel(s) { var e = STATUS[s] || [null, s]; return t(e[0], e[1]); }
  var pollTimer = null;

  $('free').onchange = function () {
    var free = $('free').checked;
    $('price').style.display = free ? 'none' : '';
    $('coinlabel').style.display = free ? 'none' : '';
  };

  $('create').onsubmit = function (ev) {
    ev.preventDefault();
    var m = $('createmsg'), btn = $('creategoBtn');
    btn.disabled = true; m.className = 'msg'; m.textContent = '';
    api('POST', 'create', {
      name: $('name').value, description: $('desc').value, git_url: $('git').value,
      price: $('free').checked ? 0 : +$('price').value
    }).then(function (r) {
      btn.disabled = false;
      if (r.ok) {
        m.className = 'msg ok'; m.textContent = t('apps.created', 'Created.');
        $('name').value = ''; $('desc').value = ''; $('git').value = '';
        load();
      } else { m.className = 'msg err'; m.textContent = apiErr(r); }
    });
  };

  function buildRow(b) {
    var row = el('div', 'b');
    row.appendChild(el('span', 'b-' + b.status, '[' + b.kind + '] ' + b.status));
    if (b.git_commit) row.appendChild(el('span', '', b.git_commit.slice(0, 8)));
    if (b.log) row.appendChild(el('span', '', b.log));
    return row;
  }

  function appBox(a) {
    var box = el('div', 'app');
    box.appendChild(el('h3', '', a.name));
    box.appendChild(el('span', 'st st-' + a.status, statusLabel(a.status)));
    if (a.verified) box.appendChild(el('span', 'verified', ' ' + t('apps.verified', '✓ verified developer')));
    var priceText = a.price ? fmt(t('apps.price_coins', '{price} RevivetendoCoin'), { price: a.price }) : t('apps.free', 'free');
    var meta = fmt(t('apps.title_id', 'title ID {id}'), { id: a.title_id }) + ' · ' + priceText;
    box.appendChild(el('div', 'meta', meta));
    if (a.git_url) box.appendChild(el('div', 'gitlink', a.git_url));
    if (a.description) box.appendChild(el('div', 'meta', a.description));
    if (a.review_note) box.appendChild(el('div', 'note', a.review_note));

    var form = el('form');
    form.appendChild(Object.assign(document.createElement('input'), { type: 'hidden' }));
    var fs = el('fieldset'); fs.appendChild(el('legend', '', t('apps.edit_legend', 'Edit')));
    var nm = el('input'); nm.type = 'text'; nm.value = a.name; nm.maxLength = 60;
    var ds = el('textarea'); ds.value = a.description; ds.maxLength = 500;
    var gu = el('input'); gu.type = 'text'; gu.value = a.git_url; gu.placeholder = t('apps.f_git_ph', 'https://github.com/you/your-app.git');
    [el('label', '', t('apps.f_name', 'App name')), nm, el('label', '', t('apps.f_desc', 'Description')), ds, el('label', '', t('apps.f_git', 'Git URL')), gu].forEach(function (e) { fs.appendChild(e); });
    var pr = el('div', 'price-row');
    var free = Object.assign(document.createElement('input'), { type: 'checkbox' }); free.checked = !a.price;
    var freeLabel = el('label', 'check'); freeLabel.appendChild(free); freeLabel.appendChild(document.createTextNode(t('apps.f_free', 'Free download')));
    var price = Object.assign(document.createElement('input'), { type: 'number', min: 1, max: 10000 }); price.value = a.price || 100; price.style.display = a.price ? '' : 'none';
    var coinlabel = el('span', '', 'RevivetendoCoin'); coinlabel.style.display = a.price ? '' : 'none'; coinlabel.style.fontSize = '.875rem'; coinlabel.style.color = '#555';
    free.onchange = function () { price.style.display = free.checked ? 'none' : ''; coinlabel.style.display = free.checked ? 'none' : ''; };
    pr.appendChild(freeLabel); pr.appendChild(price); pr.appendChild(coinlabel);
    fs.appendChild(pr);
    var save = el('button', 'submit', t('apps.save_btn', 'Save changes')); save.type = 'button'; save.style.marginTop = '.75rem';
    var saveMsg = el('div', 'msg');
    save.onclick = function () {
      api('POST', 'config', { id: a.id, name: nm.value, description: ds.value, git_url: gu.value, price: free.checked ? 0 : +price.value }).then(function (r) {
        if (r.ok) { saveMsg.className = 'msg ok'; saveMsg.textContent = t('apps.saved', 'Saved.'); load(); }
        else { saveMsg.className = 'msg err'; saveMsg.textContent = apiErr(r); }
      });
    };
    fs.appendChild(save); fs.appendChild(saveMsg);
    box.appendChild(fs);

    var acts = el('div', 'acts');
    var actMsg = el('div', 'msg');
    function runAction(kind, label) {
      var btn = el('button', kind === 'sync' ? 'btn-sync' : (kind === 'dev' ? 'btn-dev' : 'btn-rel'), label);
      btn.onclick = function () {
        btn.disabled = true; actMsg.className = 'msg'; actMsg.textContent = t('apps.working', 'Working…');
        var call = kind === 'sync' ? api('POST', 'sync', { id: a.id }) : api('POST', 'build', { id: a.id, kind: kind });
        call.then(function (r) {
          btn.disabled = false;
          if (r.ok) { actMsg.className = 'msg ok'; actMsg.textContent = t('apps.started', 'Started — check below.'); pollBuilds(a.id, buildsBox); }
          else { actMsg.className = 'msg err'; actMsg.textContent = apiErr(r); }
        });
      };
      return btn;
    }
    if (!a.git_url) {
      acts.appendChild(el('span', 'meta', t('apps.set_git_first', 'Set a git URL above to sync and build.')));
    } else {
      acts.appendChild(runAction('sync', t('apps.sync_btn', 'Sync source')));
      acts.appendChild(runAction('dev', t('apps.build_dev_btn', 'Build (dev)')));
      acts.appendChild(runAction('release', t('apps.build_release_btn', 'Build (release)')));
    }
    var delBtn = el('button', 'btn-del', t('apps.delete_btn', 'Delete app')); delBtn.type = 'button';
    acts.appendChild(delBtn);
    box.appendChild(acts);
    box.appendChild(actMsg);
    if (a.has_dev_build) {
      var dl = el('a', '', t('apps.download_dev', 'Download dev build (.cia)')); dl.href = '/rvt/my/apps/download/' + a.id; dl.style.color = '#2563eb'; dl.style.fontSize = '.85rem'; dl.style.display = 'inline-block'; dl.style.marginTop = '.4rem';
      box.appendChild(dl);
    }

    var delBox = el('div', 'del-confirm'); delBox.style.display = 'none';
    box.appendChild(delBox);
    delBtn.onclick = function () {
      delBtn.disabled = true;
      api('POST', 'delete/request', { id: a.id }).then(function (r) {
        delBtn.disabled = false;
        if (!r.ok) { alert(apiErr(r)); return; }
        delBox.innerHTML = '';
        delBox.style.display = '';
        var warnText = a.status === 'live' ? ' ' + t('apps.delete_warning_live', 'This app is live — deleting it also takes it down from the eShop.') : '';
        delBox.appendChild(el('div', '', fmt(t('apps.delete_warning', 'Deleting "{name}" is permanent — builds, files and the title ID cannot be recovered.'), { name: a.name }) + warnText));
        var codeLine = el('div'); codeLine.style.margin = '.4rem 0';
        codeLine.appendChild(document.createTextNode(t('apps.delete_type_code', 'Type this code to confirm: ')));
        codeLine.appendChild(el('span', 'del-code', r.code));
        delBox.appendChild(codeLine);
        var input = el('input'); input.type = 'text'; input.maxLength = 6; input.placeholder = t('apps.delete_code_ph', 'CODE');
        var confirmBtn = el('button', 'btn-del', t('apps.delete_confirm_btn', 'Permanently delete'));
        var cancelBtn = el('button', '', t('apps.cancel_btn', 'Cancel')); cancelBtn.style.background = '#f4f4f5'; cancelBtn.style.color = '#333';
        var delMsg = el('div', 'msg');
        confirmBtn.onclick = function () {
          confirmBtn.disabled = true;
          api('POST', 'delete/confirm', { id: a.id, code: input.value }).then(function (r2) {
            confirmBtn.disabled = false;
            if (r2.ok) { load(); }
            else { delMsg.className = 'msg err'; delMsg.textContent = apiErr(r2); }
          });
        };
        cancelBtn.onclick = function () { delBox.style.display = 'none'; };
        delBox.appendChild(input); delBox.appendChild(confirmBtn); delBox.appendChild(cancelBtn); delBox.appendChild(delMsg);
      });
    };

    var buildsBox = el('div', 'builds');
    box.appendChild(buildsBox);
    loadBuilds(a.id, buildsBox);
    return box;
  }

  function loadBuilds(id, box) {
    api('GET', 'builds?id=' + id).then(function (r) {
      box.innerHTML = '';
      (r.builds || []).slice(0, 8).forEach(function (b) { box.appendChild(buildRow(b)); });
    });
  }

  var buildPollTimers = {};
  function pollBuilds(id, box) {
    clearTimeout(buildPollTimers[id]);
    loadBuilds(id, box);
    buildPollTimers[id] = setTimeout(function () { pollBuilds(id, box); }, 4000);
  }

  function load() {
    api('GET', 'list').then(function (j) {
      var list = $('list');
      list.innerHTML = '';
      var apps = j.apps || [];
      if (!apps.length) { list.appendChild(el('p', 'empty', t('apps.none', 'You haven\'t created an app yet.'))); return; }
      apps.forEach(function (a) { list.appendChild(appBox(a)); });
    });
  }
  if (window.I18N) I18N.ready(load); else load();
})();
</script>
` + localTimeScript + `
</body>
</html>`))
