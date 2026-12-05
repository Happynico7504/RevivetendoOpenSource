/* gm/util/ViewModelBase.js - shared helper for every ViewModel. Every view div in
 * index.html/index-gp.html is bound as `visible: $root.views.tv.visible` (or
 * `.gp.visible`) against ONE shared ViewModel instance per logical view (confirmed:
 * the same gm/views/TitleViewModel path backs both the TV div bound to
 * views.tv.visible and the GamePad div bound to views.gp.visible). */
window.gm = window.gm || {};

gm.util = gm.util || {};

gm.util.makeViewsVisibility = function () {
	return {
		tv: { visible: ko.observable(false) },
		gp: { visible: ko.observable(false) }
	};
};

// Placeholder ViewModel for any view we haven't implemented yet - keeps gm.Main's
// view scan from failing on a missing constructor while that screen's real logic
// is still unwritten. Never shown (its "replace"/"show" targets just won't appear).
gm._makeStubViewModel = function (name) {
	var ctor = function () {
		this.views = gm.util.makeViewsVisibility();
		gm.util.Debug.log('stub ViewModel in use for ' + name + ' - not implemented yet');
	};
	// gm.Main checks this flag to decide whether it's safe to lazy-load this
	// view's real HTML and ko.applyBindings against it - a stub ViewModel has
	// none of the properties that HTML's bindings expect, so Main leaves the
	// view untouched (still class="unloaded") instead of crashing on it.
	ctor.__isStub = true;
	return ctor;
};
