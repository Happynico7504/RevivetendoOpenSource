/* gm/views/TitleViewModel.js - backs both title-tv.html (static, no bindings) and
 * title-gp.html (mode picker + config/help/debug buttons). Real behavior: letting
 * the player actually pick WBC/DRC/slideshow mode is deferred until Map/Street
 * View exist - for the minimal base this just tracks selection and never crashes
 * navigating into the as-yet-unimplemented Map/Setting/HelpMenu/Debug views. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.TitleViewModel = function () {
	var self = this;
	this.views = gm.util.makeViewsVisibility();

	this.selected = ko.observable(1); // title-gp.html marks index 1 (DRC) pre-selected
	this.hasNotice = ko.observable(false);
	// Enabled deliberately (2026-11-25) - this is the real shipped debug panel
	// (views/debug/debug-gp.html / DebugViewModel.js), not a placeholder; see
	// title-debug-open's `show: {id: '#debug-view', ...}` binding below.
	this.enableDebug = ko.observable(true);

	// animClass()[i] feeds `css: animClass()[i]` on each of the 3 mode items -
	// real client had a slide animation here; minimal base applies no classes.
	this.animClass = ko.computed(function () {
		return [{}, {}, {}];
	});

	this.onClickButton = function (data, event) {
		var el = event.currentTarget;
		var index = parseInt(el.getAttribute('data-index'), 10);
		if (!isNaN(index)) self.selected(index);
		gm.util.Debug.log('TitleViewModel.onClickButton index=' + index + ' (Map/Street View not implemented yet)');
	};

	this.onSlideAnimStart = function () {};
	this.onSlideAnimEnd = function () {};

	this.onClickPlayButton = function () {
		gm.util.Debug.log('TitleViewModel.onClickPlayButton (record menu not implemented yet)');
	};
};
