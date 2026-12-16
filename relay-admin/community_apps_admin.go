package main

// Staff review for Community Apps submissions (client certificate, like the
// rest of /admin/). Approving publishes an app straight to the eShop;
// disabling takes a live app down until the developer fixes it. All state
// lives in account-proxy; this page calls its loopback-only
// /internal/community-apps/ API.

import (
	"html/template"
	"net/http"
	"strconv"
)

func registerCommunityAppsAdmin() {
	http.HandleFunc("/admin/apps/", requireClientCert(adminApps))
	http.HandleFunc("/admin/apps/review", requireClientCert(adminAppsReview))
	http.HandleFunc("/admin/apps/snapshot/", requireClientCert(adminAppsSnapshot))
}

var adminAppStatuses = []string{"pending_review", "live", "rejected", "disabled", "draft"}

func adminApps(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin/apps/" {
		http.NotFound(w, r)
		return
	}
	status := r.URL.Query().Get("status")
	valid := false
	for _, s := range adminAppStatuses {
		valid = valid || s == status
	}
	if !valid {
		status = "pending_review"
	}

	var apps []communityApp
	var err error
	if status == "pending_review" {
		err = communityAppsCall("GET", "/pending", nil, &apps)
	} else {
		// account-proxy has no generic by-status listing beyond "pending";
		// pull each developer's apps isn't practical here, so list pending
		// plus whichever status tab was asked for via the same endpoint
		// account-proxy exposes for staff: reuse /pending for the default
		// tab and fall back to an explicit per-status internal call.
		err = communityAppsCall("GET", "/by-status?status="+status, nil, &apps)
	}
	type appWithBuilds struct {
		communityApp
		Builds []communityAppBuild
	}
	items := make([]appWithBuilds, 0, len(apps))
	for _, a := range apps {
		var builds []communityAppBuild
		communityAppsCall("GET", "/"+strconv.FormatInt(a.ID, 10)+"/builds", nil, &builds)
		if len(builds) > 8 {
			builds = builds[:8]
		}
		items = append(items, appWithBuilds{communityApp: a, Builds: builds})
	}

	msg := r.URL.Query().Get("msg")
	delID, _ := strconv.ParseInt(r.URL.Query().Get("del_id"), 10, 64)
	w.Header().Set("Content-Type", "text/html")
	if execErr := adminAppsTmpl.Execute(w, map[string]any{
		"Status": status, "Statuses": adminAppStatuses, "Apps": items, "Msg": msg, "Err": errString(err),
		"DelID": delID, "DelCode": r.URL.Query().Get("del_code"),
	}); execErr != nil {
		http.Error(w, execErr.Error(), http.StatusInternalServerError)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func adminAppsReview(w http.ResponseWriter, r *http.Request) {
	back := "/rvt/admin/apps/"
	if r.Method != http.MethodPost {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	action := r.FormValue("action")
	note := r.FormValue("note")
	from := r.FormValue("from")
	redirect := func(msg string) {
		http.Redirect(w, r, back+"?status="+template.URLQueryEscaper(from)+"&msg="+template.URLQueryEscaper(msg), http.StatusSeeOther)
	}

	if action == "delete-request" {
		var res struct {
			Code string `json:"code"`
		}
		if err := communityAppsCall("POST", "/"+id+"/delete/request", nil, &res); err != nil {
			redirect("Failed: " + err.Error())
			return
		}
		http.Redirect(w, r, back+"?status="+template.URLQueryEscaper(from)+"&del_id="+id+"&del_code="+template.URLQueryEscaper(res.Code)+
			"&msg="+template.URLQueryEscaper("Type the code shown below to permanently delete app #"+id+"."), http.StatusSeeOther)
		return
	}
	if action == "delete-confirm" {
		code := r.FormValue("code")
		if err := communityAppsCall("POST", "/"+id+"/delete/confirm", map[string]any{"code": code}, nil); err != nil {
			http.Redirect(w, r, back+"?status="+template.URLQueryEscaper(from)+"&del_id="+id+"&msg="+template.URLQueryEscaper("Failed: "+err.Error()), http.StatusSeeOther)
			return
		}
		redirect("App #" + id + " permanently deleted.")
		return
	}

	path := map[string]string{"approve": "/approve", "reject": "/reject", "disable": "/disable", "enable": "/enable"}[action]
	if path == "" {
		redirect("Unknown action.")
		return
	}
	if action == "reject" && note == "" {
		redirect("A rejection needs a note for the developer.")
		return
	}
	var app communityApp
	if err := communityAppsCall("POST", "/"+id+path, map[string]any{"note": note}, &app); err != nil {
		redirect("Failed: " + err.Error())
		return
	}
	done := map[string]string{"approve": "approved and published", "reject": "rejected", "disable": "disabled", "enable": "re-enabled"}[action]
	redirect("App #" + id + " " + done + ".")
}

func adminAppsSnapshot(w http.ResponseWriter, r *http.Request) {
	rest := r.URL.Path[len("/admin/apps/snapshot/"):]
	id, buildID, ok := cutPath(rest)
	if !ok {
		http.NotFound(w, r)
		return
	}
	communityAppsProxyDownload(w, r, "/"+id+"/snapshot/"+buildID)
}

func cutPath(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

var adminAppsTmpl = template.Must(template.New("admin-apps").Funcs(template.FuncMap{
	"count": func(apps []communityApp, status string) int {
		n := 0
		for _, a := range apps {
			if a.Status == status {
				n++
			}
		}
		return n
	},
}).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Community Apps review</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem}
a{color:#2563eb}
.tabs{display:flex;gap:.5rem;margin:1rem 0 1.5rem;flex-wrap:wrap}
.tabs a{text-decoration:none;border:1px solid #e4e4e7;border-radius:999px;padding:.3rem .9rem;color:#333;font-size:.9rem}
.tabs a.on{background:#2563eb;border-color:#2563eb;color:#fff}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.err{background:#fee2e2;border:1px solid #fecaca;color:#991b1b;padding:.5rem 1rem;border-radius:6px;margin-bottom:1rem;font-size:.9rem}
.item{border:1px solid #e4e4e7;border-radius:10px;padding:1rem;margin-bottom:1rem}
h2{font-size:1.05rem;margin:0 0 .25rem;word-break:break-word}
.meta{font-size:.8rem;color:#666;margin-bottom:.4rem}
.desc{font-size:.875rem;white-space:pre-wrap;margin-bottom:.4rem}
.gitlink{font-family:monospace;font-size:.8rem;word-break:break-all;color:#555;margin-bottom:.4rem}
.verified{color:#4f46e5;font-weight:600}
.note{font-size:.85rem;background:#fff7ed;border:1px solid #fed7aa;border-radius:6px;padding:.4rem .7rem;margin-bottom:.5rem;white-space:pre-wrap}
form{display:flex;gap:.4rem;align-items:flex-start;margin:.4rem 0 0;flex-wrap:wrap}
textarea{font:inherit;font-size:.85rem;border:1px solid #d1d5db;border-radius:4px;padding:.3rem .5rem;width:260px;min-height:2.2rem}
button{font:inherit;cursor:pointer;border:none;border-radius:4px;padding:.35rem .8rem;font-size:.85rem}
.ok{background:#dcfce7;color:#166534}.no{background:#fee2e2;color:#991b1b}.re{background:#e0e7ff;color:#3730a3}
.empty{color:#666}
.snap{font-size:.8rem}
.del-confirm{margin-top:.5rem;background:#fff1f2;border:1px solid #fecdd3;border-radius:8px;padding:.6rem .75rem;font-size:.85rem;width:100%}
.del-confirm input[type=text]{width:8rem;text-transform:uppercase}
.del-code{font-family:monospace;font-weight:700;letter-spacing:.1em;background:#fff;border:1px solid #fecdd3;border-radius:4px;padding:.1rem .4rem}
</style>
</head>
<body>
<p><a href="/rvt/admin/">← Back to admin</a></p>
<h1>Community Apps review</h1>
<p class="meta">Players build these with the Revivetendo SDK on <a href="/rvt/my/apps" target="_blank">My Apps</a>. Approving puts an app live in the Community Apps channel on the 3DS eShop right away; disabling takes a live app down until its developer fixes it. A developer with one approved app auto-approves afterward, so this queue is mostly first submissions.</p>
{{if .Msg}}<div class="msg">{{.Msg}}</div>{{end}}
{{if .Err}}<div class="err">{{.Err}}</div>{{end}}
<div class="tabs">{{$st := .Status}}{{range .Statuses}}<a href="?status={{.}}" class="{{if eq . $st}}on{{end}}">{{.}}</a>{{end}}</div>
{{range .Apps}}
<div class="item">
  <h2>{{.Name}}{{if .Verified}} <span class="verified">✓ verified developer</span>{{end}}</h2>
  <div class="meta">PID {{.PID}} · title ID {{.TitleID}} · {{if .Price}}{{.Price}} RevivetendoCoin{{else}}free{{end}} · created {{.CreatedAt}}</div>
  {{if .GitURL}}<div class="gitlink">{{.GitURL}}{{if .LastCommit}} @ {{.LastCommit}}{{end}}</div>{{end}}
  {{if .Description}}<div class="desc">{{.Description}}</div>{{end}}
  {{if .ReviewNote}}<div class="note">Note: {{.ReviewNote}}</div>{{end}}
  {{if or (eq .Status "pending_review") (eq .Status "rejected")}}
  <form method="post" action="/rvt/admin/apps/review"><input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="from" value="{{$st}}"><input type="hidden" name="action" value="approve"><button class="ok">Approve &amp; publish</button></form>
  {{end}}
  {{if eq .Status "pending_review"}}
  <form method="post" action="/rvt/admin/apps/review"><input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="from" value="{{$st}}"><input type="hidden" name="action" value="reject"><textarea name="note" placeholder="Reason, shown to the developer" required></textarea><button class="no">Reject</button></form>
  {{end}}
  {{if eq .Status "live"}}
  <form method="post" action="/rvt/admin/apps/review"><input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="from" value="{{$st}}"><input type="hidden" name="action" value="disable"><textarea name="note" placeholder="Reason, shown to the developer" required></textarea><button class="no">Disable</button></form>
  {{end}}
  {{if eq .Status "disabled"}}
  <form method="post" action="/rvt/admin/apps/review"><input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="from" value="{{$st}}"><input type="hidden" name="action" value="enable"><button class="re">Re-enable</button></form>
  {{end}}
  {{if .Builds}}<div class="snap">Builds:
  {{$appID := .ID}}{{range .Builds}} [{{.Kind}}/{{.Status}}{{if .GitCommit}} {{.GitCommit}}{{end}}{{if .HasSnapshot}} <a href="/rvt/admin/apps/snapshot/{{$appID}}/{{.ID}}">⬇ source</a>{{end}}]
  {{end}}</div>{{end}}
  <form method="post" action="/rvt/admin/apps/review" onsubmit="return confirm('Request a delete code for app #{{.ID}}?')"><input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="from" value="{{$st}}"><input type="hidden" name="action" value="delete-request"><button class="no">Delete…</button></form>
  {{if and (eq $.DelID .ID) (ne $.DelCode "")}}
  <form class="del-confirm" method="post" action="/rvt/admin/apps/review">
    <input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="from" value="{{$st}}"><input type="hidden" name="action" value="delete-confirm">
    <div>Permanently deletes this app, every build, every file, and takes it off the eShop if it's live. Type the code to confirm: <span class="del-code">{{$.DelCode}}</span></div>
    <input type="text" name="code" maxlength="6" placeholder="CODE" required>
    <button class="no">Permanently delete</button>
  </form>
  {{end}}
</div>
{{else}}<p class="empty">Nothing here.</p>{{end}}
</body>
</html>`))
