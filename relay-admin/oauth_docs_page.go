package main

// /oauth/docs: public reference for the "Login with Revivetendo" OAuth2
// endpoints (see oauth.go for the implementation). No login required - this
// is developer reference material, like /my/ai-tools' MCP setup snippets,
// so (also like that page) the body text stays English-only; only the
// surrounding site chrome (nav links) is i18n'd.

import (
	"html/template"
	"net/http"
)

func init() {
	http.HandleFunc("/oauth/docs", oauthDocsPage)
}

func oauthDocsPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/oauth/docs" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	oauthDocsTmpl.Execute(w, nil)
}

var oauthDocsTmpl = template.Must(template.New("oauth-docs").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Login with Revivetendo — OAuth2 docs</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:760px;margin:2rem auto;padding:0 1rem;color:#222;background:#fff}
h1{font-size:1.5rem;margin-bottom:.4rem}
h2{font-size:1.15rem;margin:2.25rem 0 .5rem;border-top:1px solid #e5e7eb;padding-top:1.5rem}
h2:first-of-type{border-top:none;padding-top:0}
h3{font-size:.95rem;margin:1.25rem 0 .4rem;color:#333}
p,li{line-height:1.55}
.nav{display:flex;align-items:center;gap:.5rem;margin-bottom:1.5rem;font-size:.875rem;flex-wrap:wrap}
.nav a{color:#2563eb}
.sub{color:#555;margin-top:0}
code{background:#f1f5f9;border-radius:4px;padding:.1rem .35rem;font-family:ui-monospace,monospace;font-size:.85em}
pre{background:#0f172a;color:#e2e8f0;border-radius:8px;padding:1rem;overflow-x:auto;font-size:.8rem;line-height:1.5;margin:.6rem 0}
pre code{background:none;padding:0;color:inherit;font-size:1em}
table{border-collapse:collapse;width:100%;margin:.6rem 0 1rem;font-size:.85rem}
th,td{text-align:left;border-bottom:1px solid #e5e7eb;padding:.4rem .6rem;vertical-align:top}
th{color:#555;font-weight:600}
td code{white-space:nowrap}
.req{color:#991b1b;font-size:.75rem;font-weight:600}
.opt{color:#666;font-size:.75rem}
.box{border:1px solid #e5e7eb;border-radius:8px;padding:1rem 1.25rem;margin:1rem 0;background:#f9fafb}
.warn{background:#fffbeb;border:1px solid #fcd34d;color:#78350f;border-radius:8px;padding:.8rem 1rem;font-size:.875rem;margin:1rem 0}
.method{display:inline-block;font-family:ui-monospace,monospace;font-weight:700;font-size:.75rem;border-radius:4px;padding:.1rem .4rem;margin-right:.4rem}
.m-get{background:#dbeafe;color:#1e40af}.m-post{background:#dcfce7;color:#166534}
ul{padding-left:1.2rem}
</style>
</head>
<body data-i18n-page-title="oauthdocs.title">
<div class="nav">
  <a href="/rvt/my/oauth-apps" data-i18n="oauthapps.back">← Back to Developer Apps</a>
</div>

<h1>Login with Revivetendo</h1>
<p class="sub">A standard OAuth2 authorization-code flow with mandatory PKCE (S256), for adding "Login with Revivetendo" to your own app or site. Register a client at <a href="/rvt/my/oauth-apps">/my/oauth-apps</a> first.</p>

<div class="box">
<b>In short:</b> redirect the user to <code>/oauth/authorize</code> with a PKCE challenge → they sign in and approve → you get a <code>code</code> on your <code>redirect_uri</code> → exchange it at <code>/oauth/token</code> for an access token → call <code>/oauth/userinfo</code> with it.
</div>

<h2>Scope</h2>
<p>v1 has exactly one scope, <code>identity</code> (the only value accepted — anything else is rejected with <code>invalid_scope</code>), returning:</p>
<ul>
<li><code>pid</code> — the player's numeric Revivetendo/Pretendo ID</li>
<li><code>pnid</code> — their PNID (username)</li>
<li><code>mii_name</code> — their Mii's display name</li>
</ul>
<p>Nothing else (no Mii image, online status or coin balance) is exposed yet.</p>

<h2>PKCE is mandatory</h2>
<p>Every client — confidential or public — must send a PKCE challenge. There is no implicit flow. Generate a random <code>code_verifier</code> (43–128 characters, unreserved URL characters), then:</p>
<pre><code>code_challenge = base64url( sha256(code_verifier) )   # no padding, method "S256"</code></pre>
<p>Send <code>code_challenge</code> + <code>code_challenge_method=S256</code> to <code>/oauth/authorize</code>; send the original <code>code_verifier</code> (never the challenge) to <code>/oauth/token</code>.</p>

<h2><span class="method m-get">GET</span><code>/oauth/authorize</code></h2>
<p>Redirect the user's browser here. If they're not signed in, they get a login form first; if they haven't approved your app before, they get a consent screen. Either way, once approved they're redirected back to your <code>redirect_uri</code>.</p>
<table>
<tr><th>Param</th><th></th><th>Notes</th></tr>
<tr><td><code>response_type</code></td><td class="req">required</td><td>must be <code>code</code></td></tr>
<tr><td><code>client_id</code></td><td class="req">required</td><td>from <code>/my/oauth-apps</code></td></tr>
<tr><td><code>redirect_uri</code></td><td class="req">required</td><td>must <b>exactly</b> match one of your registered URIs — no partial/prefix matching</td></tr>
<tr><td><code>scope</code></td><td class="opt">optional</td><td>defaults to <code>identity</code> (the only supported value)</td></tr>
<tr><td><code>state</code></td><td class="opt">recommended</td><td>echoed back unchanged; use it to prevent CSRF and to carry your own continuation data</td></tr>
<tr><td><code>code_challenge</code></td><td class="req">required</td><td>see PKCE above</td></tr>
<tr><td><code>code_challenge_method</code></td><td class="req">required</td><td>must be <code>S256</code></td></tr>
</table>
<p><b>On approval</b>, redirects to:</p>
<pre><code>https://your-app.example/callback?code=AUTH_CODE&state=...</code></pre>
<p><b>On denial</b>, or any error once the redirect_uri itself is known to be valid:</p>
<pre><code>https://your-app.example/callback?error=access_denied&state=...</code></pre>
<p>An authorization code is single-use and expires after 2 minutes.</p>
<div class="warn">If <code>client_id</code> is unknown or <code>redirect_uri</code> doesn't exactly match a registered URI, the request fails directly (400) rather than redirecting — never treat a redirect back to your own site as proof the request was valid without also checking <code>state</code> and completing the token exchange.</div>

<h2><span class="method m-post">POST</span><code>/oauth/token</code></h2>
<p><code>application/x-www-form-urlencoded</code>. Two grant types:</p>

<h3>grant_type=authorization_code</h3>
<table>
<tr><th>Param</th><th></th></tr>
<tr><td><code>grant_type</code></td><td class="req"><code>authorization_code</code></td></tr>
<tr><td><code>code</code></td><td class="req">from the redirect</td></tr>
<tr><td><code>redirect_uri</code></td><td class="req">must match the value sent to <code>/oauth/authorize</code></td></tr>
<tr><td><code>client_id</code></td><td class="req"></td></tr>
<tr><td><code>client_secret</code></td><td class="opt">required unless your client is registered as public</td></tr>
<tr><td><code>code_verifier</code></td><td class="req">the original PKCE verifier</td></tr>
</table>

<h3>grant_type=refresh_token</h3>
<table>
<tr><th>Param</th><th></th></tr>
<tr><td><code>grant_type</code></td><td class="req"><code>refresh_token</code></td></tr>
<tr><td><code>refresh_token</code></td><td class="req"></td></tr>
<tr><td><code>client_id</code></td><td class="req"></td></tr>
<tr><td><code>client_secret</code></td><td class="opt">required unless public</td></tr>
</table>
<p>Refresh tokens rotate: redeeming one invalidates it and issues a new one in the response. Keep only the latest.</p>

<p><b>Response</b> (either grant type), <code>200</code>:</p>
<pre><code>{
  "access_token": "...",
  "token_type": "Bearer",
  "expires_in": 3600,
  "refresh_token": "...",
  "scope": "identity"
}</code></pre>
<p>Access tokens last 1 hour; refresh tokens last 60 days (and are extended by rotation each time they're used). On error, <code>400</code> or <code>401</code> with <code>{"error": "invalid_client" | "invalid_grant" | "unsupported_grant_type"}</code>.</p>

<h2><span class="method m-get">GET</span><code>/oauth/userinfo</code></h2>
<p>Header: <code>Authorization: Bearer ACCESS_TOKEN</code></p>
<pre><code>{
  "pid": 1435853600,
  "pnid": "NicoChristmann4",
  "mii_name": "Nico"
}</code></pre>
<p>Invalid or expired token → <code>401 {"error": "invalid_token"}</code>.</p>

<h2><span class="method m-post">POST</span><code>/oauth/revoke</code></h2>
<p><code>application/x-www-form-urlencoded</code>, param <code>token</code> (an access or refresh token — either namespace is checked). Always <code>200 {"ok": true}</code>, whether or not the token existed. Call this when a user signs out of your app.</p>

<h2>Worked example</h2>
<pre><code>python3 -c "
import base64, hashlib, secrets
v = base64.urlsafe_b64encode(secrets.token_bytes(32)).rstrip(b'=').decode()
c = base64.urlsafe_b64encode(hashlib.sha256(v.encode()).digest()).rstrip(b'=').decode()
print('verifier ', v)
print('challenge', c)
"

# 1. send the user's browser to (verifier kept by you, challenge goes here):
# https://revivetendo-dashboard.nicochristmann.net/rvt/oauth/authorize?response_type=code&client_id=YOUR_ID&redirect_uri=YOUR_CALLBACK&scope=identity&state=RANDOM&code_challenge=CHALLENGE&code_challenge_method=S256

# 2. your callback receives ?code=...&state=... - exchange it:
curl -s https://revivetendo-dashboard.nicochristmann.net/rvt/oauth/token \
  -d grant_type=authorization_code \
  -d code=THE_CODE \
  -d redirect_uri=YOUR_CALLBACK \
  -d client_id=YOUR_ID \
  -d client_secret=YOUR_SECRET \
  -d code_verifier=THE_VERIFIER

# 3. with the access_token from step 2:
curl -s https://revivetendo-dashboard.nicochristmann.net/rvt/oauth/userinfo \
  -H "Authorization: Bearer THE_ACCESS_TOKEN"</code></pre>

</body>
</html>
`))
