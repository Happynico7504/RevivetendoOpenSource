#!/bin/bash
# Concatenates the authored src/js/gm/*.js files into the exact MargeFile*.js
# bundle names index.html's (lost) release-mode loader expects - see
# index.html's loadScriptBeforeGoogleMapsAPI() (-> MargeFile10.js) and
# loadScripts() (-> MargeFileOSS.js, MargeFile01-05.js). Re-run after editing
# anything under src/.
set -euo pipefail
cd "$(dirname "$0")"

SRC=src/js
OUT="static/d-1_2_TRFkfLbPPkNnG7Q6vT/Yn5ccF5yhRpHvNDoYKrhYr3pqbVctI3NvWfwyULBxjURT1FOJOhGtP1xObeyFStQL7DjWu75V2iKDyReMf2w12C3HDbYBQrBwbHF/js"
mkdir -p "$OUT"

concat() {
	local out="$1"; shift
	{
		echo "/* $(basename "$out") - built by wiistreetu-server/build.sh, do not edit directly - edit src/js/... and re-run. */"
		for f in "$@"; do
			echo
			echo "/* --- $f --- */"
			cat "$SRC/$f"
		done
	} > "$OUT/$out"
}

# Loaded before the (stubbed) Google Maps API script - see
# index.html's loadScriptBeforeGoogleMapsAPI().
concat MargeFile10.js \
	gm/util/ViewModelBase.js \
	gm/util/Debug.js \
	gm/util/Config.js \
	gm/util/Localization.js \
	gm/util/MapsConfig.js \
	gm/views/CheckWbcViewModel.js \
	gm/views/CalibrationDrcViewModel.js \
	gm/views/CalibrationWbcViewModel.js \
	gm/views/TitleViewModel.js \
	gm/views/SvViewModel.js \
	gm/views/play/PlayMenuViewModel.js \
	gm/views/debug/DebugViewModel.js

# Loaded after the Maps API script resolves - see index.html's loadScripts().
concat MargeFile01.js \
	gm/core/Bindings.js \
	gm/core/Main.js \
	gm/views/LoadingViewModel.js \
	gm/views/EulaViewModel.js \
	gm/views/CommonViewModelTV.js \
	gm/views/RemainingStubs.js

# Third-party OSS deps the original MargeFileOSS.js bundled (jQuery, Knockout
# 2.3.0 - the exact version the lost debug-mode script list named, Underscore,
# and CryptoJS's hmac-sha1/enc-base64 components) - period-correct public
# libraries, not Nintendo's own code, vendored under vendor/ instead of
# fetched at build time so this doesn't depend on the internet.
{
	echo "/* MargeFileOSS.js - vendored OSS deps (jQuery 1.10.2, CryptoJS 3.1.2 core/sha1/hmac/enc-base64, Knockout 2.3.0, Underscore 1.5.2). Built by build.sh - edit vendor/ and re-run. */"
	for f in jquery.js core.js sha1.js hmac-sha1.js enc-base64-min.js knockout-2.3.0.js underscore.js; do
		echo
		cat "vendor/$f"
		echo ";"
	done
} > "$OUT/MargeFileOSS.js"

# Reserved for future growth (real Map/Sv/Search/Miiverse/... implementations) -
# index.html's releaseMode script list expects these filenames to exist even
# though we have nothing to put in them yet.
for n in 02 03 04 05; do
	echo "/* MargeFile$n.js - reserved for future implementation, intentionally empty. */" > "$OUT/MargeFile$n.js"
done

# Served standalone (not part of any MargeFile bundle) - see MapsConfig.js.
cp src/js/maps-api-stub.js "$OUT/maps-api-stub.js"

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
