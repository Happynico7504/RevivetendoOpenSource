/* gm/views/CommonViewModelTV.js - common-view has no knockout bindings at all
 * (views/common-tv.html is plain markup + localized spans), so this only exists
 * to satisfy index.html's data-view-model attribute on #common-view. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.CommonViewModelTV = function () {
	this.views = gm.util.makeViewsVisibility();
};
