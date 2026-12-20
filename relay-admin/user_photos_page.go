package main

// Player-facing "3DS Photos" page: opened on the 3DS's own real browser
// (Spider), not OLV - upload up to userPhotosMaxPerUser images from its
// native file picker (this is the whole point - neither OLV nor PNOTE_AP
// can do a reliable native picker on 3DS, see patches/miiverse's
// history) and manage (delete) them. Juxtaposition's new-post view picks
// from this same library instead. All real storage lives in
// account-proxy (/internal/photos/...); this page is a thin client of
// it, same pattern as My Apps. 3DS-only and self-contained on purpose
// (see registerUserPhotos's own doc comment) - no links out to the rest
// of the (desktop-oriented) Revivetendo dashboard.
//
//	GET  /my/photos                      the page
//	GET  /my/photos/api/list              own photos
//	POST /my/photos/api/upload            multipart, field "photos" (multiple)
//	POST /my/photos/api/delete/{id}         delete one
//	GET  /my/photos/thumb/{id}              thumbnail JPEG
//	GET  /my/photos/full/{id}               full JPEG (preview/lightbox)

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
)

const userPhotosMaxPerUser = 25
const userPhotosAPIBase = "http://127.0.0.1:9191/internal/photos"

// registerUserPhotos registers on its OWN mux (served only on
// 3dsphotos.nicoch.net, see main.go's photos listener) rather
// than the shared http.DefaultServeMux that backs the real dashboard
// (port 9004) - that mux also carries every other /my/* page (apps,
// videos, oauth-apps, account, ...), none of which this 3DS-facing,
// differently-TLS'd domain should expose. Login/logout are their own
// small handlers below for the same reason: the dashboard's versions
// hardcode /rvt/-prefixed redirects and a Path=/rvt/ session cookie that
// only make sense behind revivetendo-dashboard's prefix-stripping proxy.
func registerUserPhotos(mux *http.ServeMux) {
	mux.HandleFunc("/", photosRootHandler)
	mux.HandleFunc("/my/", photosRootHandler)
	mux.HandleFunc("/my/login", photosLoginHandler)
	mux.HandleFunc("/my/logout", photosLogoutHandler)
	mux.HandleFunc("/my/photos", myPhotosPage)
	mux.HandleFunc("/my/photos/", myPhotosPage)
	mux.HandleFunc("/my/photos/api/list", myPhotosList)
	mux.HandleFunc("/my/photos/api/upload", myPhotosUpload)
	mux.HandleFunc("/my/photos/api/delete/", myPhotosDelete)
	mux.HandleFunc("/my/photos/thumb/", myPhotosServe("thumb"))
	mux.HandleFunc("/my/photos/full/", myPhotosServe("full"))
}

func photosRootHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/my/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/my/photos", http.StatusFound)
}

// photosLoginHandler/photosLogoutHandler reuse the dashboard's own
// password-check helpers (webPasswordHash etc., defined in main.go) -
// just not its path-hardcoded handler functions or cookie Path.
func photosLoginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		if _, ok := mySessionPID(r); ok {
			http.Redirect(w, r, "/my/photos", http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		photosLoginTmpl.Execute(w, photosLoginData{})
		return
	}

	pnid := strings.TrimSpace(r.FormValue("pnid"))
	password := r.FormValue("password")

	render := func(d photosLoginData) {
		d.PNID = pnid
		w.Header().Set("Content-Type", "text/html")
		photosLoginTmpl.Execute(w, d)
	}
	fail := func(e loginError) {
		render(photosLoginData{Error: e.text})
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
			fail(errLoginNotOn)
			return
		}
		fail(errLoginNoPw)
		return
	}
	h := sha256.Sum256([]byte(password))
	if hex.EncodeToString(h[:]) != storedHash {
		if webPasswordFailed(pnid) {
			log.Printf("[my-photos] %q locked for %s after %d wrong web passwords", pnid, webPasswordLockout, webPasswordMaxFails)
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
		Name:     "my_session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		MaxAge:   86400 * 7,
	})
	http.Redirect(w, r, "/my/photos", http.StatusSeeOther)
}

func photosLogoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/my/photos", http.StatusSeeOther)
		return
	}
	if c, err := r.Cookie("my_session"); err == nil {
		oauthRevokeToken(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:   "my_session",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	http.Redirect(w, r, "/my/photos", http.StatusSeeOther)
}

type photosLoginData struct {
	PNID  string
	Error string
}

var photosLoginTmpl = template.Must(template.New("photos-login").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Sign In — 3DS Photos</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:360px;margin:3rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem;margin-bottom:1rem}
label{display:block;font-size:.85rem;margin:.6rem 0 .2rem}
input{width:100%;box-sizing:border-box;padding:.5rem;border:1px solid #cbd5e1;border-radius:6px;font:inherit}
button{margin-top:1rem;background:#2563eb;color:#fff;border:none;border-radius:6px;padding:.55rem 1.1rem;font:inherit;cursor:pointer}
.err{color:#991b1b;font-size:.85rem;margin-top:.8rem}
</style>
</head>
<body>
<h1>Sign in to 3DS Photos</h1>
<form method="post" action="/my/login">
<label for="pnid">PNID</label>
<input id="pnid" name="pnid" value="{{.PNID}}" autocapitalize="none" autocorrect="off">
<label for="password">Web password</label>
<input id="password" name="password" type="password">
<button type="submit">Sign in</button>
</form>
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
</body>
</html>`))

func userPhotosCall(method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, userPhotosAPIBase+path, reader)
	if err != nil {
		return err
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s", string(respBody))
	}
	if out != nil {
		return json.Unmarshal(respBody, out)
	}
	return nil
}

func myPhotosPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/my/photos" && r.URL.Path != "/my/photos/" {
		http.NotFound(w, r)
		return
	}
	if _, ok := mySessionPID(r); !ok {
		http.Redirect(w, r, "/my/login", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Cache-Control", "no-store")
	myPhotosTmpl.Execute(w, nil)
}

func myPhotosList(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	var result struct {
		OK     bool `json:"ok"`
		Photos []struct {
			ID        int64  `json:"id"`
			CreatedAt string `json:"created_at"`
		} `json:"photos"`
	}
	if err := userPhotosCall("GET", "/?pid="+strconv.FormatInt(pid, 10), nil, &result); err != nil {
		jsonOutRA(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "photos": result.Photos, "max": userPhotosMaxPerUser})
}

func myPhotosUpload(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	// 25 photos at up to ~8MB each (phone camera JPEGs) plus form overhead.
	r.Body = http.MaxBytesReader(w, r.Body, 25*8<<20+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "upload too large"})
		return
	}
	files := r.MultipartForm.File["photos"]
	if len(files) == 0 {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "no photos sent"})
		return
	}

	images := make([]string, 0, len(files))
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			continue
		}
		data, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			continue
		}
		images = append(images, base64.StdEncoding.EncodeToString(data))
	}

	var result struct {
		OK      bool  `json:"ok"`
		Created []any `json:"created"`
		Skipped int   `json:"skipped"`
	}
	if err := userPhotosCall("POST", "/upload", map[string]any{"pid": pid, "images": images}, &result); err != nil {
		jsonOutRA(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true, "created": len(result.Created), "skipped": result.Skipped})
}

func myPhotosDelete(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		jsonOutRA(w, http.StatusUnauthorized, map[string]any{"error": "sign in first"})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/my/photos/api/delete/")
	if id == "" {
		jsonOutRA(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
		return
	}
	if err := userPhotosCall("POST", "/"+id+"/delete", map[string]any{"pid": pid}, nil); err != nil {
		jsonOutRA(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	jsonOutRA(w, http.StatusOK, map[string]any{"ok": true})
}

func myPhotosServe(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pid, ok := mySessionPID(r)
		if !ok {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/my/photos/"+kind+"/")
		if id == "" {
			http.NotFound(w, r)
			return
		}
		resp, err := http.Get(userPhotosAPIBase + "/" + id + "/" + kind + "?pid=" + strconv.FormatInt(pid, 10))
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			http.NotFound(w, r)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		io.Copy(w, resp.Body)
	}
}

var myPhotosTmpl = template.Must(template.New("my-photos").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>3DS Photos — Revivetendo</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:720px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem;margin-bottom:.5rem}
.nav{display:flex;align-items:center;gap:.5rem;margin-bottom:1.5rem;font-size:.875rem}
.nav a{color:#2563eb}
form.logout-form{display:inline;margin:0}
button.logout-btn{background:none;border:none;color:#dc2626;font-size:.875rem;cursor:pointer;padding:0;text-decoration:underline}
.intro{color:#444;font-size:.9rem;line-height:1.45}
.upload{border:1px dashed #cbd5e1;border-radius:8px;padding:1rem;margin:1rem 0 1.5rem;text-align:center}
.upload input[type=file]{margin-bottom:.5rem}
button.submit{background:#2563eb;color:#fff;border:none;border-radius:6px;padding:.5rem 1.1rem;font:inherit;cursor:pointer}
button.submit:disabled{opacity:.6;cursor:default}
.msg{font-size:.875rem;margin-top:.6rem;min-height:1.2em}
.msg.err{color:#991b1b}.msg.ok{color:#166534}
.count{font-size:.8rem;color:#666;margin-bottom:.5rem}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(110px,1fr));gap:.6rem}
.cell{position:relative;border:1px solid #e4e4e7;border-radius:8px;overflow:hidden;aspect-ratio:1/1;background:#f4f4f5}
.cell img{width:100%;height:100%;object-fit:cover;display:block}
.cell button{position:absolute;top:4px;right:4px;background:rgba(220,38,38,.9);color:#fff;border:none;border-radius:999px;width:22px;height:22px;font-size:13px;line-height:1;cursor:pointer}
.empty{color:#666;font-size:.9rem}
</style>
</head>
<body>
<div class="nav">
  <form class="logout-form" method="post" action="/my/logout">
    <button class="logout-btn" type="submit">Sign out</button>
  </form>
</div>
<h1>3DS Photos</h1>
<p class="intro">Photo management for your 3DS Miiverse posts. Upload photos here on your 3DS, then pick one when posting.</p>

<div class="upload">
  <form id="upload-form">
    <input id="file-input" type="file" accept="image/jpeg,image/png" multiple><br>
    <button id="upload-btn" class="submit" type="submit">Upload</button>
  </form>
  <div id="upload-msg" class="msg"></div>
</div>

<div id="count" class="count"></div>
<div id="grid" class="grid"></div>

<script>
const MAX = 25;
function esc(s){return String(s).replace(/[&<>"']/g, c => ({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));}

async function load() {
  const res = await fetch('/my/photos/api/list');
  const data = await res.json();
  if (!data.ok) return;
  document.getElementById('count').textContent = data.photos.length + ' / ' + data.max + ' photos';
  const grid = document.getElementById('grid');
  if (data.photos.length === 0) {
    grid.innerHTML = '<p class="empty">No photos yet - upload some above.</p>';
    return;
  }
  grid.innerHTML = data.photos.map(p =>
    '<div class="cell" data-id="' + p.id + '">' +
      '<img src="/my/photos/thumb/' + p.id + '" loading="lazy">' +
      '<button type="button" data-del="' + p.id + '">&times;</button>' +
    '</div>'
  ).join('');
}

document.getElementById('grid').addEventListener('click', async (e) => {
  const id = e.target.getAttribute('data-del');
  if (!id) return;
  if (!confirm('Delete this photo?')) return;
  const res = await fetch('/my/photos/api/delete/' + id, { method: 'POST' });
  const data = await res.json();
  if (data.ok) load();
  else alert(data.error || 'Delete failed.');
});

document.getElementById('upload-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const input = document.getElementById('file-input');
  const msg = document.getElementById('upload-msg');
  const btn = document.getElementById('upload-btn');
  if (!input.files.length) return;
  const fd = new FormData();
  for (const f of input.files) fd.append('photos', f);
  btn.disabled = true;
  msg.className = 'msg';
  msg.textContent = 'Uploading...';
  try {
    const res = await fetch('/my/photos/api/upload', { method: 'POST', body: fd });
    const data = await res.json();
    if (!data.ok) throw new Error(data.error || 'Upload failed.');
    msg.className = 'msg ok';
    msg.textContent = data.skipped
      ? ('Uploaded ' + data.created + ' photo(s); ' + data.skipped + ' skipped (library full at ' + MAX + ').')
      : ('Uploaded ' + data.created + ' photo(s).');
    input.value = '';
    load();
  } catch (err) {
    msg.className = 'msg err';
    msg.textContent = err.message;
  } finally {
    btn.disabled = false;
  }
});

load();
</script>
</body>
</html>`))
