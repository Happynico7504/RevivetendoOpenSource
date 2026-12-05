package main

import (
	"log"
	"net/http"
	"path/filepath"
	"strings"
)

// wiiStreetUStaticDir serves the js/ bundle that the real Wii Street U client
// fetched at runtime from https://whx.cdn.nintendo.net/ before that domain went
// NXDOMAIN - the client never shipped this JS on disc at all (confirmed via the
// EUR title dump: index.html builds `baseUrl` from this exact hardcoded path and
// loads MargeFile10.js, then MargeFileOSS.js/MargeFile01-05.js, from it). Since
// the original bundle is unrecoverable (whx.cdn.nintendo.net is dead, no Wayback
// Machine captures found, no NAND cache from a pre-2016 console available), this
// serves a from-scratch reimplementation built from the views/css/img the EUR
// disc dump DOES still have, matching the ViewModel contract those shipped
// views/*.html files expect (see wiistreetu-server/src/js/gm/core/Main.js's doc
// comment for the reverse-engineered boot sequence). Build with
// wiistreetu-server/build.sh after editing anything under
// wiistreetu-server/src/.
const wiiStreetUStaticDir = "/nico-pretendo-bridge/wiistreetu-server/static"

// handleWiiStreetU answers every request to whx.cdn.nintendo.net (redirected to
// us via DNS the same way discovery.olv.nintendo.net/api.olv.nintendo.net are -
// see is3DSSensitiveHost's doc comment on that general pattern). Minimal base:
// only the exact js/ paths the EUR client's bootstrap hardcodes are implemented;
// anything else 404s and gets logged so an unexpected real-hardware request can
// be picked up and implemented next.
func handleWiiStreetU(w http.ResponseWriter, r *http.Request) {
	cleanPath := filepath.Clean("/" + r.URL.Path)
	fsPath := filepath.Join(wiiStreetUStaticDir, cleanPath)
	if !strings.HasPrefix(fsPath, wiiStreetUStaticDir+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}

	if strings.HasSuffix(cleanPath, ".js") {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	}

	log.Printf("whx CDN (Wii Street U): %s %s from %s -> %s", r.Method, r.URL.Path, realIP(r), fsPath)
	http.ServeFile(w, r, fsPath)
}
