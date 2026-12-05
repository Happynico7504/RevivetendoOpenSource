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
