package main

// ServiceItem (protocol 0x77) is WSC's eShop/online-pass protocol. Before
// online play the game calls GetServiceItemRight (method 0xC); without a
// valid "24-hour ticket" it blocks at "Obtaining data" and eventually shows
// 106-0112. This was previously misidentified in main.go's generic-proto
// handler as "a US-region DataStore SearchObject variant" because its method
// ID (0xC) happens to collide with datastore.MethodSearchObject - it is
// actually always GetServiceItemRightRequest, confirmed against
// nex-protocols-go's v2 service-item/wii-sports-club package (ProtocolID
// 0x77, MethodGetServiceItemRightRequest 0xC).
//
// Confirmed on real hardware (2026-12-20): the console ACKs method 0xC with
// just the requestID, gets an unsolicited NotificationEvent (protocol 0xE,
// method 0x1, category 115 = ServiceItemRequestCompleted) with Param2=200,
// AND THEN polls method 0xD ~70ms later (contradicting the older
// feedback_wsc_subscription memory's claim that it never polls 0xD - it
// does on this build) expecting the real right structure in response.
//
// For a denial, guesses tried on hardware so far (all with an empty
// NullableRightInfos list - nothing to report):
//   - HTTPStatus=403, ErrorCode=0 -> 106-1500 "ServiceItem::Unknown", a
//     generic but GRACEFUL error (an on-screen message, no restart needed).
//   - HTTPStatus=200, ErrorCode=0x006C0007 (the full packed NEX result code
//     for ConsumptionRightShortage) -> 199-9998, one of Nintendo's
//     "something broke, reboot and try again" system-wide crash codes.
//   - HTTPStatus=200, ErrorCode=7 (just the small code) -> same severity,
//     119-9998 (an undocumented module, also told the user to reboot).
//   - HTTPStatus=200, ErrorCode=0, empty list -> back to 106-0112, the
//     ORIGINAL timeout this whole fix started from: the client reads
//     HTTPStatus=200 as "there's a right," finds the list empty, and just
//     hangs waiting rather than erroring - it never falls back to showing
//     any error at all.
//
// So HTTPStatus=200 is never safe with an empty list, regardless of
// ErrorCode (crash if nonzero, silent timeout if zero) - the client only
// skips expecting a populated NullableRightInfos when HTTPStatus says "not
// OK." And no nonzero ErrorCode tried so far avoided a crash either, so
// without real RE data on what that field actually holds, guessing at it is
// more likely to find another crash than the specific 106-150X message.
// Settled on the one combination that was graceful: HTTPStatus=403,
// ErrorCode=0 always for a denial. 106-1500 is generic, but it's an
// on-screen error the player can dismiss and retry - not a crash, and not a
// silent hang - good enough for "you can't afford this right now" until
// someone has real RPX disassembly to work from.
//
// Previously every account got this ticket for free, forever (no real
// paywall - see the superseded comment this file replaces). Now a 24h window
// actually costs wscTicketPriceCoins RevivetendoCoin: GetServiceItemRight is
// the only hook a NEX-only server has into "does this player want to start
// playing" (there is no HTTP eShop catalog entry backing WSC on this
// deployment), so a player with no active window is charged right here, at
// the point they ask for the right. wsc-secure has no Postgres connection of
// its own (only Mongo - see db.go), so the charge goes through
// account-proxy's wallet over its internal HTTP listener, the same way
// relay-admin's coins admin page does (see coins_admin.go there).
import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	nex "github.com/PretendoNetwork/nex-go"
)

const (
	serviceItemProtocolID = 0x77

	methodSIPurchaseServiceItemRequest  = 0x4
	methodSIGetServiceItemRightRequest  = 0xC
	methodSIGetServiceItemRightResponse = 0xD
	methodSIUpdateAndGetTicketInfo      = 0x11
	methodSILoadUserInfo                = 0x12
	methodSISaveUserInfo                = 0x13

	// limitationTypeTimeLimit is the ServiceItemLimitation.LimitationType the
	// game checks for a paid-24h-ticket deadline (RPX: TicketSeq /
	// CheckPaid24hTicketDeadline walks ServiceItemRightInfo -> AccountRight
	// and keeps the largest LimitationValue among rights with this type).
	limitationTypeTimeLimit = 1

	wscTicketLifetime   = 24 * time.Hour
	wscTicketPriceCoins = 3

	// BuildNotificationType(ServiceItemRequestCompleted=115, subtype=0) - see
	// the notificationEvent plumbing in main.go (protocol 0xE).
	notificationTypeServiceItemRequestDone = 115 * 1000

	// ServiceItem result codes, by their small code within NEX module 0x6C
	// (see the package comment - NOT the packed 32-bit form, that gave
	// 199-9998 instead of a ServiceItem-specific error). nexResultServiceItemOK
	// is not a real result code, just this file's sentinel for "no error"
	// (always sent as ErrorCode=0 on success).
	nexResultServiceItemOK                       = 0
	nexResultServiceItemConsumptionRightShortage = 7 // 106-1506: can't afford a pass
)

var serviceItemRequestID uint32

// nextServiceItemRequestID hands the client an ID it echoes back in its 0xC
// ACK and then in its method 0xD poll (confirmed on hardware 2026-12-20:
// unlike the old assumption, this build DOES poll 0xD, ~70ms after the
// NotificationEvent push).
func nextServiceItemRequestID() uint32 {
	serviceItemRequestID++
	return serviceItemRequestID
}

// pendingRightCalls holds what's needed to answer a method 0xD poll for a
// requestID handed out by handleGetServiceItemRight: the client echoes only
// the ID back, so the referenceID/status/expiry from the matching 0xC call
// have to be looked up rather than re-derived.
var (
	pendingRightCalls   = map[uint32]rightCallState{}
	pendingRightCallsMu sync.Mutex
)

type rightCallState struct {
	referenceID string
	errorCode   uint32 // nexResultServiceItemOK (0) on success
	expiresAt   time.Time
}

// handleServiceItem dispatches protocol 0x77 calls. Methods this server has
// no real behavior for (Hello, HTTPGet, ListServiceItem, GetBalance,
// GetPrepurchaseInfo, GetPurchaseHistory, GetNotice, the challenge/event
// methods, ...) get the same empty-ack stub every other unhandled protocol
// gets in main.go, which is enough for WSC not to core-timeout on them.
func handleServiceItem(client *nex.Client, callID, methodID uint32, params []byte) {
	switch methodID {
	case methodSIGetServiceItemRightRequest:
		handleGetServiceItemRight(client, callID, params)
	case methodSIGetServiceItemRightResponse:
		handleGetServiceItemRightResponse(client, callID, params)
	case methodSIPurchaseServiceItemRequest:
		handlePurchaseServiceItem(client, callID, params)
	case methodSILoadUserInfo:
		handleServiceItemLoadUserInfo(client, callID)
	case methodSISaveUserInfo:
		handleServiceItemSaveUserInfo(client, callID, params)
	case methodSIUpdateAndGetTicketInfo:
		handleUpdateAndGetTicketInfo(client, callID)
	default:
		fmt.Printf("ServiceItem stub: PID=%d method=0x%x params=%x\n", client.PID(), methodID, params)
		sendResponse(client, serviceItemProtocolID, callID, methodID, []byte{})
	}
}

func handleGetServiceItemRight(client *nex.Client, callID uint32, params []byte) {
	pid := client.PID()
	in := nex.NewStreamIn(params, nexServer)
	referenceID, _ := in.ReadString()

	reqID := nextServiceItemRequestID()
	out := nex.NewStreamOut(nexServer)
	out.WriteUInt32LE(reqID)
	sendResponse(client, serviceItemProtocolID, callID, methodSIGetServiceItemRightRequest, out.Bytes())

	go func() {
		errorCode := grantOrChargeServiceItemRight(pid)
		expiresAt, _ := dbGetServiceItemRight(pid)

		pendingRightCallsMu.Lock()
		pendingRightCalls[reqID] = rightCallState{referenceID: referenceID, errorCode: errorCode, expiresAt: expiresAt}
		pendingRightCallsMu.Unlock()

		// Param2=200/403 mirrors HTTPStatus below - see the package comment
		// for why ErrorCode itself stays 0 on the wire either way.
		param2 := uint32(200)
		if errorCode != nexResultServiceItemOK {
			param2 = 403
		}
		event := newNotificationEvent()
		event.PIDSource = pid
		event.Type = notificationTypeServiceItemRequestDone
		event.Param1 = reqID
		event.Param2 = param2
		event.StrParam = referenceID
		sendNotification(pid, event)
		fmt.Printf("ServiceItem: GetServiceItemRight PID=%d referenceId=%q -> errorCode=%#x\n", pid, referenceID, errorCode)
	}()
}

// handleGetServiceItemRightResponse answers a method 0xD poll - confirmed on
// hardware 2026-12-20 that this build sends one ~70ms after the
// NotificationEvent push, previously left as an empty-ack stub, which is
// almost certainly why the client hung on "loading" instead of unlocking:
// 0xD needs the real ServiceItemGetServiceItemRightResponse structure
// (EShopResponse + the RightInfo/AccountRight/Limitation the game's
// CheckPaid24hTicketDeadline walks for its deadline), not an empty body.
// Field layout from nex-protocols-go v2's service-item/wii-sports-club
// types; no structure-version headers because this server runs NEX 3.4.0
// (see main.go's SetDefaultNEXVersion - WriteStructure only adds them at
// NEX >= 3.5), matching every other hand-written structure in this codebase.
func handleGetServiceItemRightResponse(client *nex.Client, callID uint32, params []byte) {
	pid := client.PID()
	in := nex.NewStreamIn(params, nexServer)
	reqID := in.ReadUInt32LE()

	pendingRightCallsMu.Lock()
	state, ok := pendingRightCalls[reqID]
	delete(pendingRightCalls, reqID)
	pendingRightCallsMu.Unlock()

	out := nex.NewStreamOut(nexServer)
	if !ok {
		// Nothing on file for this requestID (e.g. the server restarted
		// between the 0xC ACK and this poll) - answer refused rather than
		// guess at a deadline.
		fmt.Printf("ServiceItem: GetServiceItemRightResponse poll PID=%d requestId=%d: no pending state\n", pid, reqID)
		writeServiceItemEShopResponse(out, 403, nexResultServiceItemOK, "")
		out.WriteUInt32LE(0) // NullableRightInfos: empty
		sendResponse(client, serviceItemProtocolID, callID, methodSIGetServiceItemRightResponse, out.Bytes())
		return
	}

	httpStatus := uint32(200)
	if state.errorCode != nexResultServiceItemOK {
		httpStatus = 403
	}
	// ErrorCode is always 0 on the wire, regardless of outcome - see the
	// package comment: every nonzero value tried so far crashed the client.
	// HTTPStatus alone carries the denial.
	writeServiceItemEShopResponse(out, httpStatus, nexResultServiceItemOK, "")
	if state.errorCode != nexResultServiceItemOK {
		out.WriteUInt32LE(0) // NullableRightInfos: empty - no right to report
		sendResponse(client, serviceItemProtocolID, callID, methodSIGetServiceItemRightResponse, out.Bytes())
		fmt.Printf("ServiceItem: GetServiceItemRightResponse poll PID=%d requestId=%d referenceId=%q -> errorCode=%#x\n", pid, reqID, state.referenceID, state.errorCode)
		return
	}

	out.WriteUInt32LE(1) // NullableRightInfos: one ServiceItemRightInfos
	out.WriteUInt32LE(1) //   RightInfos: one ServiceItemRightInfo
	out.WriteString(state.referenceID)
	out.WriteUInt32LE(1)   //   AccountRights: one ServiceItemAccountRight
	out.WriteUInt32LE(pid) //     PID
	out.WriteUInt32LE(limitationTypeTimeLimit)
	out.WriteUInt32LE(uint32(state.expiresAt.Unix())) //     LimitationValue = deadline
	sendResponse(client, serviceItemProtocolID, callID, methodSIGetServiceItemRightResponse, out.Bytes())
	fmt.Printf("ServiceItem: GetServiceItemRightResponse poll PID=%d requestId=%d referenceId=%q deadline=%s\n",
		pid, reqID, state.referenceID, state.expiresAt.Format(time.RFC3339))
}

// writeServiceItemEShopResponse writes a ServiceItemEShopResponse (the
// header every ServiceItem response leads with): httpStatus/errorCode mirror
// the real eShop's HTTP status + its own error code, correlationId is left
// empty (no real HTTP eShop transaction backs these calls).
func writeServiceItemEShopResponse(out *nex.StreamOut, httpStatus, errorCode uint32, correlationID string) {
	out.WriteUInt32LE(httpStatus)
	out.WriteUInt32LE(errorCode)
	out.WriteString(correlationID)
}

// handlePurchaseServiceItem is a safety net in case some build of WSC calls
// this directly instead of relying on GetServiceItemRight's auto-charge -
// not confirmed on hardware either way. It charges the same price and grants
// the same window, then ACKs with just the requestID like the real async
// Request/Response pattern expects.
func handlePurchaseServiceItem(client *nex.Client, callID uint32, params []byte) {
	pid := client.PID()
	reqID := nextServiceItemRequestID()
	out := nex.NewStreamOut(nexServer)
	out.WriteUInt32LE(reqID)
	sendResponse(client, serviceItemProtocolID, callID, methodSIPurchaseServiceItemRequest, out.Bytes())

	go func() {
		errorCode := grantOrChargeServiceItemRight(pid)
		fmt.Printf("ServiceItem: PurchaseServiceItem PID=%d -> errorCode=%#x\n", pid, errorCode)
	}()
}

// grantOrChargeServiceItemRight is the actual paywall: a player who already
// has an unexpired window gets waved through for free; otherwise
// wscTicketPriceCoins is debited from their RevivetendoCoin wallet and, only
// on success, a fresh 24h window is granted. Returns nexResultServiceItemOK
// (0) on success, or the packed NEX result code to report back to the
// client otherwise.
func grantOrChargeServiceItemRight(pid uint32) uint32 {
	if dbHasActiveServiceItemRight(pid) {
		return nexResultServiceItemOK
	}
	ref := fmt.Sprintf("wsc-pass:%d:%d", pid, time.Now().UnixNano())
	bal, ok, err := wscSpendCoins(pid, wscTicketPriceCoins, "wsc 24h online pass", ref)
	if err != nil {
		fmt.Printf("ServiceItem: coin spend for PID=%d failed: %v\n", pid, err)
		return nexResultServiceItemConsumptionRightShortage
	}
	if !ok {
		fmt.Printf("ServiceItem: PID=%d can't afford a 24h pass (%d coins, balance %d)\n", pid, wscTicketPriceCoins, bal)
		return nexResultServiceItemConsumptionRightShortage
	}
	dbSetServiceItemRight(pid, time.Now().Add(wscTicketLifetime))
	fmt.Printf("ServiceItem: PID=%d bought a 24h pass for %d coins, balance %d\n", pid, wscTicketPriceCoins, bal)
	return nexResultServiceItemOK
}

// handleServiceItemLoadUserInfo answers with the saved opaque buffer and an
// entry-ticket count that reflects the paid 24h window rather than anything
// the client itself tracks - a player with an active window reads back a
// large ticket count so "free time ran out" doesn't resurface mid-window.
func handleServiceItemLoadUserInfo(client *nex.Client, callID uint32) {
	pid := client.PID()
	_, buf := dbLoadServiceItemUserInfo(pid)
	var tickets uint32
	if dbHasActiveServiceItemRight(pid) {
		tickets = 99999
	}
	out := nex.NewStreamOut(nexServer)
	out.WriteUInt32LE(tickets)
	out.WriteQBuffer(buf)
	sendResponse(client, serviceItemProtocolID, callID, methodSILoadUserInfo, out.Bytes())
}

func handleServiceItemSaveUserInfo(client *nex.Client, callID uint32, params []byte) {
	pid := client.PID()
	in := nex.NewStreamIn(params, nexServer)
	in.ReadUInt32LE() // NumTotalEntryTicket - ignored, see dbSaveServiceItemUserInfo
	buf, _ := in.ReadQBuffer()
	dbSaveServiceItemUserInfo(pid, buf)
	sendResponse(client, serviceItemProtocolID, callID, methodSISaveUserInfo, []byte{})
}

// handleUpdateAndGetTicketInfo covers the challenge/event ticket feature,
// which this server has nothing to offer for - two empty lists (TicketInfo,
// Event) is enough for the client to move on without it.
func handleUpdateAndGetTicketInfo(client *nex.Client, callID uint32) {
	out := nex.NewStreamOut(nexServer)
	out.WriteUInt32LE(0) // empty ServiceItemTicketInfo list
	out.WriteUInt32LE(0) // empty ServiceItemEvent list
	sendResponse(client, serviceItemProtocolID, callID, methodSIUpdateAndGetTicketInfo, out.Bytes())
}

// wscCoinsSpendURL is account-proxy's localhost-only wallet endpoint (a var
// so tests can point it elsewhere).
var wscCoinsSpendURL = "http://127.0.0.1:9191/internal/coins/spend"

type wscCoinsSpendResult struct {
	Balance int  `json:"balance"`
	OK      bool `json:"ok"`
}

// wscSpendCoins debits amount RevivetendoCoin from pid's wallet via
// account-proxy (this server has no Postgres connection of its own - see
// db.go). ok is false only on insufficient balance; a repeated ref never
// double-charges (account-proxy dedupes on it). Requires PN_COIN_ADMIN_TOKEN
// to be set in this process's environment as well as account-proxy's.
func wscSpendCoins(pid uint32, amount int, reason, ref string) (balance int, ok bool, err error) {
	token := os.Getenv("PN_COIN_ADMIN_TOKEN")
	if token == "" {
		return 0, false, fmt.Errorf("PN_COIN_ADMIN_TOKEN is not configured")
	}
	body, _ := json.Marshal(map[string]interface{}{
		"pid": pid, "amount": amount, "reason": reason, "ref": ref,
	})
	req, _ := http.NewRequest("POST", wscCoinsSpendURL, bytes.NewReader(body))
	req.Header.Set("X-Coin-Token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("coins/spend: %s: %s", resp.Status, string(out))
	}
	var res wscCoinsSpendResult
	if err := json.Unmarshal(out, &res); err != nil {
		return 0, false, err
	}
	return res.Balance, res.OK, nil
}
