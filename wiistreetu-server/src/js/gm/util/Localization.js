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
