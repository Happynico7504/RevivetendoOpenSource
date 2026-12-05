/* js/maps-api-stub.js - served directly (not merged into a MargeFile bundle).
 * Stands in for https://maps.googleapis.com/maps/api/js?...&callback=X until a
 * real Maps API key is wired into gm.util.MapsConfig (see MapsConfig.js's doc
 * comment) - defines just enough of `google.maps` that index.html's
 * `google.maps.visualRefresh = true;` doesn't throw, then fires the callback
 * index.html passed via ?callback=, exactly like the real API would once loaded. */
(function () {
	window.google = window.google || {};
	window.google.maps = window.google.maps || {};

	// Old WebKit (this runs on the Wii U's 2011-era browser engine) may not
	// support document.currentScript, so find our own <script> tag by src
	// instead of relying on it.
	var scripts = document.getElementsByTagName('script');
	var src = '';
	for (var i = scripts.length - 1; i >= 0; i--) {
		if (scripts[i].src && scripts[i].src.indexOf('maps-api-stub.js') !== -1) {
			src = scripts[i].src;
			break;
		}
	}

	var params = {};
	var queryString = src.split('?')[1] || '';
	queryString.split('&').forEach(function (pair) {
		if (!pair) return;
		var kv = pair.split('=');
		params[decodeURIComponent(kv[0])] = decodeURIComponent(kv[1] || '');
	});

	var callbackName = params.callback;
	if (callbackName && typeof window[callbackName] === 'function') {
		window[callbackName]();
	}
})();
