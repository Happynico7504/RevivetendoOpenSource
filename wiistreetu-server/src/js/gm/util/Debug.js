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
