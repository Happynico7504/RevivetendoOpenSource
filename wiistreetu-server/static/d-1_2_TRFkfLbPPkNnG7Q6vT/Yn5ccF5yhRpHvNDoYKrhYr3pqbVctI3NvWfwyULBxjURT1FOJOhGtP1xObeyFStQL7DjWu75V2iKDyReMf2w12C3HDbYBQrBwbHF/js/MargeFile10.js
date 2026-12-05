/* MargeFile10.js - built by wiistreetu-server/build.sh, do not edit directly - edit src/js/... and re-run. */

/* --- gm/util/ViewModelBase.js --- */
/* gm/util/ViewModelBase.js - shared helper for every ViewModel. Every view div in
 * index.html/index-gp.html is bound as `visible: $root.views.tv.visible` (or
 * `.gp.visible`) against ONE shared ViewModel instance per logical view (confirmed:
 * the same gm/views/TitleViewModel path backs both the TV div bound to
 * views.tv.visible and the GamePad div bound to views.gp.visible). */
window.gm = window.gm || {};

gm.util = gm.util || {};

gm.util.makeViewsVisibility = function () {
	return {
		tv: { visible: ko.observable(false) },
		gp: { visible: ko.observable(false) }
	};
};

// Placeholder ViewModel for any view we haven't implemented yet - keeps gm.Main's
// view scan from failing on a missing constructor while that screen's real logic
// is still unwritten. Never shown (its "replace"/"show" targets just won't appear).
gm._makeStubViewModel = function (name) {
	var ctor = function () {
		this.views = gm.util.makeViewsVisibility();
		gm.util.Debug.log('stub ViewModel in use for ' + name + ' - not implemented yet');
	};
	// gm.Main checks this flag to decide whether it's safe to lazy-load this
	// view's real HTML and ko.applyBindings against it - a stub ViewModel has
	// none of the properties that HTML's bindings expect, so Main leaves the
	// view untouched (still class="unloaded") instead of crashing on it.
	ctor.__isStub = true;
	return ctor;
};

/* --- gm/util/Debug.js --- */
/* gm/util/Debug.js - minimal logger, mirrors the "Debug.enabled" gate index.html already checks. */
window.gm = window.gm || {};
gm.util = gm.util || {};

gm.util.Debug = {
	enabled: false,
	log: function () {
		if (!gm.util.Debug.enabled || !window.console) return;
		console.log.apply(console, arguments);
	}
};

/* --- gm/util/Config.js --- */
/* gm/util/Config.js - minimal revival config.
 * APP_VERSION ends in one throwaway trailing char because index.html's onReady()
 * unconditionally does APP_VERSION.slice(0, length-1) when !debugMode. */
window.gm = window.gm || {};
gm.util = gm.util || {};

gm.util.Config = {
	APP_VERSION: '1.0.0d',
	CLIENT_ID: 'deed3ebb879f9287ccc5208617c2c4b4',
	FIRST_RUN_STORAGE_KEY: 'wsu-revival-eula-accepted'
};

/* --- gm/util/Localization.js --- */
/* gm/util/Localization.js - the real string table (js/gm/resource/Messages.js in
 * Nintendo's lost client) never shipped on disc and wasn't recoverable - see the
 * session notes on whx.cdn.nintendo.net being NXDOMAIN. Every piece of UI text in
 * the shipped views/*.html is a `<span class="message" data-msg-id="...">` with no
 * real string anywhere on disc. IDs without a confirmed real string just show the
 * raw message id as a visible placeholder instead of being left blank - easy to
 * find-and-replace as more get confirmed, without touching any view HTML or other
 * JS - see `table` below for the ones recovered so far and how. */
window.gm = window.gm || {};
gm.util = gm.util || {};

gm.util.Localization = {
	// Confirmed, not guessed: these two came directly from reference footage
	// of the real game (a YouTube "Let's take a Look" clip + EULA screenshot
	// the user found 2026-11-25) rather than from any file in the dump - no
	// string table survived anywhere on disc (confirmed via a fresh search:
	// nothing but the language-SWITCHER UI exists, never the actual text
	// data). hexagon_message.0 reads identically in both eula-tv.html and
	// title-tv.html, which fits it being a generic "check your GamePad" hint
	// reused wherever the real interactive content lives on that screen -
	// true for both the EULA confirmation and the title mode picker. Add
	// more IDs here as they get confirmed the same way; everything else
	// keeps falling back to the raw [message.id] placeholder below.
	table: {
		en: {
			'hexagon_message.0': 'Use the Wii U GamePad.',
			'hexagon_message.16': 'Agree to the Terms of Use'
		}
	},

	get: function (msgId) {
		var lang = gm.util.Localization.currentLang || 'en';
		var forLang = gm.util.Localization.table[lang];
		if (forLang && forLang[msgId] != null) return forLang[msgId];
		return '[' + msgId + ']';
	},

	// Walks every .message[data-msg-id] under root (a document or element) and
	// fills in its text. Safe to call repeatedly (e.g. after each lazy view load).
	apply: function (root) {
		var els = root.querySelectorAll('.message[data-msg-id]');
		for (var i = 0; i < els.length; i++) {
			var el = els[i];
			var id = el.getAttribute('data-msg-id');
			if (el.tagName === 'IMG') continue; // tv-guide2 uses an <img>, not text
			el.textContent = gm.util.Localization.get(id);
		}
	}
};

/* --- gm/util/MapsConfig.js --- */
/* gm/util/MapsConfig.js - stands in for Nintendo's lost client. index.html calls
 * setup() then getMapsAPIUrl(...) to build the <script src> for the real Google
 * Maps JS API; for now this points at a local stub that just fires the callback
 * without loading any real maps API, so boot completes without a Google API key.
 * Swap MAPS_API_KEY in and flip USE_REAL_API once billing/key is set up - nothing
 * else in the boot chain needs to change. */
window.gm = window.gm || {};
gm.util = gm.util || {};

gm.util.MapsConfig = {
	USE_REAL_API: false,
	MAPS_API_KEY: '',

	setup: function () {
		gm.util.Debug.log('MapsConfig.setup (stub - real Maps API not wired up yet)');
	},

	// index.html calls this before any scripts have fired, passing both documents
	// in so (eventually) the GamePad webview can get the same Maps callbacks.
	onLoadGamePad: function (baseUrl, tvDocument, gamePadDocument) {
		gm._gamePadDocument = gamePadDocument;
	},

	getMapsAPIUrl: function (callbackName, lang, region, regionString) {
		if (gm.util.MapsConfig.USE_REAL_API && gm.util.MapsConfig.MAPS_API_KEY) {
			return 'https://maps.googleapis.com/maps/api/js?key=' +
				encodeURIComponent(gm.util.MapsConfig.MAPS_API_KEY) +
				'&language=' + encodeURIComponent(lang || 'en') +
				'&region=' + encodeURIComponent(region || 'US') +
				'&callback=' + encodeURIComponent(callbackName);
		}
		return window.baseUrl + 'js/maps-api-stub.js?callback=' + encodeURIComponent(callbackName);
	}
};

/* --- gm/views/CheckWbcViewModel.js --- */
/* gm/views/CheckWbcViewModel.js - Wii Balance Board check screen. Not implemented
 * yet (minimal base defers calibration flow) - stub keeps the early bootstrap from
 * failing on a missing constructor. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.CheckWbcViewModel = gm._makeStubViewModel('CheckWbcViewModel');

/* --- gm/views/CalibrationDrcViewModel.js --- */
/* gm/views/CalibrationDrcViewModel.js - GamePad-tilt calibration screen. Stub for
 * the minimal base; real implementation deferred along with Street View. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.CalibrationDrcViewModel = gm._makeStubViewModel('CalibrationDrcViewModel');

/* --- gm/views/CalibrationWbcViewModel.js --- */
/* gm/views/CalibrationWbcViewModel.js - Wii Balance Board calibration screen. Stub
 * for the minimal base; real implementation deferred along with Street View. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.CalibrationWbcViewModel = gm._makeStubViewModel('CalibrationWbcViewModel');

/* --- gm/views/TitleViewModel.js --- */
/* gm/views/TitleViewModel.js - backs both title-tv.html (static, no bindings) and
 * title-gp.html (mode picker + config/help/debug buttons). Real behavior: letting
 * the player actually pick WBC/DRC/slideshow mode is deferred until Map/Street
 * View exist - for the minimal base this just tracks selection and never crashes
 * navigating into the as-yet-unimplemented Map/Setting/HelpMenu/Debug views. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.TitleViewModel = function () {
	var self = this;
	this.views = gm.util.makeViewsVisibility();

	this.selected = ko.observable(1); // title-gp.html marks index 1 (DRC) pre-selected
	this.hasNotice = ko.observable(false);
	// Enabled deliberately (2026-11-25) - this is the real shipped debug panel
	// (views/debug/debug-gp.html / DebugViewModel.js), not a placeholder; see
	// title-debug-open's `show: {id: '#debug-view', ...}` binding below.
	this.enableDebug = ko.observable(true);

	// animClass()[i] feeds `css: animClass()[i]` on each of the 3 mode items -
	// real client had a slide animation here; minimal base applies no classes.
	this.animClass = ko.computed(function () {
		return [{}, {}, {}];
	});

	this.onClickButton = function (data, event) {
		var el = event.currentTarget;
		var index = parseInt(el.getAttribute('data-index'), 10);
		if (!isNaN(index)) self.selected(index);
		gm.util.Debug.log('TitleViewModel.onClickButton index=' + index + ' (Map/Street View not implemented yet)');
	};

	this.onSlideAnimStart = function () {};
	this.onSlideAnimEnd = function () {};

	this.onClickPlayButton = function () {
		gm.util.Debug.log('TitleViewModel.onClickPlayButton (record menu not implemented yet)');
	};
};

/* --- gm/views/SvViewModel.js --- */
/* gm/views/SvViewModel.js - the actual Street View screen. Deferred: needs the
 * real Google Maps JS API (Street View Service) wired up via MapsConfig first,
 * plus figuring out the ext-sphereview native module's tile-loading contract.
 * Stub for now so the early bootstrap (MargeFile10) doesn't fail on a missing
 * constructor. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.SvViewModel = gm._makeStubViewModel('SvViewModel');

/* --- gm/views/play/PlayMenuViewModel.js --- */
/* gm/views/play/PlayMenuViewModel.js - the "謎メニュー" (mystery/record) menu
 * reachable from Title's record button. Stub for the minimal base. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.play = gm.views.play || {};
gm.views.play.PlayMenuViewModel = gm._makeStubViewModel('play/PlayMenuViewModel');

/* --- gm/views/debug/DebugViewModel.js --- */
/* gm/views/debug/DebugViewModel.js - in-game debug panel (views/debug/debug-gp.html),
 * opened from title-gp.html's hidden "Debug" button once TitleViewModel.enableDebug
 * is true. Confirmed this is the "simple debug menu... displayed on the GamePad"
 * TCRF documents (no trigger details there beyond "it exists") - it's app-level dev
 * tooling (dialog tester, bookmark/route/wataru data fill-clear, restart), not a
 * native/system diagnostic surface, so it won't show window.nwf's state or similar -
 * but it's a real, already-shipped feature, cheap and safe to turn on. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.debug = gm.views.debug || {};

gm.views.debug.DebugViewModel = function () {
	var self = this;
	this.views = gm.util.makeViewsVisibility();

	// debug-gp.html's own top-level #title-debug wrapper is a copy-paste leftover
	// from title-gp.html (same id, same `visibleEx: {visible: enableDebug}`
	// binding) - confirmed live via a "Can't find variable enableDebug" error
	// once binding failures started reporting on-screen. Always true here:
	// reaching this view at all already means TitleViewModel.enableDebug was
	// true and the Debug button was shown.
	this.enableDebug = ko.observable(true);

	// "Show Dialog" dropdown + button - lets a developer preview any of the
	// no-sv/go-to/go-nearby style dialogs without having to reach the real
	// in-game condition that would normally trigger them.
	this.debugDialogs = ko.observableArray([
		{ name: 'No Street View', text: gm.util.Localization.get('hexagon_message.70') },
		{ name: 'Server Down', text: gm.util.Localization.get('hexagon_error.800') },
		{ name: 'Stamp Acquired', text: gm.util.Localization.get('hexagon_message.742') }
	]);
	this.debugSelectedDialog = ko.observable(this.debugDialogs()[0]);
	this.debugDialogVisible = ko.observable(false);
	this.debugDialogText = ko.observable('');

	this.onClickDebugDialog = function () {
		var selected = self.debugSelectedDialog();
		if (!selected) return;
		self.debugDialogText(selected.text);
		self.debugDialogVisible(true);
	};
	this.onClickDebugDialogClose = function () {
		self.debugDialogVisible(false);
	};

	// "Destination" - shows whatever the current baseUrl is, since that's the
	// most useful single piece of state to confirm at a glance on real hardware
	// (which CDN/folder this boot actually resolved to).
	this.debugDestination = ko.observable(window.baseUrl || '(none)');
	this.onClickDebugDestination = function () {
		gm.util.Debug.log('DebugViewModel: baseUrl=' + window.baseUrl);
	};

	// "Throw Error" - deliberately throws, to confirm error reporting/recovery
	// behaves sanely rather than wedging the page.
	this.debugError = ko.observable('(no error yet)');
	this.onClickDebugError = function () {
		try {
			throw new Error('DebugViewModel: manual test error');
		} catch (e) {
			self.debugError(e.message);
			gm.util.Debug.log('DebugViewModel: ' + e.message);
		}
	};

	// Language switcher - real localization never shipped (see Localization.js),
	// so this just records the choice for now rather than actually reloading
	// with a different language pack.
	this.debugLangs = ko.observableArray([
		{ name: 'English', code: 'en' },
		{ name: 'Japanese', code: 'ja' },
		{ name: 'French', code: 'fr' },
		{ name: 'German', code: 'de' }
	]);
	this.debugSelectedLang = ko.observable(this.debugLangs()[0]);
	this.onClickDebugRestart = function () {
		try { localStorage.setItem('lang', self.debugSelectedLang().code); } catch (e) {}
		gm.util.Debug.log('DebugViewModel: lang set to ' + self.debugSelectedLang().code + ', restarting');
		self.onClickDebugRestartWebkit();
	};

	// Bookmark/route/Wataru (spot-catching minigame) data fill/clear - these
	// features aren't implemented yet, so these are inert for now.
	this.onClickDebugFillBookmark = function () { gm.util.Debug.log('DebugViewModel: Fill Bookmark - not implemented yet'); };
	this.onClickDebugClearBookmark = function () { gm.util.Debug.log('DebugViewModel: Clear Bookmark - not implemented yet'); };
	this.onClickDebugFillBookmarkRoute = function () { gm.util.Debug.log('DebugViewModel: Fill Bookmark Route - not implemented yet'); };
	this.onClickDebugClearBookmarkRoute = function () { gm.util.Debug.log('DebugViewModel: Clear Bookmark Route - not implemented yet'); };
	this.onClickDebugOpenWataruData = function () { gm.util.Debug.log('DebugViewModel: Open Wataru Data - not implemented yet'); };
	this.onClickDebugCloseWataruData = function () { gm.util.Debug.log('DebugViewModel: Close Wataru Data - not implemented yet'); };

	this.onClickDebugRestartWebkit = function () {
		try {
			if (typeof nwf !== 'undefined' && nwf.system && nwf.system.WiiUSystem) {
				nwf.system.WiiUSystem.getInstance().reloadTitle();
				return;
			}
		} catch (e) {}
		window.location.reload();
	};

	// goToDialog/goNearbyDialog previews - left null (the `with:` binding on
	// each simply renders nothing when its value is null, same as on the real
	// map/sv screens before a real destination is chosen).
	this.goToDialog = null;
	this.goNearbyDialog = null;

	// Software-keyboard touch-blocking sheet - never actually opens the
	// keyboard from here, so always hidden.
	this.debugSwkbd = ko.observable(false);
};
