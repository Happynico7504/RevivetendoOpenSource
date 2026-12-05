/* MargeFile01.js - built by wiistreetu-server/build.sh, do not edit directly - edit src/js/... and re-run. */

/* --- gm/core/Bindings.js --- */
/* gm/core/Bindings.js - custom knockout bindingHandlers the shipped views/*.html
 * rely on, reverse-engineered from how they're used (the real implementations
 * were in the lost MargeFile*.js). Only the ones actually exercised by the
 * views wired up so far (Loading/Eula/Title/Common) are implemented - others
 * seen in other views (text2, visible2, localize, drag, pulldown,
 * searchScroll...) are intentionally left unregistered until the views that
 * need them (Map/Sv/Search/...) are implemented, since those views stay
 * class="unloaded" and never get ko.applyBindings called against them (see
 * gm.Main's __isStub check) - so Knockout never has to resolve those names yet.
 *
 * Bug found live (2026-11-25): `scroll` was missing even though eula-gp.html
 * (one of the views already wired up) uses it - Knockout throws synchronously
 * on an unregistered binding name, which aborted the REST of that
 * ko.applyBindings pass too, so the agree/disagree buttons further down the
 * same tree never got their clickEx handlers attached at all. An unregistered
 * binding doesn't just no-op; it can silently break everything after it in
 * the same bound subtree. */
window.gm = window.gm || {};

(function () {
	function unwrap(v) { return ko.utils.unwrapObservable(v); }

	// clickEx: {click: fn, button: {...}}. `button` targets a GamePad hardware
	// button (not reachable by a mouse click) - wiring that up needs NWF's
	// input API and is out of scope for the minimal base, so only `click` is
	// handled; elements that are ONLY reachable via `button` simply won't
	// trigger yet (nothing currently wired up relies on button-only trigger
	// for the views we've implemented).
	ko.bindingHandlers.clickEx = {
		init: function (element, valueAccessor, allBindings, viewModel, bindingContext) {
			var options = valueAccessor() || {};
			if (typeof options.click !== 'function') return;
			element.addEventListener('click', function (event) {
				options.click.call(viewModel, bindingContext.$data, event);
			});
		}
	};

	// visibleEx: {visible: boolOrObservable, default: 'block'} - like the stock
	// `visible` binding but lets the view choose the display value to restore
	// (views mostly use flex/inline-block layouts, not plain block).
	ko.bindingHandlers.visibleEx = {
		update: function (element, valueAccessor) {
			var options = valueAccessor() || {};
			var visible = unwrap(options.visible);
			element.style.display = visible ? (options.default || 'block') : 'none';
		}
	};

	// sound: 'decide' - plays a named UI sound effect. No sound assets were
	// recoverable (they shipped as Wii U-only .bfsar/.bars inside the title's
	// own code.bin, not fetched from the dead CDN), so this is a no-op for now.
	ko.bindingHandlers.sound = {
		init: function () {} // intentionally inert
	};

	// replace: {id: '#other-view'} - full-screen navigation: on click, hide
	// every currently-visible top-level view for this element's display
	// (tv/gp, inferred from which document the element lives in) and show
	// the target view on that same display.
	ko.bindingHandlers.replace = {
		init: function (element, valueAccessor) {
			element.addEventListener('click', function () {
				var options = valueAccessor() || {};
				if (!options.id) return;
				var display = gm.Main.displayForDocument(element.ownerDocument);
				gm.Main.getInstance().replaceView(options.id.replace(/^#/, ''), display);
			});
		}
	};

	// show: {id: '#other-view', display: 'gp'|'tv'} - shows another view as an
	// overlay (doesn't hide the current one). `display` lets a TV-side button
	// open a view on the GamePad screen (e.g. title-help-button opens
	// #help-menu-view on 'gp' from a TV-bound element).
	ko.bindingHandlers.show = {
		init: function (element, valueAccessor) {
			element.addEventListener('click', function () {
				var options = valueAccessor() || {};
				if (!options.id) return;
				var display = options.display || gm.Main.displayForDocument(element.ownerDocument);
				gm.Main.getInstance().showOverlay(options.id.replace(/^#/, ''), display);
			});
		}
	};

	// animStart / animEnd: fire the given handler on the element's CSS
	// animation start/end. Harmless no-op for elements that never get an
	// animation class applied (true for every view wired up so far).
	ko.bindingHandlers.animStart = {
		init: function (element, valueAccessor, allBindings, viewModel, bindingContext) {
			var handler = valueAccessor();
			if (typeof handler !== 'function') return;
			element.addEventListener('webkitAnimationStart', function (event) {
				handler.call(viewModel, bindingContext.$data, event);
			});
		}
	};
	ko.bindingHandlers.animEnd = {
		init: function (element, valueAccessor, allBindings, viewModel, bindingContext) {
			var handler = valueAccessor();
			if (typeof handler !== 'function') return;
			element.addEventListener('webkitAnimationEnd', function (event) {
				handler.call(viewModel, bindingContext.$data, event);
			});
		}
	};

	// scroll: {init, container, begin, move, end} - drag-scroll, used by
	// eula-gp.html's list-container (the EulaViewModel methods expect the raw
	// native event, same signature as clickEx's `(data, event)`). `container`
	// (a CSS selector string naming the inner content element) is informational
	// only here - EulaViewModel.top() already targets that element directly via
	// its own `style: {top: top()+'px'}` binding, so this handler only needs to
	// turn pointer events on the OUTER element into begin/move/end calls.
	ko.bindingHandlers.scroll = {
		init: function (element, valueAccessor, allBindings, viewModel, bindingContext) {
			var options = valueAccessor() || {};
			if (typeof options.init === 'function') options.init.call(viewModel);

			var dragging = false;
			function fire(fn, event) {
				if (typeof fn === 'function') fn.call(viewModel, bindingContext.$data, event);
			}
			element.addEventListener('mousedown', function (event) {
				dragging = true;
				fire(options.begin, event);
			});
			element.addEventListener('touchstart', function (event) {
				dragging = true;
				fire(options.begin, event);
			});
			element.addEventListener('mousemove', function (event) {
				if (!dragging) return;
				fire(options.move, event);
			});
			element.addEventListener('touchmove', function (event) {
				if (!dragging) return;
				fire(options.move, event);
			});
			element.addEventListener('mouseup', function (event) {
				if (!dragging) return;
				dragging = false;
				fire(options.end, event);
			});
			element.addEventListener('touchend', function (event) {
				if (!dragging) return;
				dragging = false;
				fire(options.end, event);
			});
		}
	};

	// text2: same as the stock `text` binding (debug-gp.html's only use of it,
	// `text2: debugDialogText`, is a plain string display like any other) -
	// the real client likely added some nuance (HTML-escaping variant,
	// localization-aware, etc.) that isn't visible from this one usage.
	ko.bindingHandlers.text2 = {
		update: function (element, valueAccessor) {
			var value = unwrap(valueAccessor());
			element.textContent = value == null ? '' : value;
		}
	};

	// hide: {id?: '#other-view'} - generic "close" button. With an id, hides
	// that one view's element directly; debug-gp.html's only use (`hide: {}`,
	// on its close icon) has none, so it falls back to hiding the nearest
	// ancestor `.view` - correct for a close button living inside the view it
	// closes. Either way this only needs to touch the DOM, not the view's own
	// visibility observable - nothing currently wired up re-shows a view this
	// binding hid, so there's no state to keep in sync yet.
	ko.bindingHandlers.hide = {
		init: function (element, valueAccessor) {
			element.addEventListener('click', function () {
				var options = valueAccessor() || {};
				var view = null;
				if (options.id) {
					var entry = gm.Main.getInstance().registry[options.id.replace(/^#/, '')];
					var display = gm.Main.displayForDocument(element.ownerDocument);
					view = entry && entry[display + 'El'];
				} else if (element.closest) {
					view = element.closest('.view');
				}
				if (view) view.style.display = 'none';
			});
		}
	};

	// append: observableOrNode - appends a DOM node (e.g. a canvas the
	// ViewModel owns) as the element's only child. Needed by map-tv.html/
	// sv-tv.html once those are implemented; included now since it's cheap
	// and self-contained.
	ko.bindingHandlers.append = {
		update: function (element, valueAccessor) {
			var node = unwrap(valueAccessor());
			element.innerHTML = '';
			if (node && node.nodeType) element.appendChild(node);
		}
	};
})();

/* --- gm/core/Main.js --- */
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

/* --- gm/views/LoadingViewModel.js --- */
/* gm/views/LoadingViewModel.js - loading-view has no knockout bindings at all
 * (just the logo/spinner images) and is visible by plain CSS (no `.unloaded`
 * class) until gm.Main hides it once boot finishes - see Main.js. This class
 * only exists because index.html declares data-view-model for it. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.LoadingViewModel = function () {
	this.views = gm.util.makeViewsVisibility();
};

/* --- gm/views/EulaViewModel.js --- */
/* gm/views/EulaViewModel.js - first-run EULA screen (views/eula-tv.html,
 * views/eula-gp.html). agree() persists acceptance locally (real Nintendo EULA
 * text is long gone with the lost client - the links just log for now) and hands
 * off to gm.Main to show Title. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.EulaViewModel = function () {
	var self = this;
	this.views = gm.util.makeViewsVisibility();

	this.top = ko.observable(0);
	this._dragStartY = 0;
	this._dragStartTop = 0;

	this.initScroll = function () {};

	this.onDragBegin = function (data, event) {
		var y = (event.touches && event.touches[0] ? event.touches[0].pageY : event.pageY) || 0;
		self._dragStartY = y;
		self._dragStartTop = self.top();
	};

	this.onDragMove = function (data, event) {
		var y = (event.touches && event.touches[0] ? event.touches[0].pageY : event.pageY) || 0;
		var next = self._dragStartTop + (y - self._dragStartY);
		if (next > 0) next = 0;
		self.top(next);
	};

	this.onDragEnd = function () {};

	this.select = function (data, event) {
		var link = event.currentTarget.getAttribute('data-link');
		gm.util.Debug.log('EulaViewModel.select: ' + link + ' (real EULA/policy text was never recovered)');
	};

	this.agree = function () {
		try { localStorage.setItem(gm.util.Config.FIRST_RUN_STORAGE_KEY, '1'); } catch (e) {}
		gm.Main.getInstance().replaceView('title-view');
	};

	this.disagree = function () {
		gm.util.Debug.log('EulaViewModel.disagree - no real quit-app path yet, staying put');
	};
};

gm.views.EulaViewModel.accepted = function () {
	try { return localStorage.getItem(gm.util.Config.FIRST_RUN_STORAGE_KEY) === '1'; } catch (e) { return false; }
};

/* --- gm/views/CommonViewModelTV.js --- */
/* gm/views/CommonViewModelTV.js - common-view has no knockout bindings at all
 * (views/common-tv.html is plain markup + localized spans), so this only exists
 * to satisfy index.html's data-view-model attribute on #common-view. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.CommonViewModelTV = function () {
	this.views = gm.util.makeViewsVisibility();
};

/* --- gm/views/RemainingStubs.js --- */
/* gm/views/RemainingStubs.js - every declared view that doesn't have a real
 * implementation yet. See gm._makeStubViewModel's doc comment (ViewModelBase.js)
 * and gm.Main's doc comment for why these are safe to leave unimplemented: they
 * stay class="unloaded" and are simply unreachable from Title until each one is
 * replaced with a real ViewModel here. Delete an entry below once its real file
 * defines gm.views.<Name> (or gm.views.<ns>.<Name>) itself - gm.Main always
 * resolves data-view-model through gm._resolve at construction time, so load
 * order between a real implementation and this file doesn't matter as long as
 * both have run before `new gm.Main(...)`. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.route = gm.views.route || {};

gm.views.BookmarkViewModel = gm.views.BookmarkViewModel || gm._makeStubViewModel('BookmarkViewModel');
gm.views.HelpMenuViewModel = gm.views.HelpMenuViewModel || gm._makeStubViewModel('HelpMenuViewModel');
gm.views.MapViewModel = gm.views.MapViewModel || gm._makeStubViewModel('MapViewModel');
gm.views.MiiverseViewModel = gm.views.MiiverseViewModel || gm._makeStubViewModel('MiiverseViewModel');
gm.views.PauseMenuViewModel = gm.views.PauseMenuViewModel || gm._makeStubViewModel('PauseMenuViewModel');
gm.views.RecommendViewModel = gm.views.RecommendViewModel || gm._makeStubViewModel('RecommendViewModel');
gm.views.SearchViewModel = gm.views.SearchViewModel || gm._makeStubViewModel('SearchViewModel');
gm.views.SettingLanguageViewModel = gm.views.SettingLanguageViewModel || gm._makeStubViewModel('SettingLanguageViewModel');
gm.views.SettingMiiverseViewModel = gm.views.SettingMiiverseViewModel || gm._makeStubViewModel('SettingMiiverseViewModel');
gm.views.SettingViewModel = gm.views.SettingViewModel || gm._makeStubViewModel('SettingViewModel');
gm.views.SlideShowViewModel = gm.views.SlideShowViewModel || gm._makeStubViewModel('SlideShowViewModel');

gm.views.route.CameraMenuRouteViewModel = gm.views.route.CameraMenuRouteViewModel || gm._makeStubViewModel('route/CameraMenuRouteViewModel');
gm.views.route.LoadingRouteViewModel = gm.views.route.LoadingRouteViewModel || gm._makeStubViewModel('route/LoadingRouteViewModel');
gm.views.route.MapRouteViewModel = gm.views.route.MapRouteViewModel || gm._makeStubViewModel('route/MapRouteViewModel');
gm.views.route.MapSearchRouteViewModel = gm.views.route.MapSearchRouteViewModel || gm._makeStubViewModel('route/MapSearchRouteViewModel');
gm.views.route.PauseRouteMenuViewModel = gm.views.route.PauseRouteMenuViewModel || gm._makeStubViewModel('route/PauseRouteMenuViewModel');
gm.views.route.SearchRouteViewModel = gm.views.route.SearchRouteViewModel || gm._makeStubViewModel('route/SearchRouteViewModel');
gm.views.route.SvRouteTrainingViewModel = gm.views.route.SvRouteTrainingViewModel || gm._makeStubViewModel('route/SvRouteTrainingViewModel');
gm.views.route.SvRouteViewModel = gm.views.route.SvRouteViewModel || gm._makeStubViewModel('route/SvRouteViewModel');
