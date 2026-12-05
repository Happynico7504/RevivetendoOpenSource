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
