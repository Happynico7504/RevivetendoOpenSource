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
