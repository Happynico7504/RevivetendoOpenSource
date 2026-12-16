package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// PayPal one-shot RevivetendoCoin purchases.
//
// Anyone - signed in or not - can buy coins at /buy-coins for the same
// exchange rate Patreon pledges use (coinsPerEuro, patreon.go). PayPal needs
// no linked account up front: paying captures a PayPal order and mints a
// single-use gift code for the coins it bought, shown once on the return
// page. The buyer (or whoever they hand the code to) redeems it for coins at
// /my/redeem once signed in. This mirrors how a retail gift card works and
// lets someone buy coins for another player.
//
// Configuration (all in the shared .env; nothing is enabled until it is set):
//
//	PAYPAL_CLIENT_ID, PAYPAL_CLIENT_SECRET   (REST API credentials)
//	PAYPAL_RETURN_URL, PAYPAL_CANCEL_URL     (full URLs PayPal redirects back to)
//	PAYPAL_MODE                              ("live" or "sandbox"; default sandbox)
//
// Uses the same COINS_PER_EUR / PATREON_COINS_PER_EUR rate as Patreon.

func paypalConfigured() bool {
	return os.Getenv("PAYPAL_CLIENT_ID") != "" && os.Getenv("PAYPAL_CLIENT_SECRET") != "" &&
		os.Getenv("PAYPAL_RETURN_URL") != "" && os.Getenv("PAYPAL_CANCEL_URL") != ""
}

func paypalAPIBase() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PAYPAL_MODE")), "live") {
		return "https://api-m.paypal.com"
	}
	return "https://api-m.sandbox.paypal.com"
}

// paypalMinCents/paypalMaxCents bound what a single purchase may be for, so a
// malformed or abusive amount can't create a huge or free order.
const (
	paypalMinCents = 100    // €1.00
	paypalMaxCents = 100_00 // €100.00
)

// paypalAccessToken fetches (and shares, via the runtime cache) an OAuth2
// client-credentials token for PayPal's REST API.
func paypalAccessToken() (string, error) {
	if v, ok := runtimeCacheGet(context.Background(), "paypal:token"); ok && v != "" {
		return v, nil
	}
	req, _ := http.NewRequest("POST", paypalAPIBase()+"/v1/oauth2/token", strings.NewReader("grant_type=client_credentials"))
	req.SetBasicAuth(os.Getenv("PAYPAL_CLIENT_ID"), os.Getenv("PAYPAL_CLIENT_SECRET"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("paypal oauth status %d: %s", resp.StatusCode, strings.TrimSpace(string(out)))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(out, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("paypal oauth: bad response")
	}
	ttl := time.Duration(tok.ExpiresIn-60) * time.Second // refresh a minute early
	if ttl < time.Minute {
		ttl = time.Minute
	}
	runtimeCacheSet(context.Background(), "paypal:token", tok.AccessToken, ttl)
	return tok.AccessToken, nil
}

func paypalAPICall(method, path string, body interface{}) ([]byte, int, error) {
	tok, err := paypalAccessToken()
	if err != nil {
		return nil, 0, err
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, paypalAPIBase()+path, rdr)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return out, resp.StatusCode, nil
}

// paypalCreateOrder opens a PayPal checkout order for the given amount and
// returns its order ID and the URL to send the buyer to approve it.
func paypalCreateOrder(cents int) (orderID, approveURL string, err error) {
	body := map[string]interface{}{
		"intent": "CAPTURE",
		"purchase_units": []map[string]interface{}{{
			"description": "RevivetendoCoin",
			"amount": map[string]string{
				"currency_code": "EUR",
				"value":         fmt.Sprintf("%.2f", float64(cents)/100),
			},
		}},
		"application_context": map[string]interface{}{
			"brand_name":          "Revivetendo",
			"shipping_preference": "NO_SHIPPING",
			"user_action":         "PAY_NOW",
			"return_url":          os.Getenv("PAYPAL_RETURN_URL"),
			"cancel_url":          os.Getenv("PAYPAL_CANCEL_URL"),
		},
	}
	out, status, err := paypalAPICall("POST", "/v2/checkout/orders", body)
	if err != nil {
		return "", "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", "", fmt.Errorf("paypal create order status %d: %s", status, strings.TrimSpace(string(out)))
	}
	var res struct {
		ID    string `json:"id"`
		Links []struct {
			Rel  string `json:"rel"`
			Href string `json:"href"`
		} `json:"links"`
	}
	if err := json.Unmarshal(out, &res); err != nil || res.ID == "" {
		return "", "", fmt.Errorf("paypal create order: bad response")
	}
	for _, l := range res.Links {
		if l.Rel == "approve" {
			return res.ID, l.Href, nil
		}
	}
	return "", "", fmt.Errorf("paypal create order: no approve link")
}

// paypalCaptureOrder finalizes a buyer-approved order. ok is true only when
// PayPal reports the capture as COMPLETED.
func paypalCaptureOrder(orderID string) (ok bool, err error) {
	out, status, err := paypalAPICall("POST", "/v2/checkout/orders/"+orderID+"/capture", map[string]interface{}{})
	if err != nil {
		return false, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return false, fmt.Errorf("paypal capture status %d: %s", status, strings.TrimSpace(string(out)))
	}
	var res struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return false, fmt.Errorf("paypal capture: bad response")
	}
	return res.Status == "COMPLETED", nil
}

// giftCodeCreate asks account-proxy (which owns coin_gift_codes, next to the
// wallet tables it already owns) to mint - or, if called again for the same
// order_id, return - the code for a captured PayPal order.
func giftCodeCreate(coins int, orderID string) (string, error) {
	out, status, err := coinAdminCall("/internal/coins/giftcode/create", map[string]interface{}{"coins": coins, "order_id": orderID})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("giftcode/create status %d: %s", status, out)
	}
	var res struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(out), &res) != nil || res.Code == "" {
		return "", fmt.Errorf("giftcode/create: bad response")
	}
	return res.Code, nil
}

// giftCodeErrNotFound/giftCodeErrUsed mirror account-proxy's HTTP status for
// a code lookup, so callers can tell the two failure cases apart.
var (
	giftCodeErrNotFound = fmt.Errorf("gift code not found")
	giftCodeErrUsed     = fmt.Errorf("gift code already redeemed")
)

// giftCodeRedeem asks account-proxy to claim and credit a code for pid - the
// same call the console's own redeemable_card/!check makes in-process.
func giftCodeRedeem(pid int64, code string) (coins int, err error) {
	out, status, err := coinAdminCall("/internal/coins/giftcode/redeem", map[string]interface{}{"pid": pid, "code": code})
	if err != nil {
		return 0, err
	}
	switch status {
	case http.StatusOK:
		var res struct {
			Coins int `json:"coins"`
		}
		if json.Unmarshal([]byte(out), &res) != nil {
			return 0, fmt.Errorf("giftcode/redeem: bad response")
		}
		return res.Coins, nil
	case http.StatusNotFound:
		return 0, giftCodeErrNotFound
	case http.StatusConflict:
		return 0, giftCodeErrUsed
	default:
		return 0, fmt.Errorf("giftcode/redeem status %d: %s", status, out)
	}
}

// coinAdminCall POSTs JSON to one of account-proxy's PN_COIN_ADMIN_TOKEN
// internal coin endpoints (coinsAddURL's host, coins_admin.go) and returns
// the raw response body alongside the status.
func coinAdminCall(path string, req map[string]interface{}) (string, int, error) {
	token := os.Getenv("PN_COIN_ADMIN_TOKEN")
	if token == "" {
		return "", 0, fmt.Errorf("PN_COIN_ADMIN_TOKEN is not configured")
	}
	body, _ := json.Marshal(req)
	base := strings.TrimSuffix(coinsAddURL, "/internal/coins/add")
	hreq, _ := http.NewRequest("POST", base+path, bytes.NewReader(body))
	hreq.Header.Set("X-Coin-Token", token)
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(hreq)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return strings.TrimSpace(string(out)), resp.StatusCode, nil
}

// supportDiscordURL is the server invite from the public website
// (revivetendo-relay-guide), used as the support contact wherever a PayPal
// purchase or redemption fails in a way the player can't fix themselves.
const supportDiscordURL = "https://discord.gg/PVaXnYuQfy"

// supportMsgs are the exact ?msg= texts that should show the Discord invite
// as a "contact support" link.
var supportMsgs = map[string]bool{
	"Payment went through, but the code could not be created - contact support": true,
	"Code accepted, but the credit failed - contact support":                    true,
}

// centsForCoins is coinsForCents's inverse: how many euro-cents buy a given
// number of coins, at perEuro coins per euro, rounded to the nearest cent.
func centsForCoins(coins int, perEuro float64) int {
	if coins <= 0 || perEuro <= 0 {
		return 0
	}
	return int(math.Round(float64(coins) / perEuro * 100))
}

type buyCoinsData struct {
	Configured bool
	MinCoins   int
	MaxCoins   int
	DefCoins   int
	PerEuro    float64
	Msg        string
	Support    bool
	Code       string
	Coins      int
}

func buyCoinsHandler(w http.ResponseWriter, r *http.Request) {
	msg := r.URL.Query().Get("msg")
	perEuro := coinsPerEuro()
	data := buyCoinsData{
		Configured: paypalConfigured() && perEuro > 0,
		MinCoins:   coinsForCents(paypalMinCents, perEuro),
		MaxCoins:   coinsForCents(paypalMaxCents, perEuro),
		DefCoins:   coinsForCents(500, perEuro), // same default as the old €5.00
		PerEuro:    perEuro,
		Msg:        msg,
		Support:    supportMsgs[msg],
	}
	w.Header().Set("Content-Type", "text/html")
	buyCoinsTmpl.Execute(w, data)
}

func buyCoinsStart(w http.ResponseWriter, r *http.Request) {
	back := func(msg string) {
		http.Redirect(w, r, "/buy-coins?msg="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	perEuro := coinsPerEuro()
	if r.Method != http.MethodPost || !paypalConfigured() || perEuro <= 0 {
		http.Redirect(w, r, "/buy-coins", http.StatusSeeOther)
		return
	}
	coins, err := strconv.Atoi(strings.TrimSpace(r.FormValue("coins")))
	if err != nil {
		back("Enter a valid amount of coins")
		return
	}
	cents := centsForCoins(coins, perEuro)
	if cents < paypalMinCents || cents > paypalMaxCents {
		// A fixed, keyable sentinel instead of baking the live min/max into
		// the ?msg= text - the template already has those numbers (it
		// recomputes them on every render) and uses them for a translated
		// data-i18n-args message instead of this English fallback string.
		back("range")
		return
	}
	orderID, approveURL, err := paypalCreateOrder(cents)
	if err != nil {
		log.Printf("paypal: create order: %v", err)
		back("Could not reach PayPal")
		return
	}
	if _, err := db.Exec(`INSERT INTO paypal_orders(order_id, cents) VALUES($1,$2)`, orderID, cents); err != nil {
		log.Printf("paypal: order insert: %v", err)
		back("Could not start the payment")
		return
	}
	http.Redirect(w, r, approveURL, http.StatusSeeOther)
}

func buyCoinsReturn(w http.ResponseWriter, r *http.Request) {
	back := func(msg string) {
		http.Redirect(w, r, "/buy-coins?msg="+url.QueryEscape(msg), http.StatusSeeOther)
	}
	orderID := r.URL.Query().Get("token")
	if orderID == "" {
		back("That payment link is missing its order")
		return
	}

	var cents int
	if err := db.QueryRow(`SELECT cents FROM paypal_orders WHERE order_id = $1`, orderID).Scan(&cents); err != nil {
		back("That order was not found")
		return
	}
	ok, err := paypalCaptureOrder(orderID)
	if err != nil {
		log.Printf("paypal: capture %s: %v", orderID, err)
		back("PayPal could not confirm that payment")
		return
	}
	if !ok {
		back("That payment was not completed")
		return
	}
	coins := coinsForCents(cents, coinsPerEuro())
	// giftCodeCreate is idempotent on order_id, so a refreshed/retried return
	// after a successful capture gets back the same code rather than a second one.
	code, err := giftCodeCreate(coins, orderID)
	if err != nil {
		log.Printf("paypal: gift code create for order %s: %v", orderID, err)
		back("Payment went through, but the code could not be created - contact support")
		return
	}
	db.Exec(`UPDATE paypal_orders SET status = 'captured' WHERE order_id = $1`, orderID)
	log.Printf("paypal: order %s captured, %d coins -> code issued", orderID, coins)
	w.Header().Set("Content-Type", "text/html")
	buyCoinsTmpl.Execute(w, buyCoinsData{Configured: true, Code: code, Coins: coins})
}

func buyCoinsCancel(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/buy-coins?msg="+url.QueryEscape("Payment was cancelled"), http.StatusSeeOther)
}

type myRedeemData struct {
	PNID    string
	Msg     string
	Support bool
	Balance int
}

func myRedeemHandler(w http.ResponseWriter, r *http.Request) {
	pid, ok := mySessionPID(r)
	if !ok {
		http.Redirect(w, r, "/rvt/my/login", http.StatusFound)
		return
	}
	if r.Method == http.MethodPost {
		msg := redeemGiftCode(pid, r.FormValue("code"))
		http.Redirect(w, r, "/rvt/my/redeem?msg="+url.QueryEscape(msg), http.StatusSeeOther)
		return
	}
	msg := r.URL.Query().Get("msg")
	data := myRedeemData{Msg: msg, Support: supportMsgs[msg]}
	data.PNID, _ = pnidForPID(pid)
	db.QueryRow(`SELECT balance FROM coin_wallets WHERE pid = $1`, pid).Scan(&data.Balance)
	w.Header().Set("Content-Type", "text/html")
	myRedeemTmpl.Execute(w, data)
}

// redeemGiftCode asks account-proxy to claim and credit code for pid,
// returning a user-facing result message.
func redeemGiftCode(pid int64, code string) string {
	if strings.TrimSpace(code) == "" {
		return "Enter a gift code"
	}
	coins, err := giftCodeRedeem(pid, code)
	switch err {
	case nil:
		return fmt.Sprintf("%d coins added", coins)
	case giftCodeErrNotFound:
		return "That code was not recognized"
	case giftCodeErrUsed:
		return "That code has already been redeemed"
	default:
		log.Printf("redeem: PID %d code %q: %v", pid, code, err)
		return "Code accepted, but the credit failed - contact support"
	}
}

var buyCoinsTmpl = template.Must(template.New("buy-coins").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Buy RevivetendoCoin</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:480px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem}
a{color:#2563eb}
.box{background:#f8fafc;border:1px solid #e2e8f0;border-radius:10px;padding:1rem 1.25rem;margin-bottom:1rem}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;border-radius:6px;padding:.5rem 1rem;margin-bottom:1rem;font-size:.9rem}
.code{font-size:1.4rem;font-weight:700;letter-spacing:.05em;background:#fff;border:1px dashed #94a3b8;border-radius:8px;padding:.75rem 1rem;text-align:center;margin:.75rem 0}
input{font:inherit;padding:.4rem .6rem;border:1px solid #cbd5e1;border-radius:6px;width:8rem}
button{font:inherit;cursor:pointer;border:none;border-radius:6px;padding:.5rem 1rem;background:#f96854;color:#fff}
.muted{color:#888;font-size:.85rem}
</style>
</head>
<body data-i18n-page-title="buycoins.h1">
<p><a href="/" data-i18n="common.back">← Back</a></p>
<h1 data-i18n="buycoins.h1">Buy RevivetendoCoin</h1>
{{if eq .Msg "range"}}
<div class="msg" data-i18n="buycoins.msg_range" data-i18n-args='{"min":{{.MinCoins}},"max":{{.MaxCoins}}}'>Amount must be between {{.MinCoins}} and {{.MaxCoins}} coins</div>
{{else if .Msg}}
<div class="msg"{{with msgKey .Msg}} data-i18n="{{.}}"{{end}}>{{.Msg}}{{if .Support}} - <a href="{{supportURL}}" data-i18n="common.join_discord">join our Discord</a>{{end}}</div>
{{end}}
{{if .Code}}
<div class="box">
  <p style="margin:0" data-i18n="buycoins.complete" data-i18n-args='{"coins":{{.Coins}}}'>Payment complete - here is your gift code for <strong>{{.Coins}} coins</strong>:</p>
  <div class="code">{{.Code}}</div>
  <p class="muted" style="margin:0" data-i18n="buycoins.save_note">Save this code. Redeem it at <a href="/rvt/my/redeem">/my/redeem</a> once signed in with the PNID that should receive the coins - yours, or a gift for someone else's.</p>
</div>
{{else if not .Configured}}
<div class="box"><p style="margin:0" class="muted" data-i18n="buycoins.not_configured">PayPal purchases aren't set up yet.</p></div>
{{else}}
<div class="box">
  <p class="muted" style="margin:0 0 .8rem" data-i18n="buycoins.intro">Pay with PayPal and get a one-time gift code worth coins at the same rate as our Patreon tiers. Redeem the code for yourself or send it to someone else.</p>
  <form method="post" action="/buy-coins/start">
    <label>RevivetendoCoin <input type="number" id="coins" name="coins" step="1" min="{{.MinCoins}}" max="{{.MaxCoins}}" value="{{.DefCoins}}" required></label>
    <button type="submit" style="margin-left:.5rem" data-i18n="buycoins.pay_button">Pay with PayPal</button>
    <p class="muted" id="euroPreview" style="margin:.4rem 0 0"></p>
  </form>
  <script>
  (function(){
    var perEuro = {{.PerEuro}}, input = document.getElementById('coins'), out = document.getElementById('euroPreview');
    function update(){
      var coins = parseFloat(input.value);
      out.textContent = (isNaN(coins) || coins <= 0 || !perEuro) ? '' : '= €' + (coins / perEuro).toFixed(2);
    }
    input.addEventListener('input', update);
    update();
  })();
  </script>
</div>
{{end}}
</body>
</html>`))

var myRedeemTmpl = template.Must(template.New("my-redeem").Funcs(tmplFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
` + i18nScript + `
<meta charset="utf-8">
<title>Redeem a gift code — Revivetendo Dashboard</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
body{font-family:system-ui,sans-serif;max-width:480px;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.3rem}
a{color:#2563eb}
.box{background:#f8fafc;border:1px solid #e2e8f0;border-radius:10px;padding:1rem 1.25rem;margin-bottom:1rem}
.msg{background:#dcfce7;border:1px solid #bbf7d0;color:#166534;border-radius:6px;padding:.5rem 1rem;margin-bottom:1rem;font-size:.9rem}
.big{font-size:1.6rem;font-weight:700}
input{font:inherit;padding:.4rem .6rem;border:1px solid #cbd5e1;border-radius:6px;width:14rem;text-transform:uppercase}
button{font:inherit;cursor:pointer;border:none;border-radius:6px;padding:.5rem 1rem;background:#f96854;color:#fff}
.muted{color:#888;font-size:.85rem}
</style>
</head>
<body data-i18n-page-title="redeem.title">
<p><a href="/rvt/user" data-i18n="user.back_landing">← Back to the dashboard</a></p>
<h1 data-i18n="redeem.h1">Redeem a gift code</h1>
{{if .Msg}}<div class="msg">{{.Msg}}{{if .Support}} - <a href="{{supportURL}}">join our Discord</a>{{end}}</div>{{end}}
<div class="box">
  <div class="muted">@{{.PNID}}</div>
  <div class="big">{{.Balance}} <span style="font-size:1rem;font-weight:400">RevivetendoCoin</span></div>
</div>
<div class="box">
  <form method="post" action="/rvt/my/redeem">
    <label>Code <input type="text" name="code" placeholder="XXXX-XXXX-XXXX-XXXX" required></label>
    <button type="submit" style="margin-left:.5rem">Redeem</button>
  </form>
</div>
</body>
</html>`))
