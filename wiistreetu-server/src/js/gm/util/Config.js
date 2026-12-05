/* gm/util/Config.js - minimal revival config.
 * APP_VERSION ends in one throwaway trailing char because index.html's onReady()
 * unconditionally does APP_VERSION.slice(0, length-1) when !debugMode. */
window.gm = window.gm || {};
gm.util = gm.util || {};

gm.util.Config = {
	APP_VERSION: '1.0.0d',
	CLIENT_ID: 'deed3ebb879f9287ccc5208617c2c4b4',
	FIRST_RUN_STORAGE_KEY: 'wsu-revival-eula-accepted'
};
