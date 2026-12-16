package main

import (
	"html/template"
	"net/http"
)

// userHubPage is the "My Revivetendo" hub: every login-gated player page is
// its own card here (2026-12-16, extended same day to pull Coins & Patreon,
// Account, Discord Link and gift code redemption off My Status's own old
// top nav row, now that the hub exists to hold them instead). Each card
// still leads to its own page, which does its own my_session login check
// exactly as before - this page itself requires no login, same as the main
// landing page.
func init() {
	http.HandleFunc("/user", userHubPage)
}

var userHubTmpl = template.Must(template.New("user-hub").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>My Revivetendo</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:640px;margin:4rem auto;padding:0 1rem;color:#222}
h1{font-size:1.6rem;margin-bottom:.25rem}
p.sub{color:#666;margin-top:0;margin-bottom:2.5rem}
.cards{display:flex;flex-direction:column;gap:1rem}
.card{border:1px solid #e4e4e7;border-radius:8px;padding:1.25rem 1.5rem;text-decoration:none;color:inherit;display:block}
.card:hover{background:#f9f9fb;border-color:#c4c4c7}
.card h2{font-size:1rem;margin:0 0 .3rem}
.card p{font-size:.875rem;color:#555;margin:0}
.back{display:block;margin-top:2rem;font-size:.875rem}
</style>
</head>
<body data-i18n-page-title="user.title">
<h1 data-i18n="land.user">My Revivetendo</h1>
<p class="sub" data-i18n="land.user_desc">Your status, coins, Badge Arcade, Revivetendo TV, apps, AI tools and developer apps — sign in with your PNID and web password</p>
<div class="cards">
  <a class="card" href="/rvt/my/">
    <h2 data-i18n="land.my">My Status</h2>
    <p data-i18n="land.my_desc">Your account, coins, friends, Discord link and web password — sign in with your PNID and web password</p>
  </a>
  <a class="card" href="/rvt/my/badge-arcade/">
    <h2 data-i18n="land.badges">Badge Editor</h2>
    <p data-i18n="land.badges_desc">Design your own Badge Arcade badges and submit them for the arcade — sign in with your PNID and web password</p>
  </a>
  <a class="card" href="/rvt/my/videos">
    <h2 data-i18n="land.videos">Revivetendo TV</h2>
    <p data-i18n="land.videos_desc">Upload your own videos for the Nintendo eShop on Wii U and 3DS — staff review them before they go live</p>
  </a>
  <a class="card" href="/rvt/my/apps">
    <h2 data-i18n="land.apps">My Apps</h2>
    <p data-i18n="land.apps_desc">Build and ship your own 3DS homebrew through the Community Apps channel with the Revivetendo SDK</p>
  </a>
  <a class="card" href="/rvt/my/ai-tools">
    <h2 data-i18n="land.ai">AI Tools (MCP)</h2>
    <p data-i18n="land.ai_desc">Connect Claude, ChatGPT Codex, Cursor, VS Code, Gemini and other AI assistants to your Revivetendo account</p>
  </a>
  <a class="card" href="/rvt/my/oauth-apps">
    <h2 data-i18n="land.oauth">Developer Apps (OAuth)</h2>
    <p data-i18n="land.oauth_desc">Register your own app for "Login with Revivetendo" and get back a player's PNID and Mii name with their consent</p>
  </a>
  <a class="card" href="/rvt/my/patreon">
    <h2 data-i18n="land.coins">Coins &amp; Patreon</h2>
    <p data-i18n="land.coins_desc">Check your RevivetendoCoin balance and link Patreon to get coins automatically when you support us</p>
  </a>
  <a class="card" href="/rvt/my/redeem">
    <h2 data-i18n="land.redeem">Redeem a Gift Code</h2>
    <p data-i18n="land.redeem_desc">Claim a one-time gift code bought with PayPal, for yourself or someone else's PNID</p>
  </a>
  <a class="card" href="/rvt/my/account">
    <h2 data-i18n="land.account">Account</h2>
    <p data-i18n="land.account_desc">Change your web password and manage your MCP API key</p>
  </a>
  <a class="card" href="/rvt/my/discord">
    <h2 data-i18n="land.discord">Discord Link</h2>
    <p data-i18n="land.discord_desc">Link your PNID to Discord to reset your web password from the bot and get Wii U call notifications as DMs</p>
  </a>
</div>
<a class="back" href="/rvt/" data-i18n="user.back_landing">← Back to the dashboard</a>
</body>
</html>
`))

func userHubPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/user" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	userHubTmpl.Execute(w, nil)
}
