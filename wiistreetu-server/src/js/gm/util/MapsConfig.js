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
