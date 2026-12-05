/* gm/views/LoadingViewModel.js - loading-view has no knockout bindings at all
 * (just the logo/spinner images) and is visible by plain CSS (no `.unloaded`
 * class) until gm.Main hides it once boot finishes - see Main.js. This class
 * only exists because index.html declares data-view-model for it. */
window.gm = window.gm || {};
gm.views = gm.views || {};

gm.views.LoadingViewModel = function () {
	this.views = gm.util.makeViewsVisibility();
};
