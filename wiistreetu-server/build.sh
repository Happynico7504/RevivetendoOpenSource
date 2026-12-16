#!/bin/bash
# Copies the REAL recovered Wii Street U client into the exact paths
# index.html's (previously thought lost) release-mode loader expects - see
# index.html's loadScriptBeforeGoogleMapsAPI() (-> MargeFile10.js) and
# loadScripts() (-> MargeFileOSS.js, MargeFile01-05.js). recovered/ holds the
# genuine original bytes recovered 2026-12-15 from a real console's own
# WebKit HTTP disk cache (content/.../common/shared/cache/{cache.fat,*.dcf}
# in a save-data backup, parsed per the real on-disk format in the Wii Street
# U OSS disclosure's HTTPCache.cpp) - NOT the from-scratch src/js/gm/*
# reimplementation this project built earlier in its absence (kept on disk,
# unused by this build, as a historical record of what was guessed before the
# real files turned up; see git history for how it was wired in).
# Re-run after replacing anything under recovered/.
set -euo pipefail
cd "$(dirname "$0")"

OUT="static/d-1_2_TRFkfLbPPkNnG7Q6vT/Yn5ccF5yhRpHvNDoYKrhYr3pqbVctI3NvWfwyULBxjURT1FOJOhGtP1xObeyFStQL7DjWu75V2iKDyReMf2w12C3HDbYBQrBwbHF/js"
CSS_OUT="static/d-1_2_TRFkfLbPPkNnG7Q6vT/Yn5ccF5yhRpHvNDoYKrhYr3pqbVctI3NvWfwyULBxjURT1FOJOhGtP1xObeyFStQL7DjWu75V2iKDyReMf2w12C3HDbYBQrBwbHF/css"
mkdir -p "$OUT/gm/resource" "$CSS_OUT"

cp recovered/js/MargeFile01.js recovered/js/MargeFile02.js recovered/js/MargeFile03.js \
	recovered/js/MargeFile04.js recovered/js/MargeFile05.js \
	recovered/js/MargeFileOSS.js "$OUT/"

# TEMPORARY (see diag-shim.js's doc comment): prepended, not substituted, so
# MargeFile10.js's own real bytes are untouched - remove this cat once the
# post-MargeFile05.js stall being debugged (2026-12-15) is understood.
cat diag-shim.js recovered/js/MargeFile10.js > "$OUT/MargeFile10.js"

# The real release-mode localization/UI data table (gm.util.Config loads this
# single file in release builds; debug builds load several smaller ones we
# don't have - see MargeFile01.js's isRelease branch).
cp recovered/js/gm/resource/data.json "$OUT/gm/resource/data.json"

# Injected dynamically as a <link> into both tvDocument and gamePadDocument
# (MargeFile10.js: `var url=baseUrl+"css/network.css"`), not referenced from
# index.html's own static <link> tags (those load css/common.css and
# css/style-tv.css, which - unlike the JS - the console already has locally on
# the real game disc and needs nothing from this server).
cp recovered/css/network.css "$CSS_OUT/network.css"

# NOTE: the real recovered client (MargeFile10.js's gm.util.MapsConfig.getMapsAPIUrl)
# requests the Google Maps JS API directly at https://maps.googleapis.com/maps/api/js,
# not at any path under this server's own baseUrl - so unlike the old from-scratch
# reimplementation, there's no "js/maps-api-stub.js" to copy here. That request is
# instead redirected (DNS) and answered directly by account-proxy's own
# handleMapsAPIStub (see account-proxy/wiistreetu.go) - src/js/maps-api-stub.js is
# kept on disk as a historical record alongside the rest of src/js/gm/ but is no
# longer built or served from here.

# index.html/index-gp.html load these via plain <script src="js/tlb/nwf.js">/
# <script src="js/ncl/nwf.js"> relative to themselves - real shipped disc
# files, not ours to author, but served here too (not just read off local
# disc) since this title's content is predominantly network-loaded and the
# browser may fetch these the same way rather than via a local FS read (an
# Inkay-side FSOpenFile/FSReadFile content-redirect for tlb/nwf.js was tried
# and confirmed to have no effect - see Inkay commit history). tlb/nwf.js
# here is patched (GamePad dev-browser-polyfill iframe pushed off-screen,
# byte-identical length to the original disc file in case something still
# does read it locally); ncl/nwf.js is the unmodified original (its own
# polyfill never activates - window.nwf already exists by the time it runs
# the guard - so there was nothing worth patching in it).
mkdir -p "$OUT/tlb" "$OUT/ncl"
cp vendor-disc/js/tlb/nwf.js "$OUT/tlb/nwf.js"
cp vendor-disc/js/ncl/nwf.js "$OUT/ncl/nwf.js"

echo "Built into $OUT:"
ls -la "$OUT"
