/* gm/core/Main.js - the view manager. index.html does:
 *     main = new gm.Main(document, gamePadDocument, baseUrl, releaseMode);
 * once the GamePad doc, (stubbed) Maps API, and script bundle have all loaded.
 *
 * Every view div in both documents declares data-view-model="gm/views/Foo" and
 * (except loading-view, which is static) data-view="views/foo-tv.html" - see the
 * session notes on how this was reverse engineered from index.html/index-gp.html
 * and the shipped views/*.html's data-bind attributes (one shared ViewModel
 * instance per logical view, bound separately to its tv div via
 * `visible: $root.views.tv.visible` and its gp div via `.gp.visible`).
 *
 * Views whose ViewModel is still a stub (gm._makeStubViewModel, __isStub) are
 * intentionally left untouched - their HTML never gets fetched and
 * ko.applyBindings never runs against them, since a stub has none of the
 * properties their bindings expect. They just stay class="unloaded" until a
 * real ViewModel replaces the stub (see gm._makeStubViewModel's doc comment). */
window.gm = window.gm || {};

gm._resolve = function (path) {
	// "gm/views/play/PlayMenuViewModel" -> gm.views.play.PlayMenuViewModel
	var parts = path.split('/');
	var obj = window;
	for (var i = 0; i < parts.length; i++) {
		if (obj == null) return undefined;
		obj = obj[parts[i]];
	}
	return obj;
};

// Forces an explicit opaque repaint. Confirmed live (2026-11-25, screenshot):
// the native boot splash (meta/bootTvTex.tga, shown by the system before our
// page loads at all) was still visible stacked with our own already-correctly-
// rendering title-tv.html content in the same captured frame - style-tv.css's
// static `body{background-color:#000}` has been there the whole time the page
// loaded, so if the native splash->app swap is gated on detecting an actual
// paint rather than just "the page loaded" (plausible: our boot does more
// async work - fetching bundles, binding views - than the original, lost
// client, so it's slower to produce a first frame), a background that was
// already set in the stylesheet before the renderer ever ran might not count
// as a paint worth swapping for. This forces an unambiguous one: insert a
// full-viewport opaque div, force a synchronous layout read, remove it.
function forceOpaqueRepaint(doc) {
	if (!doc || !doc.body) return;
	var div = doc.createElement('div');
	div.style.cssText = 'position:fixed;top:0;left:0;right:0;bottom:0;background:#000;z-index:2147483647;';
	doc.body.appendChild(div);
	void div.offsetHeight; // force a synchronous reflow/paint
	doc.body.removeChild(div);
}

// Writes an error directly into a document (bright red, impossible to miss in
// a screenshot) instead of only logging, since gm.util.Debug is disabled by
// default and we have no confirmed way to see console output on real
// hardware. Confirmed more than once now (eula-gp.html's missing `scroll`
// binding, debug-gp.html's missing `enableDebug`) that a silent failure here
// is otherwise undiagnosable without another round-trip to get a screenshot
// and guess - and (2026-11-25) that a crash can keep happening FURTHER along
// even after an earlier one is fixed, so every step of gm.Main's own
// constructor that could throw synchronously needs this, not just bindEl's
// async paths.
function showError(doc, message) {
	if (!doc || !doc.body) return;
	var div = doc.createElement('div');
	div.style.cssText = 'position:fixed;top:0;left:0;z-index:2147483647;background:#fff;color:#c00;font-size:16px;padding:4px;white-space:pre-wrap;max-width:100%;';
	div.textContent = message;
	doc.body.appendChild(div);
}

gm.Main = function (tvDocument, gamePadDocument, baseUrl, releaseMode) {
	var self = this;
	gm.Main._instance = this;

	forceOpaqueRepaint(tvDocument);
	forceOpaqueRepaint(gamePadDocument);
	// (Removed: an experimental translateY(-720px) shift on tvDocument.body,
	// tested live 2026-11-25 against the theory that the TV only shows a
	// cropped section of a taller combined canvas - it had ZERO visible
	// effect even on our own confirmed-correctly-rendering content, which
	// rules out that theory AND suggests transform on body isn't honored
	// reliably in this old WebKit build anyway, so it's not a usable lever
	// regardless. The real lead now: the "extra globe" artifact only started
	// appearing after fixing the eula-gp.html `scroll` crash, meaning
	// boot now gets further than before - there's likely still another
	// unguarded crash point past where it used to stop. Hence wrapping every
	// step below in try/catch with a visible on-screen error instead of
	// leaving them able to throw silently.

	this.tvDocument = tvDocument;
	this.gamePadDocument = gamePadDocument;
	this.baseUrl = baseUrl;
	this.releaseMode = releaseMode;
	this.registry = {}; // view id -> {vm, tvEl, gpEl, overlay, isStub}

	function collect(doc, display) {
		if (!doc) return;
		var els = doc.querySelectorAll('.view');
		for (var i = 0; i < els.length; i++) {
			var el = els[i];
			var id = el.id;
			if (!id) continue;
			var entry = self.registry[id] || (self.registry[id] = {});
			entry[display + 'El'] = el;
			if (!entry.modelPath) entry.modelPath = el.getAttribute('data-view-model');
			// Each display has its OWN view file for the same logical view id
			// (title-view's tv element points at views/title-tv.html, its gp
			// element at views/title-gp.html) - confirmed live 2026-11-25: a
			// single shared viewPath here bound both elements to whichever
			// file was collected first (tv, since collect() runs on it
			// before gp), so the gp screen was rendering title-tv.html's
			// world-map background image too.
			entry[display + 'ViewPath'] = el.getAttribute('data-view');
			if (el.classList.contains('overlay')) entry.overlay = true;
		}
	}
	collect(tvDocument, 'tv');
	collect(gamePadDocument, 'gp');

	for (var id in this.registry) {
		try {
			this._initView(id, this.registry[id]);
		} catch (e) {
			showError(tvDocument, 'gm.Main: _initView(' + id + ') threw:\n' + (e && e.stack ? e.stack : e));
		}
	}

	// Boot into Eula (first run) or straight to Title otherwise, then hide the
	// loading screen - loading-view has no visibility binding at all (see
	// LoadingViewModel's doc comment), so it's hidden directly.
	try {
		if (gm.views.EulaViewModel.accepted()) {
			this.showMainView('title-view');
		} else {
			this.showMainView('eula-view');
		}
	} catch (e) {
		showError(tvDocument, 'gm.Main: showMainView threw:\n' + (e && e.stack ? e.stack : e));
	}

	try {
		this._hideLoadingView();
	} catch (e) {
		showError(tvDocument, 'gm.Main: _hideLoadingView threw:\n' + (e && e.stack ? e.stack : e));
	}
};

gm.Main.getInstance = function () {
	return gm.Main._instance;
};

gm.Main.displayForDocument = function (doc) {
	var instance = gm.Main.getInstance();
	if (instance && doc === instance.gamePadDocument) return 'gp';
	return 'tv';
};

gm.Main.prototype._initView = function (id, entry) {
	var ctor = entry.modelPath && gm._resolve(entry.modelPath);
	if (!ctor) {
		gm.util.Debug.log('gm.Main: no ViewModel registered for ' + entry.modelPath + ' (view #' + id + ')');
		return;
	}
	entry.isStub = !!ctor.__isStub;
	entry.vm = new ctor();
	if (entry.isStub) return; // leave class="unloaded", never bind

	var self = this;
	var pending = 0;
	function bindOnce() {
		if (--pending > 0) return;
		gm.util.Debug.log('gm.Main: view #' + id + ' ready');
	}

	// Both failure paths below write the error directly into the element
	// (bright red, impossible to miss in a screenshot) instead of only
	// logging, since gm.util.Debug is disabled by default and we have no
	// confirmed way to see console output on real hardware - confirmed twice
	// now (eula-gp.html's missing `scroll` binding, debug-gp.html going
	// blank) that a silent failure here is otherwise undiagnosable without
	// another round-trip to get a screenshot and guess.
	function showError(el, message) {
		var div = document.createElement('div');
		div.style.cssText = 'position:absolute;top:0;left:0;z-index:99999;background:#fff;color:#c00;font-size:16px;padding:4px;white-space:pre-wrap;';
		div.textContent = message;
		el.appendChild(div);
	}

	function bindEl(el, viewPath) {
		if (!el) return;
		pending++;
		if (viewPath) {
			$.get(viewPath, function (html) {
				el.innerHTML = html;
				el.classList.remove('unloaded');
				try {
					ko.applyBindings(entry.vm, el);
				} catch (e) {
					showError(el, 'gm.Main #' + id + ' ko.applyBindings threw:\n' + (e && e.message ? e.message : e));
				}
				gm.util.Localization.apply(el);
				bindOnce();
			}).fail(function (xhr) {
				el.classList.remove('unloaded');
				showError(el, 'gm.Main #' + id + ' failed to load ' + viewPath + ': HTTP ' + xhr.status);
				bindOnce();
			});
		} else {
			// loading-view: markup already present, just bind+localize in place.
			try {
				ko.applyBindings(entry.vm, el);
			} catch (e) {
				showError(el, 'gm.Main #' + id + ' ko.applyBindings threw:\n' + (e && e.message ? e.message : e));
			}
			gm.util.Localization.apply(el);
			bindOnce();
		}
	}
	bindEl(entry.tvEl, entry.tvViewPath);
	bindEl(entry.gpEl, entry.gpViewPath);
};

// Sets both the Knockout observable AND the element's own style.display
// directly. Confirmed live (2026-11-25): on real hardware, Title's hex-map
// background stayed visible underneath EULA's own (correctly isolated,
// confirmed via a GamePad-only capture) content, even though
// views.tv.visible should have been false the whole time - the `visible`
// binding's reactivity isn't reliably taking effect in this old
// WebKit/Knockout 2.3.0 combination for reasons not yet pinned down. This is
// a belt-and-suspenders fix that doesn't depend on that reactivity working:
// the observable still gets set (so any binding that DOES react stays
// consistent), but the element's display is also forced directly.
function setViewVisible(entry, display, visible) {
	if (entry.vm && entry.vm.views && entry.vm.views[display]) {
		entry.vm.views[display].visible(visible);
	}
	var el = entry[display + 'El'];
	if (el) {
		el.style.display = visible ? '' : 'none';
	}
}

// Full-screen navigation on a single display: hides every other non-overlay
// real view on that display, shows the target (no-op with a log if the
// target is still a stub).
gm.Main.prototype.replaceView = function (id, display) {
	var target = this.registry[id];
	if (!target || target.isStub) {
		gm.util.Debug.log('gm.Main.replaceView(' + id + ', ' + display + '): not implemented yet');
		return;
	}
	for (var otherId in this.registry) {
		var entry = this.registry[otherId];
		if (entry.isStub || entry.overlay || otherId === id) continue;
		setViewVisible(entry, display, false);
	}
	setViewVisible(target, display, true);
};

// Shows a view as an overlay (stacks on top, doesn't hide the current main
// view) on one display.
gm.Main.prototype.showOverlay = function (id, display) {
	var target = this.registry[id];
	if (!target || target.isStub) {
		gm.util.Debug.log('gm.Main.showOverlay(' + id + ', ' + display + '): not implemented yet');
		return;
	}
	setViewVisible(target, display, true);
};

// Convenience used at boot: show a main view on both screens at once.
gm.Main.prototype.showMainView = function (id) {
	this.replaceView(id, 'tv');
	this.replaceView(id, 'gp');
};

gm.Main.prototype._hideLoadingView = function () {
	var entry = this.registry['loading-view'];
	if (!entry) return;
	if (entry.tvEl) entry.tvEl.style.display = 'none';
	if (entry.gpEl) entry.gpEl.style.display = 'none';
};
