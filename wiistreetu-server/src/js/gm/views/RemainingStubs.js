/* gm/views/RemainingStubs.js - every declared view that doesn't have a real
 * implementation yet. See gm._makeStubViewModel's doc comment (ViewModelBase.js)
 * and gm.Main's doc comment for why these are safe to leave unimplemented: they
 * stay class="unloaded" and are simply unreachable from Title until each one is
 * replaced with a real ViewModel here. Delete an entry below once its real file
 * defines gm.views.<Name> (or gm.views.<ns>.<Name>) itself - gm.Main always
 * resolves data-view-model through gm._resolve at construction time, so load
 * order between a real implementation and this file doesn't matter as long as
 * both have run before `new gm.Main(...)`. */
window.gm = window.gm || {};
gm.views = gm.views || {};
gm.views.route = gm.views.route || {};

gm.views.BookmarkViewModel = gm.views.BookmarkViewModel || gm._makeStubViewModel('BookmarkViewModel');
gm.views.HelpMenuViewModel = gm.views.HelpMenuViewModel || gm._makeStubViewModel('HelpMenuViewModel');
gm.views.MapViewModel = gm.views.MapViewModel || gm._makeStubViewModel('MapViewModel');
gm.views.MiiverseViewModel = gm.views.MiiverseViewModel || gm._makeStubViewModel('MiiverseViewModel');
gm.views.PauseMenuViewModel = gm.views.PauseMenuViewModel || gm._makeStubViewModel('PauseMenuViewModel');
gm.views.RecommendViewModel = gm.views.RecommendViewModel || gm._makeStubViewModel('RecommendViewModel');
gm.views.SearchViewModel = gm.views.SearchViewModel || gm._makeStubViewModel('SearchViewModel');
gm.views.SettingLanguageViewModel = gm.views.SettingLanguageViewModel || gm._makeStubViewModel('SettingLanguageViewModel');
gm.views.SettingMiiverseViewModel = gm.views.SettingMiiverseViewModel || gm._makeStubViewModel('SettingMiiverseViewModel');
gm.views.SettingViewModel = gm.views.SettingViewModel || gm._makeStubViewModel('SettingViewModel');
gm.views.SlideShowViewModel = gm.views.SlideShowViewModel || gm._makeStubViewModel('SlideShowViewModel');

gm.views.route.CameraMenuRouteViewModel = gm.views.route.CameraMenuRouteViewModel || gm._makeStubViewModel('route/CameraMenuRouteViewModel');
gm.views.route.LoadingRouteViewModel = gm.views.route.LoadingRouteViewModel || gm._makeStubViewModel('route/LoadingRouteViewModel');
gm.views.route.MapRouteViewModel = gm.views.route.MapRouteViewModel || gm._makeStubViewModel('route/MapRouteViewModel');
gm.views.route.MapSearchRouteViewModel = gm.views.route.MapSearchRouteViewModel || gm._makeStubViewModel('route/MapSearchRouteViewModel');
gm.views.route.PauseRouteMenuViewModel = gm.views.route.PauseRouteMenuViewModel || gm._makeStubViewModel('route/PauseRouteMenuViewModel');
gm.views.route.SearchRouteViewModel = gm.views.route.SearchRouteViewModel || gm._makeStubViewModel('route/SearchRouteViewModel');
gm.views.route.SvRouteTrainingViewModel = gm.views.route.SvRouteTrainingViewModel || gm._makeStubViewModel('route/SvRouteTrainingViewModel');
gm.views.route.SvRouteViewModel = gm.views.route.SvRouteViewModel || gm._makeStubViewModel('route/SvRouteViewModel');
