package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// RevivetendoCoin gift codes, bought with PayPal (relay-admin/paypal.go) and
// redeemed on a real console as a prepaid-card code, under the eShop's own
// "Add Funds" screen (redeemable_card/!check below) - no web login needed on
// the console, and a code can be bought for someone else to redeem.
//
// relay-admin creates a code after a successful PayPal capture via the
// internal /internal/coins/giftcode/create endpoint (same PN_COIN_ADMIN_TOKEN
// auth as /internal/coins/add) and lets a signed-in web player redeem one via
// /internal/coins/giftcode/redeem. The console's own redemption (this file's
// handleRedeemableCard) credits the wallet directly in-process, no HTTP hop.

// giftCodeAlphabet avoids 0/O/1/I/L so a printed or hand-typed code can't be
// misread, and leaves out I, O and Z entirely since the 3DS eShop's own
// card-number swkbd input doesn't offer them. The console's own "card
// number" field is alphanumeric with no dashes (confirmed from a real 3DS
// capture, 2026-12-11), so generateGiftCode's output - stored as-is and
// matched against verbatim - never contains one either; dashes are added
// only for display, by the caller, never to the stored/compared string.
const giftCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXY"

// generateGiftCode makes a 16-character alphanumeric code with no dashes -
// the same canonical form normalizeGiftCode produces, so a freshly minted
// code matches on the very next lookup.
func generateGiftCode() string {
	b := make([]byte, 16)
	rand.Read(b)
	var sb strings.Builder
	for _, c := range b {
		sb.WriteByte(giftCodeAlphabet[int(c)%len(giftCodeAlphabet)])
	}
	return sb.String()
}

// normalizeGiftCode uppercases and strips everything but letters/digits, so
// a code can be typed with or without dashes/spaces, in lowercase, or (from
// the console's card-number field) as one unbroken alphanumeric run.
func normalizeGiftCode(s string) string {
	s = strings.ToUpper(s)
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// giftCodeCreate mints a code for a captured PayPal order, or returns the one
// already minted for that order if called again (capture retried on a page
// refresh) - order_id is UNIQUE, so the insert is a no-op the second time.
func giftCodeCreate(coins int, orderID string) (string, error) {
	var existing string
	if err := db.QueryRow(`SELECT code FROM coin_gift_codes WHERE order_id = $1`, orderID).Scan(&existing); err == nil {
		return existing, nil
	}
	code := generateGiftCode()
	if _, err := db.Exec(`INSERT INTO coin_gift_codes(code, coins, order_id) VALUES($1,$2,$3)`, code, coins, orderID); err != nil {
		return "", err
	}
	return code, nil
}

// giftCodeRedeemResult is what both the console and the web redeem path need.
type giftCodeRedeemResult struct {
	Coins   int
	Balance int
}

// giftCodeErrNotFound/giftCodeErrUsed let callers tell "no such code" apart
// from "that code is already spent" without parsing an error string.
var (
	giftCodeErrNotFound = fmt.Errorf("gift code not found")
	giftCodeErrUsed     = fmt.Errorf("gift code already redeemed")
)

// giftCodeRedeem claims an unredeemed code for pid and credits its coins. The
// UPDATE ... WHERE redeemed_at IS NULL claims the code atomically, so two
// simultaneous redemptions of the same code can't both succeed; coin_ledger's
// unique ref (walletAdjust) is a second backstop against a double credit.
func giftCodeRedeem(pid uint32, code string) (giftCodeRedeemResult, error) {
	code = normalizeGiftCode(code)
	if code == "" {
		return giftCodeRedeemResult{}, giftCodeErrNotFound
	}
	var coins int
	// code is already dash-free (normalizeGiftCode above); regexp_replace on
	// the stored column also strips any dash so a code minted before
	// generateGiftCode stopped including them (2026-12-11) still matches.
	err := db.QueryRow(`UPDATE coin_gift_codes SET redeemed_at = NOW(), redeemed_pid = $1
		WHERE regexp_replace(code, '-', '', 'g') = $2 AND redeemed_at IS NULL RETURNING coins`, pid, code).Scan(&coins)
	if err != nil {
		var exists bool
		db.QueryRow(`SELECT true FROM coin_gift_codes WHERE regexp_replace(code, '-', '', 'g') = $1`, code).Scan(&exists)
		if exists {
			return giftCodeRedeemResult{}, giftCodeErrUsed
		}
		return giftCodeRedeemResult{}, giftCodeErrNotFound
	}
	bal, _, err := walletAdjust(pid, coins, nil, "paypal gift code", "giftcode:"+code)
	if err != nil {
		log.Printf("giftcode: credit PID %d code %s coins=%d: %v", pid, code, coins, err)
		return giftCodeRedeemResult{}, err
	}
	return giftCodeRedeemResult{Coins: coins, Balance: bal}, nil
}

// handleInternalGiftCodeCreate backs relay-admin's PayPal capture.
//
//	POST /internal/coins/giftcode/create
//	{"coins":200,"order_id":"paypal-order-id"} -> {"code":"RVVT-...."}
func handleInternalGiftCodeCreate(w http.ResponseWriter, r *http.Request) {
	token := os.Getenv("PN_COIN_ADMIN_TOKEN")
	if token == "" {
		http.Error(w, "coin admin endpoint disabled (PN_COIN_ADMIN_TOKEN unset)", http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("X-Coin-Token") != token {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Coins   int    `json:"coins"`
		OrderID string `json:"order_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.Coins <= 0 || req.Coins > 1_000_000 || req.OrderID == "" {
		http.Error(w, "invalid coins/order_id", http.StatusBadRequest)
		return
	}
	code, err := giftCodeCreate(req.Coins, req.OrderID)
	if err != nil {
		log.Printf("giftcode/create: order %s coins=%d: %v", req.OrderID, req.Coins, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"code": code})
}

// handleDebugGiftCodeCreate mints a free test gift code, no PayPal purchase
// needed - for live-testing redeemable_card/!check and its prereplenish_info/
// !wallet_add follow-ups on a real console without spending real money each
// time (2026-12-12). No token check: this is on the 127.0.0.1:9191 listener
// only, already unreachable from outside. GET /internal/debug/giftcode/create
// ?coins=4 (default 4 if omitted) -> {"code":"..."}.
func handleDebugGiftCodeCreate(w http.ResponseWriter, r *http.Request) {
	coins := 4
	if v := r.URL.Query().Get("coins"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1_000_000 {
			coins = n
		}
	}
	code, err := giftCodeCreate(coins, fmt.Sprintf("debug-%d", time.Now().UnixNano()))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	log.Printf("debug/giftcode/create: minted %s for %d coins", code, coins)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"code": code})
}

// handleInternalGiftCodeRedeem backs relay-admin's web /my/redeem page.
//
//	POST /internal/coins/giftcode/redeem
//	{"pid":123,"code":"RVVT-...."} -> {"coins":200,"balance":450} | 404 "not found" | 409 "already redeemed"
func handleInternalGiftCodeRedeem(w http.ResponseWriter, r *http.Request) {
	token := os.Getenv("PN_COIN_ADMIN_TOKEN")
	if token == "" {
		http.Error(w, "coin admin endpoint disabled (PN_COIN_ADMIN_TOKEN unset)", http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("X-Coin-Token") != token {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		PID  uint32 `json:"pid"`
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.PID == 0 || req.Code == "" {
		http.Error(w, "invalid pid/code", http.StatusBadRequest)
		return
	}
	res, err := giftCodeRedeem(req.PID, req.Code)
	switch err {
	case nil:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]int{"coins": res.Coins, "balance": res.Balance})
	case giftCodeErrNotFound:
		http.Error(w, "not found", http.StatusNotFound)
	case giftCodeErrUsed:
		http.Error(w, "already redeemed", http.StatusConflict)
	default:
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// redeemableCardMsg has the three error strings handleRedeemableCard can
// show, in every language the 3DS eShop itself shipped in. Keyed by the
// console's own "lang" (ninjaLocale, cached from an earlier query like
// /ninja/ws/country/DE?lang=de in the same session); falls back to English.
var redeemableCardMsg = map[string]map[string]string{
	"noAccount": {
		"en": "We couldn't tell which account you're using. Please try again.",
		"de": "Es konnte nicht ermittelt werden, welches Konto du verwendest. Bitte versuche es erneut.",
		"fr": "Nous n'avons pas pu déterminer le compte que vous utilisez. Veuillez réessayer.",
		"es": "No pudimos determinar qué cuenta estás usando. Inténtalo de nuevo.",
		"it": "Non è stato possibile stabilire quale account stai usando. Riprova.",
		"nl": "We konden niet vaststellen welk account je gebruikt. Probeer het opnieuw.",
		"pt": "Não foi possível identificar a conta que estás a usar. Tenta novamente.",
		"ja": "ご利用のアカウントを確認できませんでした。もう一度お試しください。",
	},
	"invalid": {
		"en": "This card number is not valid.",
		"de": "Diese Kartennummer ist ungültig.",
		"fr": "Ce numéro de carte n'est pas valide.",
		"es": "Este número de tarjeta no es válido.",
		"it": "Questo numero di carta non è valido.",
		"nl": "Dit kaartnummer is niet geldig.",
		"pt": "Este número de cartão não é válido.",
		"ja": "このカード番号は無効です。",
	},
	"used": {
		"en": "This card has already been used.",
		"de": "Diese Karte wurde bereits eingelöst.",
		"fr": "Cette carte a déjà été utilisée.",
		"es": "Esta tarjeta ya ha sido utilizada.",
		"it": "Questa carta è già stata utilizzata.",
		"nl": "Deze kaart is al gebruikt.",
		"pt": "Este cartão já foi utilizado.",
		"ja": "このカードは既に使用されています。",
	},
	"error": {
		"en": "Something went wrong, please try again.",
		"de": "Etwas ist schiefgelaufen. Bitte versuche es erneut.",
		"fr": "Une erreur s'est produite, veuillez réessayer.",
		"es": "Algo salió mal, inténtalo de nuevo.",
		"it": "Qualcosa è andato storto, riprova.",
		"nl": "Er is iets misgegaan, probeer het opnieuw.",
		"pt": "Algo correu mal, tenta novamente.",
		"ja": "問題が発生しました。もう一度お試しください。",
	},
}

func redeemableCardText(key, lang string) string {
	m := redeemableCardMsg[key]
	if s, ok := m[strings.ToLower(lang)]; ok {
		return s
	}
	return m["en"]
}

// handleRedeemableCard serves /ninja/ws/redeemable_card/!check, the eShop's
// own "Add Funds -> enter a card number" screen - the one place a
// Revivetendo gift code is redeemed natively on a real console. Real
// Nintendo prepaid cards sent their number as postForm "card_number"
// (confirmed from a 3DS capture, 2026-12-11); the response shape
// ("redeemable_card"/"type_code"/"cash"/"loyalty_account...") came from the
// same client binary's own string table.
func handleRedeemableCard(w http.ResponseWriter, r *http.Request, postForm url.Values, ip string) {
	lang := "en"
	if v, ok := ninjaLocale.Load(ip); ok {
		lang = v.([2]string)[1]
	}
	errJSON := func(status int, key string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"code":"3001","message":%q}}`, redeemableCardText(key, lang))
	}
	pid := fetchRealPID(r)
	if pid == 0 {
		errJSON(http.StatusBadRequest, "noAccount")
		return
	}
	code := postForm.Get("card_number")
	res, err := giftCodeRedeem(pid, code)
	switch err {
	case nil:
		log.Printf("redeemable_card: PID %d redeemed code, +%d coins, balance=%d", pid, res.Coins, res.Balance)
		// TEMPORARY - nim's generic JSON object/array parser (disassembly,
		// FUN_001263d0 in nim/code.bin) sets description 2001 specifically
		// when a JSON object/array's field or element count exceeds a
		// caller-supplied limit before the closing brace/bracket - a
		// schema-driven overflow, not a syntax error. type_code alone (1
		// field) -> 1214 (no overrun). type_code+loyalty_account_id+
		// loyalty_account (3 flat fields, no cash) -> ALSO 1214 (no
		// overrun) - so it isn't a simple top-level field-count limit.
		// type_code+cash, where cash is a nested 3-4-field object
		// (amount/currency/raw_value[/id]), has given 2001 every time -
		// so the overrun is very likely inside "cash" itself, whose
		// sub-field count we've never reduced. Tiger's own redeemable_card
		// parser (FUN_0030e208) only ever reads cash.raw_value to decide
		// type_code=2 - dropping amount/currency/id to test with just that
		// one field.
		body := fmt.Sprintf(`{"redeemable_card":{"type_code":"GIFT","cash":{"raw_value":"%d"}}}`,
			res.Coins)
		log.Printf("redeemable_card: success body: %s", body)
		w.Write([]byte(body))
	case giftCodeErrNotFound:
		errJSON(http.StatusBadRequest, "invalid")
	case giftCodeErrUsed:
		errJSON(http.StatusBadRequest, "used")
	default:
		log.Printf("redeemable_card: PID %d code %q: %v", pid, code, err)
		errJSON(http.StatusInternalServerError, "error")
	}
}

// handlePrereplenishInfo serves GET /ninja/ws/my/balance/prereplenish_info,
// the Add Funds confirmation screen shown right after redeemable_card/!check
// succeeds. Nine content variants (incl. a 404, which got a genuinely
// different error - 026-2404, confirming 200 does reach real JSON
// validation) have all produced the identical 009-2001
// (Module=78/EC/InvalidState/Description=24, confirmed via real RvtA memory
// dumps). TEMPORARY - sending a bare empty object to test whether the error
// is even sensitive to *this* response's field content at all, or whether
// wallet_add never getting called (it's never once appeared in the log)
// means the real trigger is upstream, e.g. in redeemable_card/!check's own
// response. If this still shows identical 009-2001, the next step is
// treating redeemable_card's shape as suspect instead.
func handlePrereplenishInfo(w http.ResponseWriter, r *http.Request, ip string) {
	w.Write([]byte(`{"prereplenish_info":{}}`))
}

// handleWalletAdd serves POST /ninja/ws/my/balance/current/!wallet_add, the
// Add Funds flow's final commit step (string table: "ninja/ws/my/transaction/",
// plus an embedded sample response shaped {"transaction_result":{"transaction_id":...,
// "post_balance":...}}). The actual credit already happened in
// handleRedeemableCard, so this just reports the current balance back under
// that shape to let the client show its success screen.
func handleWalletAdd(w http.ResponseWriter, r *http.Request, ip string) {
	pid := fetchRealPID(r)
	fmt.Fprintf(w, `{"transaction_result":{"transaction_id":"%d","post_balance":%s}}`,
		time.Now().UnixNano()%100000000, ninjaBalanceJSON(walletBalance(pid)))
}
