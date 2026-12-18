/* diag-shim.js - TEMPORARY debugging aid, prepended to MargeFile10.js by
 * build.sh (not part of the real recovered client). Forwards window.onerror
 * and console.log to account-proxy's /_diag/log so we can see what the real
 * client is actually doing on real hardware without any on-screen debug UI
 * (the real index.html's loadingDebugElement doesn't exist in release
 * builds). Uses raw XMLHttpRequest only - jQuery (MargeFileOSS.js) hasn't
 * loaded yet at this point in the real boot sequence. Remove this file and
 * its one line in build.sh once the real client's post-MargeFile05.js stall
 * is understood - this was never part of the original game. */
(function () {
	function post(level, message) {
		try {
			var xhr = new XMLHttpRequest();
			xhr.open('POST', 'https://whx.cdn.nintendo.net/_diag/log?level=' + level, true);
			xhr.send(String(message));
		} catch (e) {
			// nothing we can do if even this fails
		}
	}

	window.onerror = function (message, source, lineno, colno, error) {
		post('error', message + ' @ ' + source + ':' + lineno + ':' + colno +
			(error && error.stack ? '\n' + error.stack : ''));
		return false;
	};

	var realLog = window.console && window.console.log;
	window.console = window.console || {};
	window.console.log = function () {
		var parts = [];
		for (var i = 0; i < arguments.length; i++) {
			try {
				parts.push(typeof arguments[i] === 'string' ? arguments[i] : JSON.stringify(arguments[i]));
			} catch (e) {
				parts.push(String(arguments[i]));
			}
		}
		post('log', parts.join(' '));
		if (realLog) {
			try { realLog.apply(window.console, arguments); } catch (e) {}
		}
	};

	post('log', 'diag-shim.js active');

	// One-time check (2026-12-17): gm.io.SoundPlayer.init (MargeFile02.js)
	// silently no-ops forever if nwf.demo.NWSound isn't defined - "demo" is
	// not a normal NWF namespace, so this checks directly whether it's
	// actually present on real hardware instead of guessing from indirect
	// Debug.log signals (SoundPlayer.playSound logs unconditionally, before
	// its own null check, so it can't tell us this either way).
	try {
		post('error', '[diag] nwf.demo=' + (window.nwf && typeof nwf.demo) +
			' nwf.demo.NWSound=' + (window.nwf && nwf.demo && typeof nwf.demo.NWSound));
	} catch (e) {
		post('error', '[diag] nwf.demo check threw: ' + (e && e.message));
	}

	// gm.util.Debug.log/.error early-return when !gm.util.Debug.enabled - which
	// index.html's onReady() sets to false in release builds right before
	// constructing gm.Main, silencing every Debug.log/.error call inside the
	// real client from that point on (confirmed 2026-12-15: none ever reached
	// us even though boot clearly keeps running past them). gm.util.Debug.log
	// itself isn't defined until MargeFile01.js runs (after this shim, which is
	// prepended to MargeFile10.js), so poll for it and wrap it the moment it
	// exists, ahead of the original enabled-gated body - reports regardless of
	// the enabled flag either way.
	var debugPatchTimer = setInterval(function () {
		if (!window.gm || !gm.util || !gm.util.Debug || !gm.util.Debug.log || gm.util.Debug.log.__diagWrapped) {
			return;
		}
		clearInterval(debugPatchTimer);
		var origLog = gm.util.Debug.log;
		var origError = gm.util.Debug.error;
		gm.util.Debug.log = function () {
			var parts = [];
			for (var i = 0; i < arguments.length; i++) {
				try { parts.push(typeof arguments[i] === 'string' ? arguments[i] : JSON.stringify(arguments[i])); }
				catch (e) { parts.push(String(arguments[i])); }
			}
			post('log', '[Debug.log] ' + parts.join(' '));
			return origLog.apply(this, arguments);
		};
		gm.util.Debug.log.__diagWrapped = true;
		if (origError) {
			gm.util.Debug.error = function () {
				var parts = [];
				for (var i = 0; i < arguments.length; i++) {
					try { parts.push(typeof arguments[i] === 'string' ? arguments[i] : JSON.stringify(arguments[i])); }
					catch (e) { parts.push(String(arguments[i])); }
				}
				post('error', '[Debug.error] ' + parts.join(' '));
				return origError.apply(this, arguments);
			};
		}
		post('log', 'diag-shim.js: gm.util.Debug patched');
	}, 50);

	// Controls randomly stop responding (2026-12-15): window.onerror never
	// reports a useful stack for these - by the time an uncaught exception
	// unwinds out through dispatchEvent's listener-array loop and the
	// surrounding native event machinery, old WebKit has usually lost the
	// original throw site. star.events.EventDispatcher (MargeFileOSS.js) sets
	// dispatchEvent/addEventListener as per-INSTANCE closures inside its
	// constructor (not shared prototype methods - every instance gets its own
	// copies over a private _eventList var), so the only way to intercept them
	// for every instance is to wrap the constructor function itself and, after
	// it runs, wrap the instance's own addEventListener so every registered
	// listener becomes self-reporting on throw - catching the exception one
	// frame closer to the real throw site, which this WebKit keeps a real
	// .stack for even when window.onerror doesn't. Still rethrows afterward so
	// whatever recovery (reload) the app itself does on an uncaught error
	// keeps happening unchanged - this only adds visibility.
	//
	// A setInterval poll (as used for gm.util.Debug below) would race here:
	// MargeFileOSS.js's own namespace() helper creates window.star/star.events
	// as real global properties and assigns EventDispatcher onto them
	// synchronously in one script execution, and MargeFile01-05.js capture
	// `var EventDispatcher=star.events.EventDispatcher` into a local the
	// moment each of THEM loads - all well inside one 50ms tick on a fast
	// local connection. Instead, pre-create window.star/star.events ourselves,
	// right now, before any real script has run, and trap the EventDispatcher
	// property with a setter - namespace()'s
	// `if(typeof here[ns[i]]=="undefined"){here[ns[i]]={}}` check will find
	// these already defined and leave our trap in place, so the wrap happens
	// synchronously inside MargeFileOSS.js's own assignment statement, before
	// MargeFile01-05.js even begin loading.
	window.star = window.star || {};
	star.events = star.events || {};
	var realEventDispatcherCtor = null;
	Object.defineProperty(star.events, 'EventDispatcher', {
		configurable: true,
		get: function () { return realEventDispatcherCtor; },
		set: function (origCtor) {
			function wrapped() {
				origCtor.apply(this, arguments);
				var origAdd = this.addEventListener;
				var self = this;
				this.addEventListener = function (type, listener) {
					if (typeof listener === 'function' && !listener.__diagWrapped) {
						var realListener = listener;
						listener = function (e) {
							try {
								return realListener.apply(this, arguments);
							} catch (err) {
								post('error', '[dispatchEvent] ' + (self.className || '?') + ' listener for "' + (e && e.type) + '" threw: ' +
									(err && err.message) + (err && err.stack ? '\n' + err.stack : ' (no stack)'));
								// *.gamePad events (down/up/stick/gyro) are Controller's
								// raw input dispatch - confirmed real-hardware crashes here
								// (2026-12-16 diag log) are Main._onControllerDown missing
								// the `if(vm!==null)` guard its sibling handlers
								// (_onControllerStickGamePad etc.) already have, plus those
								// siblings' own guard not covering `vm===undefined` - i.e.
								// _currentViewModel is transiently unset during a screen
								// transition, and every surrounding handler's own intended
								// behavior for that case is a silent no-op. Rethrowing here
								// bought no recovery (the same throw recurred for 13+ hours
								// in the captured log) and instead just aborts whatever
								// dispatchEvent-internal loop was mid-iteration, which is
								// this bug's actual "controls stop responding" symptom - so
								// for gamepad input specifically, match the intended no-op
								// instead of propagating.
								if (!/\.gamePad$/.test((e && e.type) || '')) {
									throw err;
								}
							}
						};
						listener.__diagWrapped = true;
					}
					return origAdd.call(this, type, listener);
				};
			}
			wrapped.prototype = origCtor.prototype;
			realEventDispatcherCtor = wrapped;
			post('log', 'diag-shim.js: star.events.EventDispatcher patched');
		}
	});
})();
