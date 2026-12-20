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
//	GET  /my/photos                      the page (photos rendered server-side)
//	POST /my/photos/upload               multipart, field "photo" (one) - redirects back
//	POST /my/photos/delete/{id}           delete one - redirects back
//	GET  /my/photos/thumb/{id}            thumbnail JPEG
//	GET  /my/photos/full/{id}              full JPEG (preview/lightbox)
//
// Plain <form> posts throughout, no JS at all: this page is opened on the
// 3DS's own Spider browser, which - like OLV's webview (same WebKit/NetFront
// lineage, see new-post-view.ts's own history) - turned out not to have
// fetch(), FormData, async/await, or arrow functions. A real multipart form
// submission with a redirect-after-post response needs none of that and has
// worked on every browser since the 1990s.
//
// One photo per submission on purpose, not userPhotosMaxPerUser at once -
// the 3DS's WiFi radio is slow enough that batching several photos into one
// multipart body reliably timed out before the upload even finished
// transferring, let alone before account-proxy got to process it.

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
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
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
	mux.HandleFunc("/my/photos/upload", myPhotosUpload)
	mux.HandleFunc("/my/photos/delete/", myPhotosDelete)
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

type myPhotosPageData struct {
	Photos []myPhotosPagePhoto
	Count  int
	Max    int
	Error  string
}

type myPhotosPagePhoto struct {
	ID int64
}

func myPhotosPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/my/photos" && r.URL.Path != "/my/photos/" {
		http.NotFound(w, r)
		return
	}
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/my/login", http.StatusFound)
		return
	}

	data := myPhotosPageData{Max: userPhotosMaxPerUser}
	var result struct {
		Photos []struct {
			ID int64 `json:"id"`
		} `json:"photos"`
	}
	if err := userPhotosCall("GET", "/?pid="+strconv.FormatInt(pid, 10), nil, &result); err != nil {
		data.Error = "Could not load your photos. Try again later."
	} else {
		for _, p := range result.Photos {
			data.Photos = append(data.Photos, myPhotosPagePhoto{ID: p.ID})
		}
		data.Count = len(data.Photos)
	}
	if msg := r.URL.Query().Get("err"); msg != "" && data.Error == "" {
		data.Error = msg
	}

	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Cache-Control", "no-store")
	myPhotosTmpl.Execute(w, data)
}

// myPhotosUpload/myPhotosDelete are classic redirect-after-post handlers,
// not JSON APIs - see this file's own top doc comment for why.
func myPhotosUpload(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/my/login", http.StatusFound)
		return
	}
	log.Printf("my-photos: upload start pid=%d contentLength=%d", pid, r.ContentLength)
	// One photo at a time (see this file's top doc comment) - up to ~6MB,
	// plenty for a phone camera JPEG, plus multipart overhead.
	//
	// Drain the whole request body into one in-memory buffer FIRST, fully,
	// before touching multipart parsing at all - over the 3DS's slow,
	// trickling connection, letting ParseMultipartForm's own decoder read
	// straight off the network (interleaving boundary-parsing state with
	// slow reads) was the more fragile path. A plain io.ReadAll loop just
	// keeps reading until EOF or error, nothing fancier, then the complete
	// buffer is parsed as multipart entirely in memory - only once the
	// whole photo has actually arrived does any processing/storage begin.
	limited := http.MaxBytesReader(w, r.Body, 6<<20+1<<19)
	rawBody, err := io.ReadAll(limited)
	if err != nil {
		log.Printf("my-photos: upload pid=%d read body failed after %s: %v", pid, time.Since(start), err)
		http.Redirect(w, r, "/my/photos?err=Photo+too+large+(max+6MB)+or+connection+dropped.", http.StatusFound)
		return
	}
	log.Printf("my-photos: upload pid=%d body read (%d bytes) in %s", pid, len(rawBody), time.Since(start))

	contentType := r.Header.Get("Content-Type")
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		log.Printf("my-photos: upload pid=%d bad content-type %q: %v", pid, contentType, err)
		http.Redirect(w, r, "/my/photos?err=Upload+failed.+Try+again.", http.StatusFound)
		return
	}
	mr := multipart.NewReader(bytes.NewReader(rawBody), params["boundary"])
	var data []byte
	var seenParts []string
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("my-photos: upload pid=%d multipart parse failed (contentType=%q boundary=%q bodyLen=%d): %v",
				pid, contentType, params["boundary"], len(rawBody), err)
			http.Redirect(w, r, "/my/photos?err=Upload+failed.+Try+again.", http.StatusFound)
			return
		}
		seenParts = append(seenParts, part.FormName()+"/"+part.FileName())
		if part.FormName() != "photo" {
			part.Close()
			continue
		}
		data, err = io.ReadAll(part)
		part.Close()
		if err != nil {
			log.Printf("my-photos: upload pid=%d read part failed: %v", pid, err)
			http.Redirect(w, r, "/my/photos?err=Upload+failed.+Try+again.", http.StatusFound)
			return
		}
		break
	}
	if len(data) == 0 {
		// Diagnostic dump for whatever trips this up - raw boundary/header as
		// sent, which parts (if any) were actually found, and the first/last
		// bytes of the body so a boundary-framing mismatch is visible without
		// needing to catch it live again.
		head := rawBody
		if len(head) > 200 {
			head = head[:200]
		}
		tail := rawBody
		if len(tail) > 120 {
			tail = tail[len(tail)-120:]
		}
		log.Printf("my-photos: upload pid=%d no photo part found; contentType=%q boundary=%q bodyLen=%d partsSeen=%v head=%q tail=%q",
			pid, contentType, params["boundary"], len(rawBody), seenParts, head, tail)
		http.Redirect(w, r, "/my/photos?err=No+photo+selected.", http.StatusFound)
		return
	}
	image := base64.StdEncoding.EncodeToString(data)

	var result struct {
		Created []any `json:"created"`
		Skipped int   `json:"skipped"`
	}
	if err := userPhotosCall("POST", "/upload", map[string]any{"pid": pid, "images": []string{image}}, &result); err != nil {
		log.Printf("my-photos: upload pid=%d account-proxy call failed after %s: %v", pid, time.Since(start), err)
		http.Redirect(w, r, "/my/photos?err=Upload+failed.+Try+again.", http.StatusFound)
		return
	}
	log.Printf("my-photos: upload pid=%d done in %s created=%d skipped=%d", pid, time.Since(start), len(result.Created), result.Skipped)
	if result.Skipped > 0 {
		http.Redirect(w, r, "/my/photos?err=Library+full+at+"+strconv.Itoa(userPhotosMaxPerUser)+".", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/my/photos", http.StatusFound)
}

func myPhotosDelete(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/my/login", http.StatusFound)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/my/photos/delete/")
	if id != "" {
		userPhotosCall("POST", "/"+id+"/delete", map[string]any{"pid": pid}, nil)
	}
	http.Redirect(w, r, "/my/photos", http.StatusFound)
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
form.logout-form{display:inline;margin:0}
button.logout-btn{background:none;border:none;color:#dc2626;font-size:.875rem;cursor:pointer;padding:0;text-decoration:underline}
.intro{color:#444;font-size:.9rem;line-height:1.45}
.upload{border:1px dashed #cbd5e1;border-radius:8px;padding:1rem;margin:1rem 0 1.5rem;text-align:center}
.upload input[type=file]{margin-bottom:.5rem}
button.submit{background:#2563eb;color:#fff;border:none;border-radius:6px;padding:.5rem 1.1rem;font:inherit;cursor:pointer}
.msg.err{color:#991b1b;font-size:.875rem;margin-bottom:1rem}
.count{font-size:.8rem;color:#666;margin-bottom:.5rem}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(110px,1fr));gap:.6rem}
.cell{position:relative;border:1px solid #e4e4e7;border-radius:8px;overflow:hidden;aspect-ratio:1/1;background:#f4f4f5}
.cell img{width:100%;height:100%;object-fit:cover;display:block}
.cell form{position:absolute;top:4px;right:4px;margin:0}
.cell button{background:rgba(220,38,38,.9);color:#fff;border:none;border-radius:999px;width:22px;height:22px;font-size:13px;line-height:1;cursor:pointer}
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
<p class="intro">Photo management for your 3DS Miiverse posts. Upload photos here on your 3DS, then pick one when posting. One photo at a time, max 6MB - uploading several at once is more likely to time out on the 3DS's connection.</p>

{{if .Error}}<p class="msg err">{{.Error}}</p>{{end}}

<div class="upload">
  <form method="post" action="/my/photos/upload" enctype="multipart/form-data">
    <input type="file" name="photo" accept="image/jpeg,image/png"><br>
    <button class="submit" type="submit">Upload</button>
  </form>
</div>

<div class="count">{{.Count}} / {{.Max}} photos</div>
{{if .Photos}}
<div class="grid">
{{range .Photos}}
  <div class="cell">
    <img src="/my/photos/thumb/{{.ID}}" loading="lazy">
    <form method="post" action="/my/photos/delete/{{.ID}}">
      <button type="submit">&times;</button>
    </form>
  </div>
{{end}}
</div>
{{else}}
<p class="empty">No photos yet - upload some above.</p>
{{end}}
</body>
</html>`))
