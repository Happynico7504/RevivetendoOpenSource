/* gm/views/SvViewModel.js - the actual Street View screen. Deferred: needs the
 * real Google Maps JS API (Street View Service) wired up via MapsConfig first,
 * plus figuring out the ext-sphereview native module's tile-loading contract.
 * Stub for now so the early bootstrap (MargeFile10) doesn't fail on a missing
 * constructor. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.SvViewModel = gm._makeStubViewModel('SvViewModel');
