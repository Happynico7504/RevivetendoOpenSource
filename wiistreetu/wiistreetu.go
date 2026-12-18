package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/singleflight"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// wiiStreetUStaticDir serves the js/ bundle that the real Wii Street U client
// fetched at runtime from https://whx.cdn.nintendo.net/ before that domain went
// NXDOMAIN - the client never shipped this JS on disc at all (confirmed via the
// EUR title dump: index.html builds `baseUrl` from this exact hardcoded path and
// loads MargeFile10.js, then MargeFileOSS.js/MargeFile01-05.js, from it). The
// bundle was thought unrecoverable (whx.cdn.nintendo.net is dead, no Wayback
// Machine captures found) until 2026-12-15, when the REAL original bytes turned
// up intact in a real console's own WebKit HTTP disk cache (saved game data from
// back when the title was actually played online) - see
// wiistreetu-server/recovered/ and its build.sh for how those were parsed out
// and are now served verbatim, replacing an earlier from-scratch
// reimplementation (kept in wiistreetu-server/src/js/gm/, no longer built or
// served, as a record of what was guessed before the real files surfaced).
// Rebuild with wiistreetu-server/build.sh after replacing anything under
// wiistreetu-server/recovered/.
const wiiStreetUStaticDir = "/nico-pretendo-bridge/wiistreetu-server/static"

// offlineStreetViewDir holds panoid/zoom/x/y.jpg tiles for panoramas Google
// no longer serves at all (confirmed 2026-12-18: a live metadata lookup for
// CWskcsTEZBNXaD8gG-zATA, the Great Barrier Reef recommend spot, doesn't
// just fail - it never responds, hanging well past bridgeHTTPClient's 6s
// timeout for reasons not fully understood, serving neither real content
// nor a prompt error tile). See offlineStreetViewPanos's doc comment.
const offlineStreetViewDir = "/nico-pretendo-bridge/wiistreetu-server/recovered/offline-streetview"

// offlineStreetViewPanos is a small, curated set of panoramas known ahead of
// time to have no live Google coverage at all - resolveStreetViewLegacyPanoInfo
// and nativeStreetViewTileOrSupertile check this FIRST and skip the live
// network attempt entirely for a listed panoid, both to avoid the hang
// above and because a live retry would never succeed anyway. Imagery
// pulled from the WiiStreetU-Revival project's offline-reef bundle
// (https://github.com/Clone-34242342/WiiStreetU-Revival), with permission
// from the repo owner to pull and store locally - see
// offlineStreetViewDir/ATTRIBUTION.md for the original imagery credit.
var offlineStreetViewPanos = map[string]*streetViewLegacyPanoInfo{
	"CWskcsTEZBNXaD8gG-zATA": {
		PanoID:         "CWskcsTEZBNXaD8gG-zATA",
		ZoomLevels:     4,
		ImageWidth:     4096,
		ImageHeight:    2048,
		TileWidth:      512,
		TileHeight:     512,
		Zoom0Width:     512,
		Zoom0Height:    256,
		Lat:            -23.442896,
		Lng:            151.906584,
		ImageDate:      "2012-05",
		PanoYawDeg:     282,
		TiltYawDeg:     0,
		TiltPitchDeg:   0,
		HasOrientation: true,
		Copyright:      "(c) Underwater Earth / XL Catlin Seaview Survey / Christophe Bailhache",
	},
}

// offlineStreetViewTile reads a cached tile straight off disk for a panoid
// listed in offlineStreetViewPanos - panoID is only ever a map key already
// validated against that fixed set by the caller, never attacker-controlled
// path input.
func offlineStreetViewTile(panoID string, zoom, x, y int) ([]byte, bool) {
	path := fmt.Sprintf("%s/%s/%d/%d/%d.jpg", offlineStreetViewDir, panoID, zoom, x, y)
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return body, true
}

// offlineStreetViewPreview is offlineStreetViewTile's counterpart for a cbk
// output=thumbnail request - a flat 2D preview icon, not a sphere tile, so
// it reads preview.jpg (the WiiStreetU-Revival bundle's own flat preview
// image for this scene) instead of the zoom/x/y tile grid.
func offlineStreetViewPreview(panoID string) ([]byte, bool) {
	path := fmt.Sprintf("%s/%s/preview.jpg", offlineStreetViewDir, panoID)
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return body, true
}

// handleWiiStreetU answers every request to whx.cdn.nintendo.net (redirected to
// us via DNS the same way discovery.olv.nintendo.net/api.olv.nintendo.net are -
// see is3DSSensitiveHost's doc comment on that general pattern). Minimal base:
// only the exact js/ paths the EUR client's bootstrap hardcodes are implemented;
// anything else 404s and gets logged so an unexpected real-hardware request can
// be picked up and implemented next.
func handleWiiStreetU(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/_diag/log" {
		handleWiiStreetUDiagLog(w, r)
		return
	}

	cleanPath := filepath.Clean("/" + r.URL.Path)
	fsPath := filepath.Join(wiiStreetUStaticDir, cleanPath)
	if !strings.HasPrefix(fsPath, wiiStreetUStaticDir+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}

	if strings.HasSuffix(cleanPath, "/js/gm/resource/data.json") {
		log.Printf("whx CDN (Wii Street U): %s %s from %s -> %s (filtered)", r.Method, r.URL.Path, realIP(r), fsPath)
		handleWiiStreetURecommendData(w, r, fsPath)
		return
	}

	if strings.HasSuffix(cleanPath, ".js") {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	}

	log.Printf("whx CDN (Wii Street U): %s %s from %s -> %s", r.Method, r.URL.Path, realIP(r), fsPath)
	http.ServeFile(w, r, fsPath)
}

// handleWiiStreetURecommendData serves data.json - the real captured
// "recommend spot" list Main._initRecommendData loads (see
// gm.data.RecommendData in MargeFile01.js) - with its spot/hidden_spot
// arrays filtered down to entries whose panoidsv still resolves to real
// Street View content.
//
// These are genuine panoids captured from the original service years ago
// (see wiiStreetUStaticDir's doc comment on how the whole bundle survived);
// a good number no longer exist on Google's live backend. The client's own
// defense in _cacheNextRandomSpot (MargeFile10.js) only skips a truly EMPTY
// panoidsv - every one of these 122 entries has a real-looking (but
// sometimes dead) string, so without server-side filtering the "random
// walk"/auto-spawn feature regularly lands players somewhere with no real
// imagery at all, confirmed 2026-12-16.
func handleWiiStreetURecommendData(w http.ResponseWriter, r *http.Request, fsPath string) {
	raw, err := os.ReadFile(fsPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		log.Printf("whx CDN: data.json parse failed: %v, serving unfiltered", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write(raw)
		return
	}
	for _, key := range []string{"spot", "hidden_spot"} {
		msg, ok := data[key]
		if !ok {
			continue
		}
		filtered, err := filterStreetViewSpots(msg)
		if err != nil {
			log.Printf("whx CDN: data.json %q filter failed: %v, keeping unfiltered", key, err)
			continue
		}
		data[key] = filtered
	}
	// lab_kun/nazo_obj are the "Mysterious Traveler"/hidden-object data (see
	// gm.data.RecommendData.getStarData in MargeFile03.js and the "star" hint
	// rendering in MargeFile10.js) - they key their panoid under "panoid"
	// rather than spot/hidden_spot's "panoidsv", but the same dead-panoid
	// problem applies equally.
	for _, key := range []string{"lab_kun", "nazo_obj"} {
		msg, ok := data[key]
		if !ok {
			continue
		}
		filtered, err := filterStreetViewSpotsByField(msg, "panoid")
		if err != nil {
			log.Printf("whx CDN: data.json %q filter failed: %v, keeping unfiltered", key, err)
			continue
		}
		data[key] = filtered
	}
	out, err := json.Marshal(data)
	if err != nil {
		log.Printf("whx CDN: data.json re-marshal failed: %v, serving unfiltered", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write(raw)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(out)
}

// filterStreetViewSpots keeps only the entries of a spot/hidden_spot array
// whose "panoidsv" field still resolves to real Street View content,
// probing candidates concurrently (bounded) since a cold cache means
// checking around a hundred panoids against Google's real backend - each
// individual lookup is itself cached (see streetViewPanoIDIsReal), so only
// the very first request after a deploy pays this cost.
func filterStreetViewSpots(raw json.RawMessage) (json.RawMessage, error) {
	return filterStreetViewSpotsByField(raw, "panoidsv")
}

// filterStreetViewSpotsByField is filterStreetViewSpots generalized over the
// field name an entry's panoid is stored under - see handleWiiStreetURecommendData's
// lab_kun/nazo_obj loop for why this is needed.
func filterStreetViewSpotsByField(raw json.RawMessage, panoIDField string) (json.RawMessage, error) {
	var spots []map[string]interface{}
	if err := json.Unmarshal(raw, &spots); err != nil {
		return nil, err
	}

	keep := make([]bool, len(spots))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, spot := range spots {
		panoID, _ := spot[panoIDField].(string)
		if panoID == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, panoID string) {
			defer wg.Done()
			defer func() { <-sem }()
			keep[i] = streetViewPanoIDIsReal(panoID)
		}(i, panoID)
	}
	wg.Wait()

	out := []map[string]interface{}{}
	for i, spot := range spots {
		if keep[i] {
			out = append(out, spot)
		}
	}
	return json.Marshal(out)
}

// streetViewPanoIDValidTTL is long since real Street View coverage for a
// given panoid essentially never flips from valid back to invalid (or vice
// versa) on human timescales - this is a coarse "does this still exist at
// all" check, not something that needs to track Google's own imagery
// refresh cadence.
const streetViewPanoIDValidTTL = 28 * 24 * time.Hour

// streetViewLookupSem bounds the number of concurrent live Google lookups
// across ALL callers process-wide (filterStreetViewSpotsByField and
// filterValidStreetViewLinks each only bound themselves to 8 per call, but
// several overlapping requests - e.g. multiple players hitting data.json
// right after a deploy, when every panoid is a cold-cache miss - can still
// stack those up into far more simultaneous outbound connections than
// intended. Confirmed 2026-12-18: this is what let a burst of cold-cache
// lookups exhaust the kernel's conntrack table and bog down the whole box,
// not just account-proxy.
var streetViewLookupSem = make(chan struct{}, 20)

// streetViewLookupGroup coalesces concurrent/recursive validations of the
// SAME panoID into a single actual lookup. Street View's neighbor graph is
// naturally cyclic (A's neighbor list includes B, B's includes A, ...), and
// parseStreetViewLegacyPanoInfo recurses back into streetViewPanoIDIsReal
// (via filterValidStreetViewLinks) to validate each neighbor. Without this,
// many concurrent callers racing to validate the same not-yet-cached panoID
// each re-triggered their own full lookup+recurse, and since the Redis
// cache.Set only lands after a lookup finishes, the race window stayed open
// long enough for this to blow up combinatorially - confirmed 2026-12-18 via
// a counter: over 400,000 duplicate validations for a single 8-pano batch,
// still climbing after 60s. (The global semaphore made this worse, not
// better: by serializing live lookups 20-at-a-time, it widened that race
// window, which is why the symptom only appeared once the semaphore was
// added.) singleflight.Do ensures each distinct panoID is actually validated
// at most once at a time, with every other caller for that same ID just
// waiting on and reusing that one result.
var streetViewLookupGroup singleflight.Group

// streetViewPanoIDIsReal reports whether panoID still resolves to real
// Street View content, caching the result (including a negative one -
// unlike bridgeUpstreamCachedWithHeaders, which only caches on success) so
// a dead panoid from the captured spot list isn't re-probed against Google
// on every single data.json request.
func streetViewPanoIDIsReal(panoID string) bool {
	if _, ok := offlineStreetViewPanos[panoID]; ok {
		return true
	}
	ctx := context.Background()
	cacheKey := "wiistreetu:panovalid:" + panoID
	if cached, err := runtimeCacheClient.Get(ctx, cacheKey).Result(); err == nil {
		return cached == "1"
	}

	v, _, _ := streetViewLookupGroup.Do(cacheKey, func() (interface{}, error) {
		// Only the network round-trip itself is gated by the semaphore - not
		// the parse step below, since parseStreetViewLegacyPanoInfo recurses
		// back into this same function for neighboring pano links, and that
		// recursive call needs its own slot from this same pool. Holding our
		// slot across the parse/recurse step let outer callers pile up
		// waiting on children that could never get a slot because none were
		// free - a real deadlock, not just slowness.
		streetViewLookupSem <- struct{}{}
		body, lookupErr := streetViewLegacyMetadataLookupByID(panoID)
		<-streetViewLookupSem

		valid := false
		if lookupErr == nil {
			if _, err := parseStreetViewLegacyPanoInfo(body, false); err == nil {
				valid = true
			}
		}

		val := "0"
		if valid {
			val = "1"
		}
		if err := runtimeCacheClient.Set(ctx, cacheKey, val, streetViewPanoIDValidTTL).Err(); err != nil {
			log.Printf("streetview panoid validity cache: failed to store %s: %v", cacheKey, err)
		}
		return valid, nil
	})
	return v.(bool)
}

// callbackNameRe matches a Google Maps JS API callback parameter - the real
// client builds it itself (never user input in the normal sense), but it's
// still interpolated verbatim into a JS response below, so it's validated
// against the character set a JS identifier can actually have before use.
var callbackNameRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]*$`)

// mapsAPIStubBody defines just enough of the real google.maps v3 surface that
// the real recovered client (MargeFile01-05.js) doesn't throw while walking
// through its own map/overlay/geocoding setup - enumerated by grepping every
// google.maps.* identifier and method call those files actually reference
// (confirmed live 2026-12-15: `new google.maps.OverlayView()` throwing
// "'undefined' is not a constructor" aborted MargeFile02.js mid-script,
// which in turn left gm.util.Feeling - assigned later in that same file -
// undefined, surfacing as an unrelated-looking "Feeling がロードされていません"
// error much later in gm.Main's startup). Every constructor shares one set of
// no-op methods; nothing here renders an actual map or does real geocoding -
// see feedback_no_nintendo_prod_dependency. If a future retry logs another
// "X is not a function"/"not a constructor", that identifier is missing from
// here and needs adding, not guessed at.
const mapsAPIStubBody = `
window.google=window.google||{};
window.google.maps=window.google.maps||{};
(function(maps){
	function logged(name, fn){
		return function(){
			try{ if(window.console&&window.console.log){ window.console.log('mapsstub: '+name); } }catch(e0){}
			return fn.apply(this, arguments);
		};
	}
	function withDefaults(proto, name){
		var d={
			// addListener/trigger etc. are a real pub/sub (not a no-op) -
			// every google.maps object inherits these from MVCObject in the
			// real API, and the recovered client relies on them actually
			// firing: e.g. MapModel.addListener('zoom_changed', ...) is how
			// MapViewModelBase._currentZoomLevel stays in sync so pressing
			// +/- repeatedly keeps moving it, see
			// feedback_maps_event_system_was_inert (2026-12-16) for the bug
			// this fixed (zoom controls looked dead after the first press).
			addListener:function(eventName, handler){
				this.__listeners=this.__listeners||{};
				this.__listeners[eventName]=this.__listeners[eventName]||[];
				var entry={fn:handler};
				this.__listeners[eventName].push(entry);
				var list=this.__listeners[eventName];
				return {remove:function(){
					var idx=list.indexOf(entry);
					if(idx>=0){ list.splice(idx,1); }
				}};
			},
			addListenerOnce:function(eventName, handler){
				var self=this;
				var listener=self.addListener(eventName, function(){
					listener.remove();
					handler.apply(this, arguments);
				});
				return listener;
			},
			removeListener:function(listener){ if(listener&&listener.remove){ listener.remove(); } },
			clearListeners:function(eventName){
				if(this.__listeners){ this.__listeners[eventName]=[]; }
			},
			clearInstanceListeners:function(){ this.__listeners={}; },
			trigger:function(eventName){
				var args=Array.prototype.slice.call(arguments,1);
				var list=this.__listeners && this.__listeners[eventName];
				if(!list){ return; }
				list=list.slice();
				for(var i=0;i<list.length;i++){
					try{ list[i].fn.apply(this, args); }catch(e){}
				}
			},
			get:function(){return undefined;},
			set:function(){},
			setOptions:function(){},
			setMap:function(){},
			getMap:function(){return null;},
			setVisible:function(){},
			getVisible:function(){return true;},
			setPosition:function(){},
			getPosition:function(){return new maps.LatLng(0,0);},
			setCenter:function(){},
			getCenter:function(){return new maps.LatLng(0,0);},
			panBy:function(){},
			panTo:function(){},
			panToBounds:function(){},
			setZoom:function(){},
			getZoom:function(){return 0;},
			setHeading:function(){},
			getHeading:function(){return 0;},
			setTilt:function(){},
			getTilt:function(){return 0;},
			setMapTypeId:function(){},
			getMapTypeId:function(){return 'roadmap';},
			getType:function(){return 'roadmap';},
			setBounds:function(){},
			getBounds:function(){return new maps.LatLngBounds();},
			contains:function(){return false;},
			equals:function(){return false;},
			extend:function(){return this;},
			union:function(){return this;},
			draw:function(){},
			onAdd:function(){},
			onRemove:function(){},
			getPanes:function(){return {overlayLayer:{},overlayMouseTarget:document.createElement('div'),overlayImage:{},floatPane:{},mapPane:{},markerLayer:{}};},
			getProjection:function(){return {
				fromLatLngToDivPixel:function(){return new maps.Point(0,0);},
				fromDivPixelToLatLng:function(){return new maps.LatLng(0,0);}
			};},
			toString:function(){return '[object WiiStreetUMapsStub]';},
			toUrlValue:function(){return '0,0';}
		};
		for(var k in d){ if(!(k in proto)) proto[k]=d[k]; }
		for(var k2 in proto){ if(typeof proto[k2]==='function'){ proto[k2]=logged((name||'?')+'.'+k2, proto[k2]); } }
		return proto;
	}
	function cls(name, proto, init){
		var C=function(){
			try{ if(window.console&&window.console.log){ window.console.log('mapsstub: new '+name); } }catch(e0){}
			if(init) init.apply(this, arguments);
		};
		C.prototype=withDefaults(proto||{}, name);
		return C;
	}

	maps.LatLng=cls('LatLng', {
		lat:function(){return this._lat;},
		lng:function(){return this._lng;},
		toUrlValue:function(){return this._lat+','+this._lng;}
	}, function(lat,lng){ this._lat=lat; this._lng=lng; });
	maps.LatLngBounds=cls('LatLngBounds', {
		getNorthEast:function(){return this._ne;},
		getSouthWest:function(){return this._sw;},
		union:function(other){
			if(!other){ return this; }
			var ne=other.getNorthEast(), sw=other.getSouthWest();
			this._ne=new maps.LatLng(Math.max(this._ne.lat(),ne.lat()), Math.max(this._ne.lng(),ne.lng()));
			this._sw=new maps.LatLng(Math.min(this._sw.lat(),sw.lat()), Math.min(this._sw.lng(),sw.lng()));
			return this;
		}
	}, function(sw,ne){
		this._sw=sw||new maps.LatLng(0,0);
		this._ne=ne||new maps.LatLng(0,0);
	});
	maps.Point=cls('Point', {}, function(x,y){ this.x=x; this.y=y; });
	// controlsArray backs map.controls[ControlPosition.X] - the real API's
	// per-position MVCArray. Pushing an element into it doesn't just record
	// it: the real Maps API physically reparents that DOM node into its own
	// on-top control layer, positioned over the map. The recovered client
	// relies on exactly this for MapDragLayer's drag-capture surface (see
	// MapModel._init in MargeFile04.js: map.controls[ControlPosition.
	// TOP_LEFT].push(dragLayer.getElement())) - without the reparent, that
	// element stays wherever it was in the page, never actually overlapping
	// the visible map, so it never receives the mousedown/mousemove/mouseup
	// the drag layer listens for and map panning silently does nothing (see
	// feedback_maps_controls_array_was_inert, 2026-12-16).
	//
	// Every position is treated the same here (full-cover, on top of the
	// background image) rather than modeling each of the 12 real corner/edge
	// anchors - the client only ever pushes into TOP_LEFT (the drag surface),
	// so exact positional fidelity for the others isn't needed, just that a
	// pushed element ends up visible and clickable over the map.
	function controlsArray(map){
		var arr=[];
		arr.push=function(el){
			Array.prototype.push.call(arr, el);
			if(el&&el.style){
				if(!el.style.position||el.style.position==='static'){ el.style.position='absolute'; }
				if(!el.style.top){ el.style.top='0'; }
				if(!el.style.left){ el.style.left='0'; }
				if(!el.style.width){ el.style.width='100%'; }
				if(!el.style.height){ el.style.height='100%'; }
				if(!el.style.zIndex){ el.style.zIndex='1000'; }
			}
			if(!map._div.style.position){ map._div.style.position='relative'; }
			map._div.appendChild(el);
			return arr.length;
		};
		arr.removeAt=function(i){
			var el=arr[i];
			if(el&&el.parentNode){ el.parentNode.removeChild(el); }
			return Array.prototype.splice.call(arr, i, 1)[0];
		};
		arr.getAt=function(i){ return arr[i]; };
		arr.getLength=function(){ return arr.length; };
		arr.clear=function(){ while(arr.length){ arr.removeAt(0); } };
		return arr;
	}
	//
	// The real google.maps.Map does its own internal tile rendering - nothing
	// this stub could feasibly reimplement. Instead, like the Street View
	// tiles, it fakes the visible result with a real image: an <img> filling
	// the map's div, refreshed from account-proxy's own /maps/api/staticmap
	// bridge (same real Static Maps API already used for Street View's bridge,
	// see bridgeUpstreamCached) every time center/zoom/mapTypeId changes.
	// panBy needs to turn a pixel offset into a new center - standard Web
	// Mercator "world coordinate" math (256px base tile, doubling per zoom
	// level), the same convention the real Maps API itself documents.
	var TILE_SIZE=256;
	function lngToWorldX(lng){ return 128+lng*(256/360); }
	function xToLng(x,zoom){ var worldX=x/Math.pow(2,zoom); return (worldX-128)*(360/256); }
	function latToWorldY(lat){
		var siny=Math.sin(lat*Math.PI/180);
		siny=Math.min(Math.max(siny,-0.9999),0.9999);
		return 128-0.5*Math.log((1+siny)/(1-siny))*(128/Math.PI);
	}
	function yToLat(y,zoom){
		var worldY=y/Math.pow(2,zoom);
		return (2*Math.atan(Math.exp((128-worldY)*Math.PI/128))-Math.PI/2)*180/Math.PI;
	}
	maps.Map=cls('Map', {
		getDiv:function(){return this._div;},
		setCenter:function(latLng){ this._center=latLng; this._refreshBackground(); this.trigger('center_changed'); this._scheduleIdle(); },
		getCenter:function(){ return this._center; },
		setZoom:function(zoom){ this._zoom=zoom; this._refreshBackground(); this.trigger('zoom_changed'); this._scheduleIdle(); },
		getZoom:function(){ return this._zoom; },
		setMapTypeId:function(id){ this._mapTypeId=id; this._refreshBackground(); this.trigger('maptypeid_changed'); },
		getMapTypeId:function(){ return this._mapTypeId; },
		panBy:function(dx,dy){
			var zoom=this._zoom||2;
			var wx=lngToWorldX(this._center._lng)*Math.pow(2,zoom)+dx;
			var wy=latToWorldY(this._center._lat)*Math.pow(2,zoom)+dy;
			this._center=new maps.LatLng(yToLat(wy,zoom), xToLng(wx,zoom));
			this._refreshBackground();
			this.trigger('center_changed');
			this._scheduleIdle();
		},
		// _scheduleIdle fires 'idle' a short debounce after the last
		// state change - the real API fires it once the map settles, and
		// MapViewModelBase._onMapIdle (loadPlaceData et al) only runs off
		// this event, same as zoom_changed/center_changed above.
		_scheduleIdle:function(){
			var self=this;
			if(this.__idleTimer){ clearTimeout(this.__idleTimer); }
			this.__idleTimer=setTimeout(function(){ self.trigger('idle'); }, 200);
		},
		// _refreshBackground used to fire a brand new whole-viewport
		// /maps/api/staticmap image load on every single call - fine for
		// setZoom/setMapTypeId (one call per press), but panBy/setCenter
		// fire dozens of times per drag gesture (confirmed live
		// 2026-12-17: 93 panBy + 169 setCenter calls in one panning
		// session), so continuous dragging queued a new full-size PNG
		// fetch per pixel of movement - and that fetch had to redraw the
		// ENTIRE visible area from scratch every time, even though most of
		// it was already on screen a moment ago. That's what made panning
		// feel slow, not just the throttle's own 150ms window.
		//
		// Replaced with a real tile grid (TILE_SIZE px squares, the same
		// Web Mercator world-pixel convention panBy already uses, just
		// tile-aligned): each tile is its own small /maps/api/staticmap
		// request, cached forever in this._tiles keyed by tx/ty/zoom/
		// mapType. Panning only ever has to fetch the handful of NEW tiles
		// newly exposed at an edge - every tile already on screen just
		// gets its CSS position updated (instant, no network) rather than
		// the whole view being re-requested. _repositionTiles does that
		// part synchronously on every call (not throttled - it's cheap);
		// only _doRefreshBackground's actual tile add/remove is throttled,
		// same ~150ms coalescing as before.
		_refreshBackground:function(){
			this._repositionTiles();
			var self=this;
			if(this.__bgRefreshTimer){ return; }
			var minInterval=150;
			var elapsed=Date.now()-(this.__lastBgRefresh||0);
			var delay=elapsed>=minInterval?0:(minInterval-elapsed);
			this.__bgRefreshTimer=setTimeout(function(){
				self.__bgRefreshTimer=null;
				self.__lastBgRefresh=Date.now();
				self._doRefreshBackground();
			}, delay);
		},
		_tileLayout:function(){
			// this._div can go away (set to null/removed from the DOM by
			// ViewManager._clear) while this Map instance is still alive -
			// confirmed live 2026-12-18: returnToTitle tears the view down,
			// then Main._restoreResumeData still calls setCenter on the same
			// stale Map while restoring the initial spot, which used to
			// dereference a gone div and crash the whole page (TypeError:
			// 'null' is not an object). w/h just fall back to the same
			// defaults _doRefreshBackground always used when the div hadn't
			// been measured yet.
			var w=(this._div&&this._div.offsetWidth)||480, h=(this._div&&this._div.offsetHeight)||270;
			var zoom=this._zoom||2;
			var lat=(this._center&&this._center._lat)||0, lng=(this._center&&this._center._lng)||0;
			var scale=Math.pow(2,zoom);
			var centerWx=lngToWorldX(lng)*scale, centerWy=latToWorldY(lat)*scale;
			return {w:w,h:h,zoom:zoom,mapType:this._mapTypeId||'roadmap',left:centerWx-w/2,top:centerWy-h/2};
		},
		// Repositions every currently-loaded tile that still matches the
		// current zoom/mapType - pure CSS, no network, safe to call on
		// every single panBy. Tiles for a stale zoom/mapType are left
		// alone here (still visible until _doRefreshBackground's throttled
		// pass swaps them for the new set, which reads better than a blank
		// gap mid-zoom).
		_repositionTiles:function(){
			if(!this._tiles){ return; }
			var layout=this._tileLayout();
			for(var key in this._tiles){
				var t=this._tiles[key];
				// A freshly-reserved slot (_doRefreshBackground sets
				// img:null before its queued fetch actually creates the
				// <img>) has nothing to position yet - confirmed live
				// 2026-12-18: this ran during the very first
				// _repositionTiles call right after entering the map
				// view, while every tile was still just a null
				// placeholder, and crashed on t.img.style.
				if(!t.img || t.zoom!==layout.zoom || t.mapType!==layout.mapType){ continue; }
				t.img.style.left=Math.round(t.tx*TILE_SIZE-layout.left)+'px';
				t.img.style.top=Math.round(t.ty*TILE_SIZE-layout.top)+'px';
			}
		},
		// The game keeps persistent Street View Map instances alive and
		// continuously re-centers them even while off-screen (confirmed
		// live 2026-12-18 via the real game script -
		// Main._saveInitialSpot iterates _self._maps unconditionally) -
		// this is normal, by-design prerendering, not a bug. The title
		// screen's own "map visible behind the UI" symptom was this
		// off-screen Map's tiles overflowing past its own (off-screen)
		// div bounds and spilling back into the visible viewport, not
		// the Map itself being wrongly shown - overflow:hidden below
		// (added for a different, related report: tiles painting over
		// in-view UI buttons) already clips that overhang to the div's
		// own bounds, off-screen or not, which independently fixes this
		// too. An earlier attempt at detecting "is this view actually
		// foreground" via document.elementFromPoint also broke the real,
		// actually-foreground GamePad map (TV and GamePad are two
		// separate Document objects here - confirmed via
		// gm.Main=function(tvDoc,gpDoc,...) - so the bare global
		// document object was always the wrong one for whichever screen
		// wasn't currently "the main" document), so that whole check is
		// removed rather than patched further.
		_doRefreshBackground:function(){
			if(!this._div){ return; }
			// The Map constructor schedules a _refreshBackground
			// unconditionally as soon as it's created, which can be well
			// before its view is ever shown (confirmed live 2026-12-18:
			// map tiles loading in the background while still on the
			// title screen, long before Street View/the map view opens).
			// A hidden view's div has no rendered size - skip loading
			// until it's actually laid out; _onShow's own setCenter call
			// (seen in the diag log every time a map view really opens)
			// retries this naturally once it is.
			if(!this._div.offsetWidth || !this._div.offsetHeight){ return; }
			if(!this._div.style.position){ this._div.style.position='relative'; }
			// The single whole-image background was always sized to
			// exactly 100% of the div, so it could never spill outside
			// it. The tile grid's one-tile margin beyond the visible
			// edge (below) is deliberately larger than the div's own
			// bounds - without clipping, that overhang paints straight
			// over whatever UI sits right at the screen's edges (zoom
			// controls, close/search buttons) - confirmed live
			// 2026-12-18. The single-image path never needed this.
			if(!this._div.style.overflow){ this._div.style.overflow='hidden'; }
			if(!this._tiles){ this._tiles={}; }
			var layout=this._tileLayout();
			// One extra ring of tiles beyond the visible edge so a small
			// pan never immediately exposes a blank gap while its tile is
			// still loading.
			var margin=1;
			var txMin=Math.floor(layout.left/TILE_SIZE)-margin, txMax=Math.floor((layout.left+layout.w)/TILE_SIZE)+margin;
			var tyMin=Math.floor(layout.top/TILE_SIZE)-margin, tyMax=Math.floor((layout.top+layout.h)/TILE_SIZE)+margin;
			var needed={};
			var self=this;
			// Requested by a Discord user: load outward from the center of
			// the screen in rings instead of raster order (top-left to
			// bottom-right) - the tile nearest the player's actual position
			// (always screen-center, see MapModel's recenter-on-location
			// logic) shows up first instead of last. The queue itself
			// (_enqueueTileLoad/_drainTileQueue) is still a plain FIFO, so
			// this is purely about the ORDER tiles get pushed into it.
			var centerWx=layout.left+layout.w/2, centerWy=layout.top+layout.h/2;
			var toLoad=[];
			for(var tx=txMin; tx<=txMax; tx++){
				for(var ty=tyMin; ty<=tyMax; ty++){
					var key=tx+'_'+ty+'_'+layout.zoom+'_'+layout.mapType;
					needed[key]=true;
					if(this._tiles[key]){ continue; }
					var tileMidX=(tx+0.5)*TILE_SIZE, tileMidY=(ty+0.5)*TILE_SIZE;
					var dx=tileMidX-centerWx, dy=tileMidY-centerWy;
					toLoad.push({tx:tx, ty:ty, key:key, dist:dx*dx+dy*dy});
					// Reserve the slot immediately (not once the queued
					// fetch actually fires) so a second
					// _doRefreshBackground pass before this tile loads
					// doesn't enqueue the same tile twice.
					this._tiles[key]={img:null, tx:tx, ty:ty, zoom:layout.zoom, mapType:layout.mapType};
				}
			}
			toLoad.sort(function(a,b){ return a.dist-b.dist; });
			for(var i=0;i<toLoad.length;i++){
				self._enqueueTileLoad(toLoad[i].key, toLoad[i].tx, toLoad[i].ty, layout.zoom, layout.mapType);
			}
			for(var k in this._tiles){
				if(needed[k]){ continue; }
				var old=this._tiles[k];
				if(old.img&&old.img.parentNode){ old.img.parentNode.removeChild(old.img); }
				delete this._tiles[k];
			}
			this._repositionTiles();
		},
		// Loading every newly-needed tile the instant it's known (e.g.
		// ~15-20 at once right after a zoom change) fired that many
		// simultaneous Static Maps requests - confirmed live 2026-12-18
		// via account-proxy.log: a burst of HTTP 403s right at that
		// moment, Google's per-second quota on this key. That's now
		// handled server-side instead (mapsAPIQuotaCooldown in
		// account-proxy's Go code reacts to a real 403 from Google,
		// shared across every player), so pacing it AGAIN here client-side
		// just added
		// needless latency on top with no real benefit - confirmed live
		// 2026-12-18 that it made panning feel unnecessarily slow. Keep
		// the queue for its ordering (center-outward, see toLoad.sort
		// above) and its stale-tile skip below, but drain it immediately
		// instead of one tile every 120ms.
		_enqueueTileLoad:function(key, tx, ty, zoom, mapType){
			if(!this._tileQueue){ this._tileQueue=[]; }
			this._tileQueue.push({key:key, tx:tx, ty:ty, zoom:zoom, mapType:mapType});
			this._drainTileQueue();
		},
		_drainTileQueue:function(){
			if(this.__drainingTileQueue){ return; }
			this.__drainingTileQueue=true;
			while(this._tileQueue && this._tileQueue.length>0){
				this._drainOneTile();
			}
			this.__drainingTileQueue=false;
		},
		_drainOneTile:function(){
			var self=this;
			var item=this._tileQueue.shift();
			var tile=this._tiles[item.key];
			// The slot may have been removed (tile fell out of view again
			// before its turn came up) or reused by a later
			// _doRefreshBackground pass for a different zoom/mapType -
			// either way, this queued load is stale, skip it.
			if(!tile || tile.zoom!==item.zoom || tile.mapType!==item.mapType || !this._div){
				return;
			}
			var img=document.createElement('img');
			img.style.position='absolute';
			img.style.width=TILE_SIZE+'px'; img.style.height=TILE_SIZE+'px';
			img.style.zIndex='0';
			img.onerror=function(){
				// Don't leave a stuck error tile forever - drop the slot so
				// the next _doRefreshBackground pass (still throttled to
				// ~150ms) sees it as needed again and retries instead of
				// permanently caching the failure.
				if(self._tiles[item.key]===tile){
					if(img.parentNode){ img.parentNode.removeChild(img); }
					delete self._tiles[item.key];
				}
			};
			var centerLng=xToLng((item.tx+0.5)*TILE_SIZE, item.zoom);
			var centerLat=yToLat((item.ty+0.5)*TILE_SIZE, item.zoom);
			img.src='https://maps.googleapis.com/maps/api/staticmap?size='+TILE_SIZE+'x'+TILE_SIZE+'&zoom='+item.zoom+
				'&center='+encodeURIComponent(centerLat+','+centerLng)+'&maptype='+encodeURIComponent(item.mapType)+'&format=png8&sensor=false';
			this._div.appendChild(img);
			tile.img=img;
			this._repositionTiles();
		}
	}, function(div, options){
		this._div=div;
		this.controls={};
		for(var k in maps.ControlPosition){ this.controls[maps.ControlPosition[k]]=controlsArray(this); }
		options=options||{};
		this._center=options.center||new maps.LatLng(0,0);
		this._zoom=options.zoom||2;
		this._mapTypeId=options.mapTypeId||'roadmap';
		var self=this;
		setTimeout(function(){ self._refreshBackground(); }, 0);
	});
	maps.Marker=cls('Marker');
	maps.MarkerImage=cls('MarkerImage');
	maps.OverlayView=cls('OverlayView');
	maps.StreetViewCoverageLayer=cls('StreetViewCoverageLayer');

	// fetchJSON bridges to this account-proxy's own /maps/api/geocode,json,
	// /elevation/json, /directions/json (handleGeocodeStub/
	// handleElevationStub/handleDirectionsStub) - same origin as this very
	// script (maps.googleapis.com), so no CORS concerns even though the
	// server fetches real data from third parties (Photon/Open-Meteo/OSRM)
	// behind the scenes.
	function fetchJSON(url, cb){
		try{
			var xhr=new XMLHttpRequest();
			xhr.open('GET', url, true);
			xhr.onreadystatechange=function(){
				if(xhr.readyState!==4){ return; }
				try{
					if(xhr.status>=200 && xhr.status<300){ cb(JSON.parse(xhr.responseText), null); }
					else{ cb(null, 'http_'+xhr.status); }
				}catch(e){ cb(null, 'parse_error'); }
			};
			xhr.send(null);
		}catch(e){ cb(null, 'xhr_error'); }
	}
	function toLatLngUrlValue(v){ return (v&&v.toUrlValue)?v.toUrlValue():String(v); }

	maps.Geocoder=cls('Geocoder', {
		geocode:function(req,cb){
			var address=req&&(req.address!=null?req.address:(req.location&&req.location.toUrlValue()));
			if(address==null){ try{ cb([], maps.GeocoderStatus.INVALID_REQUEST); }catch(e){} return; }
			fetchJSON('https://maps.googleapis.com/maps/api/geocode/json?address='+encodeURIComponent(address), function(data,err){
				if(err||!data){ try{ cb([], maps.GeocoderStatus.UNKNOWN_ERROR); }catch(e){} return; }
				var status=maps.GeocoderStatus[data.status]||maps.GeocoderStatus.UNKNOWN_ERROR;
				var results=(data.results||[]).map(function(r){
					return {
						formatted_address:r.formatted_address,
						address_components:r.address_components,
						geometry:{location:new maps.LatLng(r.geometry.location.lat, r.geometry.location.lng)}
					};
				});
				try{ cb(results, status); }catch(e){}
			});
		}
	});
	maps.DirectionsService=cls('DirectionsService', {
		route:function(req,cb){
			if(!req||req.origin==null||req.destination==null){ try{ cb(null, maps.DirectionsStatus.INVALID_REQUEST); }catch(e){} return; }
			var url='https://maps.googleapis.com/maps/api/directions/json?origin='+encodeURIComponent(toLatLngUrlValue(req.origin))+
				'&destination='+encodeURIComponent(toLatLngUrlValue(req.destination))+
				'&mode='+encodeURIComponent(req.travelMode||'DRIVING');
			if(req.waypoints&&req.waypoints.length){
				var wps=[];
				for(var i=0;i<req.waypoints.length;i++){
					var wp=req.waypoints[i];
					wps.push(toLatLngUrlValue(wp&&wp.location!=null?wp.location:wp));
				}
				url+='&waypoints='+encodeURIComponent(wps.join('|'));
			}
			fetchJSON(url, function(data,err){
				if(err||!data){ try{ cb(null, maps.DirectionsStatus.UNKNOWN_ERROR); }catch(e){} return; }
				var status=maps.DirectionsStatus[data.status]||maps.DirectionsStatus.UNKNOWN_ERROR;
				var routes=(data.routes||[]).map(function(route){
					var sw=new maps.LatLng(route.bounds.southwest.lat, route.bounds.southwest.lng);
					var ne=new maps.LatLng(route.bounds.northeast.lat, route.bounds.northeast.lng);
					return {
						overview_path:(route.overview_path||[]).map(function(p){ return new maps.LatLng(p.lat,p.lng); }),
						bounds:new maps.LatLngBounds(sw,ne),
						legs:(route.legs||[]).map(function(leg){
							return {
								distance:{value:leg.distance.value},
								duration:{value:leg.duration.value},
								start_location:new maps.LatLng(leg.start_location.lat, leg.start_location.lng),
								end_location:new maps.LatLng(leg.end_location.lat, leg.end_location.lng),
								start_address:leg.start_address,
								end_address:leg.end_address
							};
						})
					};
				});
				try{ cb({routes:routes}, status); }catch(e){}
			});
		}
	});
	maps.ElevationService=cls('ElevationService', {
		getElevationForLocations:function(req,cb){
			var loc=req&&req.locations&&req.locations[0];
			if(!loc){ try{ cb([], maps.ElevationStatus.INVALID_REQUEST); }catch(e){} return; }
			fetchJSON('https://maps.googleapis.com/maps/api/elevation/json?locations='+encodeURIComponent(toLatLngUrlValue(loc)), function(data,err){
				if(err||!data){ try{ cb([], maps.ElevationStatus.OVER_QUERY_LIMIT); }catch(e){} return; }
				var status=maps.ElevationStatus[data.status]||maps.ElevationStatus.OVER_QUERY_LIMIT;
				var results=(data.results||[]).map(function(r){
					return {elevation:r.elevation, location:new maps.LatLng(r.location.lat, r.location.lng)};
				});
				try{ cb(results, status); }catch(e){}
			});
		}
	});

	maps.ControlPosition={TOP_LEFT:1,TOP_CENTER:2,TOP_RIGHT:3,LEFT_TOP:4,LEFT_CENTER:5,LEFT_BOTTOM:6,RIGHT_TOP:7,RIGHT_CENTER:8,RIGHT_BOTTOM:9,BOTTOM_LEFT:10,BOTTOM_CENTER:11,BOTTOM_RIGHT:12};
	maps.MapTypeId={ROADMAP:'roadmap',SATELLITE:'satellite',HYBRID:'hybrid',TERRAIN:'terrain'};
	maps.TravelMode={DRIVING:'DRIVING',WALKING:'WALKING',BICYCLING:'BICYCLING',TRANSIT:'TRANSIT'};
	maps.DirectionsStatus={OK:'OK',NOT_FOUND:'NOT_FOUND',ZERO_RESULTS:'ZERO_RESULTS',MAX_WAYPOINTS_EXCEEDED:'MAX_WAYPOINTS_EXCEEDED',INVALID_REQUEST:'INVALID_REQUEST',OVER_QUERY_LIMIT:'OVER_QUERY_LIMIT',REQUEST_DENIED:'REQUEST_DENIED',UNKNOWN_ERROR:'UNKNOWN_ERROR'};
	maps.GeocoderStatus={OK:'OK',ERROR:'ERROR',INVALID_REQUEST:'INVALID_REQUEST',OVER_QUERY_LIMIT:'OVER_QUERY_LIMIT',REQUEST_DENIED:'REQUEST_DENIED',UNKNOWN_ERROR:'UNKNOWN_ERROR',ZERO_RESULTS:'ZERO_RESULTS'};
	maps.ElevationStatus={OK:'OK',OVER_QUERY_LIMIT:'OVER_QUERY_LIMIT'};
	maps.geometry={spherical:{
		computeDistanceBetween:logged('geometry.spherical.computeDistanceBetween', function(){return 0;}),
		computeHeading:logged('geometry.spherical.computeHeading', function(){return 0;})
	}};
	// Nintendo's own client code neutered this layer's display path at some
	// point before the recovered dump (MapModel.setWeatherLayerVisibility
	// in MargeFile04.js unconditionally calls setMap(null) regardless of its
	// own "visible" argument, matching their April 2015 announcement that
	// they killed the weather feature when its upstream data feed died) -
	// the setting menu (Celsius/Fahrenheit/Off) and the zoom-clamp constant
	// (Config.Map.WEATHER_ZOOM_LEVEL) both survive untouched, only the
	// actual marker rendering was gone. Nothing of the original rendering
	// survived to recover, so this is a from-scratch reconstruction: city
	// labels with a temperature and a simple condition icon, fetched from
	// this bridge's own /maps/api/weather (handleWeatherStub, which bridges
	// to Open-Meteo - Google's own real weather-layer product was
	// discontinued on Google's end years before Nintendo's removal, so
	// there's no real upstream to bridge to even with a valid Maps key).
	function weatherIcon(condition){
		switch(condition){
			case 'clear': return String.fromCharCode(0x2600);
			case 'cloudy': return String.fromCharCode(0x2601);
			case 'fog': return String.fromCharCode(0x2592);
			case 'rain': return String.fromCharCode(0x2614);
			case 'snow': return String.fromCharCode(0x2744);
			case 'storm': return String.fromCharCode(0x26a1);
			default: return '';
		}
	}
	maps.weather={
		WeatherLayer:cls('weather.WeatherLayer', {
			setMap:function(map){
				if(this._map===map){ return; }
				this._teardown();
				this._map=map;
				if(!map){ return; }
				var self=this;
				this._idleListener=map.addListener('idle', function(){ self._refresh(); });
				this._zoomListener=map.addListener('zoom_changed', function(){ self._refresh(); });
				this._refresh();
			},
			getMap:function(){ return this._map||null; },
			setOptions:function(options){
				this._options=options||{};
				if(this._options.temperatureUnits!=null){ this._unit=this._options.temperatureUnits; }
				this._refresh();
			},
			_teardown:function(){
				if(this._idleListener){ this._idleListener.remove(); this._idleListener=null; }
				if(this._zoomListener){ this._zoomListener.remove(); this._zoomListener=null; }
				if(this._container&&this._container.parentNode){ this._container.parentNode.removeChild(this._container); }
				this._container=null;
			},
			_ensureContainer:function(){
				if(this._container){ return this._container; }
				var div=this._map.getDiv();
				var c=document.createElement('div');
				c.style.position='absolute'; c.style.top='0'; c.style.left='0';
				c.style.width='100%'; c.style.height='100%';
				c.style.pointerEvents='none'; c.style.zIndex='1';
				c.style.overflow='hidden';
				if(!div.style.position){ div.style.position='relative'; }
				div.appendChild(c);
				this._container=c;
				return c;
			},
			_refresh:function(){
				var map=this._map;
				if(!map){ return; }
				var zoom=map.getZoom();
				var threshold=(window.gm&&gm.util&&gm.util.Config&&gm.util.Config.Map&&gm.util.Config.Map.WEATHER_ZOOM_LEVEL)||12;
				if(zoom==null||zoom>threshold){ this._clear(); return; }
				var center=map.getCenter();
				if(!center){ return; }
				var self=this;
				var unit=(this._unit==='FAHRENHEIT')?'FAHRENHEIT':'CELSIUS';
				fetchJSON('https://maps.googleapis.com/maps/api/weather?center='+encodeURIComponent(toLatLngUrlValue(center))+'&unit='+unit, function(data,err){
					if(err||!data||!data.cities){ self._clear(); return; }
					self._render(data.cities, unit);
				});
			},
			_clear:function(){
				if(this._container){ this._container.innerHTML=''; }
			},
			_render:function(cities, unit){
				var map=this._map;
				if(!map){ return; }
				var container=this._ensureContainer();
				container.innerHTML='';
				var div=map.getDiv();
				var w=div.offsetWidth||480, h=div.offsetHeight||270;
				var zoom=map.getZoom()||2;
				var center=map.getCenter();
				var scale=Math.pow(2,zoom);
				var centerWx=lngToWorldX(center.lng())*scale;
				var centerWy=latToWorldY(center.lat())*scale;
				var unitSuffix=(unit==='FAHRENHEIT')?String.fromCharCode(0xb0)+'F':String.fromCharCode(0xb0)+'C';
				for(var i=0;i<cities.length;i++){
					var c=cities[i];
					var px=w/2+(lngToWorldX(c.lng)*scale-centerWx);
					var py=h/2+(latToWorldY(c.lat)*scale-centerWy);
					if(px<-20||py<-20||px>w+20||py>h+20){ continue; }
					var marker=document.createElement('div');
					marker.style.position='absolute';
					marker.style.left=Math.round(px)+'px';
					marker.style.top=Math.round(py)+'px';
					marker.style.transform='translate(-50%,-100%)';
					marker.style.background='rgba(255,255,255,0.9)';
					marker.style.borderRadius='4px';
					marker.style.padding='2px 6px';
					marker.style.font='bold 12px sans-serif';
					marker.style.color='#222';
					marker.style.whiteSpace='nowrap';
					marker.style.boxShadow='0 1px 3px rgba(0,0,0,0.4)';
					marker.textContent=weatherIcon(c.condition)+' '+c.name+' '+Math.round(c.temperature)+unitSuffix;
					container.appendChild(marker);
				}
			}
		}),
		TemperatureUnit:{CELSIUS:'CELSIUS',FAHRENHEIT:'FAHRENHEIT'}
	};
	// maps.event forwards to the target instance's own addListener/trigger
	// (now a real pub/sub via withDefaults, not a no-op) - matches how the
	// real API's static google.maps.event namespace is just sugar over
	// MVCObject instance methods, which is how the recovered client calls
	// it (e.g. google.maps.event.addListener(mapInstance, 'zoom_changed', cb)).
	maps.event={
		addListener:logged('event.addListener', function(instance,eventName,handler){
			return instance&&instance.addListener?instance.addListener(eventName,handler):{remove:function(){}};
		}),
		addListenerOnce:logged('event.addListenerOnce', function(instance,eventName,handler){
			return instance&&instance.addListenerOnce?instance.addListenerOnce(eventName,handler):{remove:function(){}};
		}),
		removeListener:logged('event.removeListener', function(listener){ if(listener&&listener.remove){ listener.remove(); } }),
		clearListeners:logged('event.clearListeners', function(instance,eventName){ if(instance&&instance.clearListeners){ instance.clearListeners(eventName); } }),
		clearInstanceListeners:logged('event.clearInstanceListeners', function(instance){ if(instance&&instance.clearInstanceListeners){ instance.clearInstanceListeners(); } }),
		trigger:logged('event.trigger', function(instance,eventName){
			if(!instance||!instance.trigger){ return; }
			instance.trigger.apply(instance, Array.prototype.slice.call(arguments,1));
		})
	};
})(window.google.maps);
`

// handleMapsAPIStub answers everything on maps.googleapis.com, redirected
// here the same way as whx.cdn.nintendo.net (see main.go's DNS/cert dispatch) -
// Nintendo's own long-dead "Maps API for Business" client ID
// (client=gme-nintendocoltd) means the real endpoint now just fails outright
// ("could not connect to the server" on real hardware, confirmed
// 2026-12-15). Dispatches by path since the real recovered client hits
// several distinct real Maps REST endpoints under this one host, not just
// the JS loader.
func handleMapsAPIStub(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/maps/api/js":
		handleMapsJSStub(w, r)
	case "/maps/api/staticmap", "/maps/api/streetview":
		handleMapsImageStub(w, r)
	case "/maps/api/geocode/json":
		handleGeocodeStub(w, r)
	case "/maps/api/elevation/json":
		handleElevationStub(w, r)
	case "/maps/api/directions/json":
		handleDirectionsStub(w, r)
	case "/maps/api/weather":
		handleWeatherStub(w, r)
	default:
		log.Printf("maps.googleapis.com stub: unhandled path %s %s from %s", r.Method, r.URL.Path, realIP(r))
		http.NotFound(w, r)
	}
}

// handleMapsJSStub answers maps.googleapis.com/maps/api/js - see
// gm.util.MapsConfig.getMapsAPIUrl in MargeFile10.js. This defines just
// enough of `google.maps` that index.html's own
// `google.maps.visualRefresh = true;` doesn't throw, then fires the callback
// the request asked for by name, exactly like the real API would once loaded -
// see feedback_no_nintendo_prod_dependency (never depend on Nintendo's or a
// third party's live servers, even where this old client itself still does).
func handleMapsJSStub(w http.ResponseWriter, r *http.Request) {
	callback := r.URL.Query().Get("callback")
	log.Printf("maps.googleapis.com stub: %s %s from %s callback=%q", r.Method, r.URL.Path, realIP(r), callback)

	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	fmt.Fprint(w, mapsAPIStubBody)
	if callback != "" && callbackNameRe.MatchString(callback) {
		fmt.Fprintf(w, "if(typeof %s==='function'){%s();}", callback, callback)
	} else if callback != "" {
		log.Printf("maps.googleapis.com stub: refusing malformed callback name %q", callback)
	}
}

// mapsImageMaxDim caps the requested image size - the real client's own
// requests top out at 1280x720 (see RecommendData._loadStaticMap), this is
// just a sanity bound against a malformed/hostile "size=" value.
const mapsImageMaxDim = 2048

// handleMapsImageStub answers maps.googleapis.com/maps/api/staticmap and
// /maps/api/streetview with a plain placeholder PNG at the requested size.
// Both are real Google Maps REST image endpoints the recovered client
// fetches via plain `new Image(); img.src = url;` with no onerror handler at
// all (confirmed by reading RecommendData._loadStaticMap's body) - a failed
// or missing response means `onload` never fires and that part of boot hangs
// silently forever, so this must always return a valid image, never a 404.
// bridgeHTTPClient is used for every real-upstream bridge attempt (Maps
// Static/Street View images, cbk tiles/metadata) - a short timeout so a dead
// or slow real Google endpoint degrades to an error tile quickly instead of
// stalling the request (and, transitively, the real client's own loading UI).
var bridgeHTTPClient = &http.Client{Timeout: 6 * time.Second}

// bridgeUpstreamTimeout is bridgeUpstreamWithHeaders' own per-request
// context deadline - a belt-and-suspenders bound on top of
// bridgeHTTPClient.Timeout above, deliberately shorter so it's always the
// one that actually fires.
const bridgeUpstreamTimeout = 5 * time.Second

// mapsBridgeQuery rewrites the real client's own query params for a genuine
// Maps Static/Street View Static API request: it builds client=/signature=/
// channel= for Nintendo's long-dead "Maps API for Business" program (see
// getStaticMapURL in MargeFile01.js), which can't be reproduced (we don't
// have the GME private signing key) and would conflict with standard key=
// auth anyway - Google rejects a request carrying both. Swapping in our own
// GOOGLE_MAPS_API_KEY is the real fix; everything else from the client's
// request (size, center, zoom, maptype, language, region, ...) passes
// through unchanged.
func mapsBridgeQuery(q url.Values) string {
	q = cloneQuery(q)
	q.Del("client")
	q.Del("signature")
	q.Del("channel")
	if key := os.Getenv("GOOGLE_MAPS_API_KEY"); key != "" {
		q.Set("key", key)
	}
	return q.Encode()
}

// cbkBridgeQuery is mapsBridgeQuery's counterpart for cbk2.google.com - the
// real in-game Street View panorama/tile API. It drops Nintendo's own
// cb_client=games.nintendo identifier (the same kind of dead per-app
// identifier that blocked maps.googleapis.com) and adds the same
// GOOGLE_MAPS_API_KEY; everything else (panoid, ll, zoom, x, y, radius,
// renderer, hl, gl, ...) passes through unchanged.
func cbkBridgeQuery(q url.Values) string {
	q = cloneQuery(q)
	q.Del("cb_client")
	if key := os.Getenv("GOOGLE_MAPS_API_KEY"); key != "" {
		q.Set("key", key)
	}
	return q.Encode()
}

// cloneQuery copies a url.Values so callers can mutate it without affecting
// the original request's query (r.URL.Query() returns a fresh map each call,
// but callers of mapsBridgeQuery should not rely on that implementation
// detail holding forever).
func cloneQuery(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// bridgeUpstream fetches url for real and returns its body + content-type
// only on a genuine 2xx; anything else (network error, non-2xx, timeout) is
// reported as an error so the caller can fall back to a placeholder/error
// tile - see mapsErrorTileStyle/streetViewErrorTileStyle.
// mapsAPIKeyQueryParam matches a "key=..." query parameter value (up to the
// next "&" or end of string) so it can be redacted before logging a
// maps.googleapis.com URL - these carry our real, billable API key.
var mapsAPIKeyQueryParam = regexp.MustCompile(`([?&]key=)[^&]+`)

func redactMapsAPIKey(upstreamURL string) string {
	return mapsAPIKeyQueryParam.ReplaceAllString(upstreamURL, "${1}REDACTED")
}

func bridgeUpstream(url string) ([]byte, string, error) {
	return bridgeUpstreamWithHeaders(url, nil)
}

// mapsAPIQuotaCooldown replaces the earlier fixed-rate limiter (3/s, then
// 10/s, then 100/s - all per explicit instruction, 2026-12-18): a hard cap
// low enough to always avoid Google's real per-key quota also meant
// serving occasional immediate error tiles in perfectly ordinary play, not
// just rare hard bursts, since the real quota (per Google's own guidance -
// see https://developers.google.com/maps/optimize-web-services) is a
// per-second bucket with no lasting penalty once a request stops exceeding
// it - a single request getting a 403 doesn't mean the next one will too.
// So instead of guessing a safe steady rate, this lets every request
// through normally and only reacts to a REAL 403 from Google: once that
// happens, every request for mapsAPIQuotaCooldownDuration serves an
// immediate error tile with no upstream attempt at all (giving the quota
// bucket time to recover instead of hammering it with more requests while
// it's exhausted), then resumes trying upstream normally. Per explicit
// instruction 2026-12-18.
var mapsAPIQuotaCooldown atomic.Int64 // unix nanoseconds; 0 or past = not in cooldown

const mapsAPIQuotaCooldownDuration = 15 * time.Second

// mapsAPIPacingMu/mapsAPIPacingNext serialize real upstream calls to at most
// one per mapsAPIPacingInterval: each caller reserves the next free slot
// (never earlier than now) and sleeps until it arrives. A plain per-call
// time.Sleep without this would do nothing under concurrency - Go serves
// each request on its own goroutine, so a burst of simultaneous tile
// requests would all sleep in parallel and still fire together. This is
// what actually keeps bursts under Google's per-second QPS limit (the 403s
// were happening at only ~16% of the daily quota, so it's a burst-rate
// problem, not a volume one) while leaving the mapsAPIQuotaCooldown check
// above - and a cache hit, which never reaches this function at all - fully
// unaffected. Per explicit instruction 2026-12-18.
var mapsAPIPacingMu sync.Mutex
var mapsAPIPacingNext time.Time

const mapsAPIPacingInterval = 10 * time.Millisecond

func mapsAPIPacingDelay() {
	mapsAPIPacingMu.Lock()
	now := time.Now()
	next := mapsAPIPacingNext
	if next.Before(now) {
		next = now
	}
	mapsAPIPacingNext = next.Add(mapsAPIPacingInterval)
	mapsAPIPacingMu.Unlock()

	if wait := time.Until(next); wait > 0 {
		time.Sleep(wait)
	}
}

// bridgeUpstreamWithHeaders is bridgeUpstream's counterpart for requests
// that need extra request headers - currently just
// nativeStreetViewUserAgent, see fetchNativeStreetViewTile's doc comment for
// why that's required.
func bridgeUpstreamWithHeaders(upstreamURL string, headers map[string]string) ([]byte, string, error) {
	isMapsAPI := strings.Contains(upstreamURL, "maps.googleapis.com")
	if isMapsAPI {
		if until := mapsAPIQuotaCooldown.Load(); until != 0 && time.Now().UnixNano() < until {
			return nil, "", fmt.Errorf("maps API in quota cooldown")
		}
		mapsAPIPacingDelay()
	}
	ctx, cancel := context.WithTimeout(context.Background(), bridgeUpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return nil, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := bridgeHTTPClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Read (and so fully drain) the body before logging/returning in
		// every branch here - leaving it partially read on a keep-alive
		// connection before Close() prevents the transport from cleanly
		// reusing or releasing the underlying socket.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if isMapsAPI && resp.StatusCode == http.StatusForbidden {
			bodyPeek := body
			if len(bodyPeek) > 1024 {
				bodyPeek = bodyPeek[:1024]
			}
			log.Printf("maps.googleapis.com bridge: got 403 for %s - body: %s", redactMapsAPIKey(upstreamURL), bodyPeek)
			mapsAPIQuotaCooldown.Store(time.Now().Add(mapsAPIQuotaCooldownDuration).UnixNano())
			log.Printf("maps.googleapis.com bridge: got 403, serving error tiles for %s", mapsAPIQuotaCooldownDuration)
		}
		return nil, "", fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, "", err
	}
	return body, resp.Header.Get("Content-Type"), nil
}

// bridgeCacheTTL is 28 days - longer than the Discord bot's 14-day song URL
// cache convention, since Maps/Street View tile and metadata content for a
// given set of query params is effectively static, unlike a resolved
// streaming URL that can expire.
const bridgeCacheTTL = 28 * 24 * time.Hour

const bridgeCacheKeyPrefix = "wiistreetu:bridge:"

// bridgeCacheKey hashes the upstream URL rather than using it verbatim as a
// Redis key - these can be long (cbk panorama URLs carry several query
// params) and the hash is still unique per distinct request.
func bridgeCacheKey(upstreamURL string) string {
	sum := sha256.Sum256([]byte(upstreamURL))
	return bridgeCacheKeyPrefix + hex.EncodeToString(sum[:])
}

// bridgeUpstreamCached wraps bridgeUpstream with a 14-day Redis cache, keyed
// on the upstream URL - a cache hit skips the real network request entirely
// (faster, and keeps previously-seen tiles/metadata available even if the
// real upstream later blocks us outright). Only successful fetches are
// cached; a failure is never cached, so a transient outage doesn't poison
// the cache for 14 days - the next request simply retries upstream.
func bridgeUpstreamCached(upstreamURL string) ([]byte, string, error) {
	return bridgeUpstreamCachedWithHeaders(upstreamURL, nil)
}

// bridgeUpstreamCachedWithHeaders is bridgeUpstreamCached's counterpart for
// bridgeUpstreamWithHeaders - the cache key is still just the URL (headers
// are fixed per-host in every caller here, never varying per request for the
// same URL), so a cache hit skips both the network request and the headers.
func bridgeUpstreamCachedWithHeaders(upstreamURL string, headers map[string]string) ([]byte, string, error) {
	ctx := context.Background()
	key := bridgeCacheKey(upstreamURL)

	if cached, err := runtimeCacheClient.Get(ctx, key).Result(); err == nil {
		if contentType, body, ok := strings.Cut(cached, "\n"); ok {
			return []byte(body), contentType, nil
		}
	}

	body, contentType, err := bridgeUpstreamWithHeaders(upstreamURL, headers)
	if err != nil {
		return nil, "", err
	}

	if err := runtimeCacheClient.Set(ctx, key, contentType+"\n"+string(body), bridgeCacheTTL).Err(); err != nil {
		log.Printf("bridge cache: failed to store %s: %v", key, err)
	}
	return body, contentType, nil
}

// mapsErrorTileStyle/streetViewErrorTileStyle are the two error-tile palettes
// requested for the real-upstream bridge's failure case - map imagery errors
// read as a white tile, Street View errors as a black one, both captioned
// "Error!".
var (
	mapsErrorTileStyle       = errorTileStyle{bg: color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}, fg: color.RGBA{A: 0xff}}
	streetViewErrorTileStyle = errorTileStyle{bg: color.RGBA{A: 0xff}, fg: color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}}
)

// mapsAttributionBarHeight is how much taller than requested we ask Google
// to render a static map tile, purely so its mandatory "Map data (c) Google"
// attribution bar - always drawn as a fixed-height overlay at the very
// bottom, confirmed live 2026-12-18 by fetching one directly at 256x256 and
// 256x278 and comparing - lands entirely within the extra strip we then crop
// off, leaving the requested area as real, unobstructed map content. Only
// applied to the tile grid's own exact TILE_SIZE requests (below) - see
// copyright.html for why cropping it per-tile is fine now (a single combined
// notice covers it there instead of repeating it on every tile).
const mapsAttributionBarHeight = 28

// tileGridSize mirrors the client-side Map stub's own TILE_SIZE (see
// mapsAPIStubBody) - kept as a separate Go constant since nothing here
// parses the embedded JS string, but the two must always match.
const tileGridSize = 256

// cropTopLeftPNG decodes a PNG and returns a re-encoded PNG of just its
// top-left width x height corner, or ok=false if body isn't a decodable
// image (a transient upstream hiccup shouldn't take the whole request down -
// the caller just serves the uncropped bytes instead).
func cropTopLeftPNG(body []byte, width, height int) (cropped []byte, ok bool) {
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	b := img.Bounds()
	if b.Dx() < width || b.Dy() < height {
		return nil, false
	}
	rect := image.Rect(b.Min.X, b.Min.Y, b.Min.X+width, b.Min.Y+height)
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(dst, dst.Bounds(), img, rect.Min, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func handleMapsImageStub(w http.ResponseWriter, r *http.Request) {
	width, height := 640, 480
	if size := r.URL.Query().Get("size"); size != "" {
		if wStr, hStr, ok := strings.Cut(size, "x"); ok {
			if v, err := strconv.Atoi(wStr); err == nil && v > 0 {
				width = v
			}
			if v, err := strconv.Atoi(hStr); err == nil && v > 0 {
				height = v
			}
		}
	}
	if width > mapsImageMaxDim {
		width = mapsImageMaxDim
	}
	if height > mapsImageMaxDim {
		height = mapsImageMaxDim
	}

	cropAttribution := r.URL.Path == "/maps/api/staticmap" && width == tileGridSize && height == tileGridSize
	query := r.URL.Query()
	needsClone := cropAttribution
	if mt := query.Get("maptype"); mt == "satellite" || mt == "hybrid" {
		needsClone = true
	}
	if needsClone {
		query = cloneQuery(query)
	}
	if cropAttribution {
		query.Set("size", fmt.Sprintf("%dx%d", width, height+mapsAttributionBarHeight))
	}
	if mt := query.Get("maptype"); mt == "satellite" || mt == "hybrid" {
		// satellite/hybrid imagery is permanently unavailable for this
		// account/API key - confirmed 2026-12-18, Google returns a 403 with
		// "...satellite and hybrid map types are not available for your
		// account and region" for every such request regardless of the
		// requested location (seen failing for coordinates on three
		// different continents), so this is an account-level EEA/DMA
		// restriction, not a per-request regional check. terrain is the
		// closest real-imagery substitute Static Maps still serves for this
		// account. Per explicit instruction 2026-12-18.
		query.Set("maptype", "terrain")
	}
	upstreamURL := "https://maps.googleapis.com" + r.URL.Path + "?" + mapsBridgeQuery(query)
	if body, contentType, err := bridgeUpstreamCached(upstreamURL); err == nil {
		if cropAttribution {
			if cropped, ok := cropTopLeftPNG(body, width, height); ok {
				body, contentType = cropped, "image/png"
			} else {
				log.Printf("maps.googleapis.com bridge: %s %s from %s -> failed to crop attribution bar, serving uncropped", r.Method, r.URL.Path, realIP(r))
			}
		}
		log.Printf("maps.googleapis.com bridge: %s %s from %s -> real upstream (%d bytes)", r.Method, r.URL.Path, realIP(r), len(body))
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.Write(body)
		return
	} else {
		log.Printf("maps.googleapis.com bridge: %s %s from %s -> upstream failed (%v), serving error tile %dx%d", r.Method, r.URL.Path, realIP(r), err, width, height)
	}
	writeErrorTile(w, width, height, mapsErrorTileStyle)
}

// googleLatLng is the plain {lat,lng} JSON shape the real Google Maps REST
// APIs use for a coordinate - as opposed to a google.maps.LatLng JS
// instance (which has lat()/lng() methods instead of plain fields); the JS
// stubs below (search/elevation/directions in mapsAPIStubBody) convert these
// into real LatLng instances after fetching.
type googleLatLng struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// googleAddressComponent/googleGeocodeResult/googleGeocodeResponse mirror
// the real Google Geocoding API REST response shape exactly (results[].
// formatted_address/geometry.location/address_components, status) - see
// handleGeocodeStub's doc comment for why that specific shape matters.
type googleAddressComponent struct {
	LongName  string   `json:"long_name"`
	ShortName string   `json:"short_name"`
	Types     []string `json:"types"`
}
type googleGeocodeResult struct {
	FormattedAddress string `json:"formatted_address"`
	Geometry         struct {
		Location googleLatLng `json:"location"`
	} `json:"geometry"`
	AddressComponents []googleAddressComponent `json:"address_components"`
}
type googleGeocodeResponse struct {
	Results []googleGeocodeResult `json:"results"`
	Status  string                `json:"status"`
}

// streetViewSearchUserAgent identifies this bridge to the free, open
// third-party services backing search/elevation/directions below (Photon,
// Open-Meteo, OSRM) - same identifying-UA approach as
// nativeStreetViewUserAgent, though these hosts aren't known to filter on
// it the way streetviewpixels-pa.googleapis.com does; set anyway as a
// matter of being a good API citizen (identifiable, not anonymous/generic
// traffic).
const streetViewSearchUserAgent = "PretendoBridge-WiiStreetU/1.0"

// photonLatLngPattern matches a "<lat>,<lng>" string - the real recovered
// client's own reverse-geocode calls build their request this way (see
// MapModel.downloadCountryCode in MargeFile02.js:
// `_geocoder.geocode({"address":latLng.toUrlValue()}, ...)`, and
// LatLng.toUrlValue returns exactly "lat,lng") rather than using a distinct
// reverse-geocode request shape, so this bridge auto-detects reverse vs.
// forward (free-text search) the same way the real Google Geocoding API
// does internally.
var photonLatLngPattern = regexp.MustCompile(`^-?\d+(\.\d+)?,-?\d+(\.\d+)?$`)

// handleGeocodeStub answers maps.googleapis.com/maps/api/geocode/json,
// backing google.maps.Geocoder (used for both the real client's search box
// and its reverse-geocode "what place/country am I looking at" calls - see
// gm.util.PlaceName/MapModel in MargeFile02.js), now permanently
// unreachable for real (same dead Nintendo "Maps API for Business" client
// ID as everything else on this host). Bridges to Photon
// (photon.komoot.io), the free/open geocoder WiiStreetU-Revival's plugin
// uses for the same purpose (see plugin/streetview.c's fetchSearch).
func handleGeocodeStub(w http.ResponseWriter, r *http.Request) {
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	if address == "" {
		writeGeocodeResponse(w, nil, "INVALID_REQUEST")
		return
	}

	var photonURL string
	if photonLatLngPattern.MatchString(address) {
		lat, lng, _ := strings.Cut(address, ",")
		photonURL = "https://photon.komoot.io/reverse?lat=" + url.QueryEscape(lat) + "&lon=" + url.QueryEscape(lng)
	} else {
		photonURL = "https://photon.komoot.io/api/?limit=5&q=" + url.QueryEscape(address)
	}

	body, _, err := bridgeUpstreamCachedWithHeaders(photonURL, map[string]string{"User-Agent": streetViewSearchUserAgent})
	if err != nil {
		log.Printf("geocode bridge: %s from %s -> %v", photonURL, realIP(r), err)
		writeGeocodeResponse(w, nil, "UNKNOWN_ERROR")
		return
	}
	results, err := parsePhotonFeatures(body)
	if err != nil {
		log.Printf("geocode bridge: %s from %s -> parse failed: %v", photonURL, realIP(r), err)
		writeGeocodeResponse(w, nil, "UNKNOWN_ERROR")
		return
	}
	status := "OK"
	if len(results) == 0 {
		status = "ZERO_RESULTS"
	}
	log.Printf("geocode bridge: %q from %s -> %s (%d results)", address, realIP(r), status, len(results))
	writeGeocodeResponse(w, results, status)
}

func writeGeocodeResponse(w http.ResponseWriter, results []googleGeocodeResult, status string) {
	if results == nil {
		results = []googleGeocodeResult{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(googleGeocodeResponse{Results: results, Status: status})
}

// photonFeatureProperties/parsePhotonFeatures decode Photon's GeoJSON
// response (both /api/ forward search and /reverse share this shape) into
// googleGeocodeResults.
type photonFeatureProperties struct {
	Name        string `json:"name"`
	HouseNumber string `json:"housenumber"`
	Street      string `json:"street"`
	City        string `json:"city"`
	State       string `json:"state"`
	Postcode    string `json:"postcode"`
	Country     string `json:"country"`
	CountryCode string `json:"countrycode"`
}

func parsePhotonFeatures(body []byte) ([]googleGeocodeResult, error) {
	var fc struct {
		Features []struct {
			Geometry struct {
				Coordinates []float64 `json:"coordinates"`
			} `json:"geometry"`
			Properties photonFeatureProperties `json:"properties"`
		} `json:"features"`
	}
	if err := json.Unmarshal(body, &fc); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	var out []googleGeocodeResult
	for _, f := range fc.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}
		p := f.Properties
		var res googleGeocodeResult
		res.Geometry.Location.Lng = f.Geometry.Coordinates[0]
		res.Geometry.Location.Lat = f.Geometry.Coordinates[1]
		res.AddressComponents = photonAddressComponents(p)
		res.FormattedAddress = photonFormattedAddress(p)
		out = append(out, res)
	}
	return out, nil
}

// photonAddressComponents tags each piece of a Photon result with the real
// Google "types" values gm.util.Util.getDescriptionByLastGeocodeResult (in
// MargeFile01.js) specifically looks for: one of
// point_of_interest/establishment/route/colloquial_area for the headline
// description, locality for the city, administrative_area_level_1 for the
// region, and country (short_name = the 2-letter code, which that same
// function reads for region-specific formatting).
func photonAddressComponents(p photonFeatureProperties) []googleAddressComponent {
	var comps []googleAddressComponent
	switch {
	case p.Name != "":
		comps = append(comps, googleAddressComponent{LongName: p.Name, ShortName: p.Name, Types: []string{"point_of_interest", "establishment"}})
	case p.Street != "":
		street := strings.TrimSpace(p.HouseNumber + " " + p.Street)
		comps = append(comps, googleAddressComponent{LongName: street, ShortName: street, Types: []string{"route"}})
	}
	if p.City != "" {
		comps = append(comps, googleAddressComponent{LongName: p.City, ShortName: p.City, Types: []string{"locality"}})
	}
	if p.State != "" {
		comps = append(comps, googleAddressComponent{LongName: p.State, ShortName: p.State, Types: []string{"administrative_area_level_1"}})
	}
	if p.Postcode != "" {
		comps = append(comps, googleAddressComponent{LongName: p.Postcode, ShortName: p.Postcode, Types: []string{"postal_code"}})
	}
	if p.Country != "" {
		comps = append(comps, googleAddressComponent{LongName: p.Country, ShortName: strings.ToUpper(p.CountryCode), Types: []string{"country"}})
	}
	return comps
}

func photonFormattedAddress(p photonFeatureProperties) string {
	street := strings.TrimSpace(p.HouseNumber + " " + p.Street)
	seen := map[string]bool{}
	var parts []string
	for _, part := range []string{p.Name, street, p.City, p.State, p.Postcode, p.Country} {
		if part != "" && !seen[part] {
			seen[part] = true
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, ", ")
}

// googleElevationResult/googleElevationResponse mirror the real Google
// Elevation API REST response shape.
type googleElevationResult struct {
	Elevation float64      `json:"elevation"`
	Location  googleLatLng `json:"location"`
}
type googleElevationResponse struct {
	Results []googleElevationResult `json:"results"`
	Status  string                  `json:"status"`
}

// handleElevationStub answers maps.googleapis.com/maps/api/elevation/json,
// backing google.maps.ElevationService (used by MapModel.downloadElevation
// in MargeFile02.js). Bridges to Open-Meteo's free elevation API, same as
// WiiStreetU-Revival's plugin (plugin/streetview.c's fetchLocalData,
// elevation branch). The real client only ever requests one location at a
// time (`{"locations":[latLng]}`, singular), so this only needs to support
// that - no batch handling.
func handleElevationStub(w http.ResponseWriter, r *http.Request) {
	locations := r.URL.Query().Get("locations")
	latStr, lngStr, ok := strings.Cut(locations, ",")
	if !ok {
		writeElevationResponse(w, nil, "INVALID_REQUEST")
		return
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(latStr), 64)
	lng, err2 := strconv.ParseFloat(strings.TrimSpace(lngStr), 64)
	if err1 != nil || err2 != nil {
		writeElevationResponse(w, nil, "INVALID_REQUEST")
		return
	}

	elevURL := fmt.Sprintf("https://api.open-meteo.com/v1/elevation?latitude=%.3f&longitude=%.3f", lat, lng)
	body, _, err := bridgeUpstreamCachedWithHeaders(elevURL, map[string]string{"User-Agent": streetViewSearchUserAgent})
	if err != nil {
		log.Printf("elevation bridge: %s from %s -> %v", elevURL, realIP(r), err)
		writeElevationResponse(w, nil, "UNKNOWN_ERROR")
		return
	}
	var parsed struct {
		Elevation []float64 `json:"elevation"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Elevation) == 0 {
		log.Printf("elevation bridge: %s from %s -> parse failed: %v", elevURL, realIP(r), err)
		writeElevationResponse(w, nil, "UNKNOWN_ERROR")
		return
	}
	log.Printf("elevation bridge: %.3f,%.3f from %s -> %.1fm", lat, lng, realIP(r), parsed.Elevation[0])
	writeElevationResponse(w, []googleElevationResult{{Elevation: parsed.Elevation[0], Location: googleLatLng{Lat: lat, Lng: lng}}}, "OK")
}

func writeElevationResponse(w http.ResponseWriter, results []googleElevationResult, status string) {
	if results == nil {
		results = []googleElevationResult{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(googleElevationResponse{Results: results, Status: status})
}

// googleLeg/googleRoute/googleDirectionsResponse mirror the parts of the
// real Google Directions API REST response shape
// gm.util.DirectionsRenderer/MargeFile04.js's route-handling code actually
// reads (see this project's own investigation 2026-12-16: route.legs[].
// distance.value/start_location/end_location/start_address/end_address,
// route.bounds.getNorthEast()/getSouthWest()/union(), route.overview_path) -
// turn-by-turn steps aren't read anywhere found, so they're omitted rather
// than half-implemented.
type googleLeg struct {
	Distance struct {
		Value float64 `json:"value"`
	} `json:"distance"`
	Duration struct {
		Value float64 `json:"value"`
	} `json:"duration"`
	StartLocation googleLatLng `json:"start_location"`
	EndLocation   googleLatLng `json:"end_location"`
	StartAddress  string       `json:"start_address"`
	EndAddress    string       `json:"end_address"`
}
type googleRoute struct {
	OverviewPath []googleLatLng `json:"overview_path"`
	Bounds       struct {
		Northeast googleLatLng `json:"northeast"`
		Southwest googleLatLng `json:"southwest"`
	} `json:"bounds"`
	Legs []googleLeg `json:"legs"`
}
type googleDirectionsResponse struct {
	Routes []googleRoute `json:"routes"`
	Status string        `json:"status"`
}

// handleDirectionsStub answers
// maps.googleapis.com/maps/api/directions/json, backing
// google.maps.DirectionsService (MargeFile04.js's route-search feature).
// Bridges to OSRM (routing.openstreetmap.de), same as WiiStreetU-Revival's
// plugin (plugin/streetview.c's fetchDirections) - "driving" maps to
// routed-car, anything else (the real client's only other travelMode,
// WALKING) to routed-foot. Accepts 2-25 waypoints as
// "origin=lat,lng&destination=lat,lng&waypoints=lat,lng|lat,lng|...",
// mirroring how the JS stub (mapsAPIStubBody) will build this request from
// a real DirectionsRequest.
func handleDirectionsStub(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var stops []string
	if o := q.Get("origin"); o != "" {
		stops = append(stops, o)
	}
	if wp := q.Get("waypoints"); wp != "" {
		stops = append(stops, strings.Split(wp, "|")...)
	}
	if d := q.Get("destination"); d != "" {
		stops = append(stops, d)
	}
	if len(stops) < 2 || len(stops) > 25 {
		writeDirectionsResponse(w, nil, "INVALID_REQUEST")
		return
	}

	profile := "car"
	if strings.EqualFold(q.Get("mode"), "walking") {
		profile = "foot"
	}
	var coords []string
	for _, s := range stops {
		lat, lng, ok := strings.Cut(strings.TrimSpace(s), ",")
		if !ok {
			writeDirectionsResponse(w, nil, "INVALID_REQUEST")
			return
		}
		latF, err1 := strconv.ParseFloat(lat, 64)
		lngF, err2 := strconv.ParseFloat(lng, 64)
		if err1 != nil || err2 != nil {
			writeDirectionsResponse(w, nil, "INVALID_REQUEST")
			return
		}
		coords = append(coords, fmt.Sprintf("%.6f,%.6f", lngF, latF))
	}
	osrmURL := fmt.Sprintf("https://routing.openstreetmap.de/routed-%s/route/v1/driving/%s"+
		"?overview=full&geometries=geojson&steps=false&generate_hints=false&alternatives=false",
		profile, strings.Join(coords, ";"))

	body, _, err := bridgeUpstreamCachedWithHeaders(osrmURL, map[string]string{"User-Agent": streetViewSearchUserAgent})
	if err != nil {
		log.Printf("directions bridge: %s from %s -> %v", osrmURL, realIP(r), err)
		writeDirectionsResponse(w, nil, "UNKNOWN_ERROR")
		return
	}
	routes, status, err := parseOSRMRoutes(body, stops)
	if err != nil {
		log.Printf("directions bridge: %s from %s -> parse failed: %v", osrmURL, realIP(r), err)
		writeDirectionsResponse(w, nil, "UNKNOWN_ERROR")
		return
	}
	log.Printf("directions bridge: %d stops (%s) from %s -> %s (%d routes)", len(stops), profile, realIP(r), status, len(routes))
	writeDirectionsResponse(w, routes, status)
}

func writeDirectionsResponse(w http.ResponseWriter, routes []googleRoute, status string) {
	if routes == nil {
		routes = []googleRoute{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(googleDirectionsResponse{Routes: routes, Status: status})
}

// parseOSRMRoutes decodes an OSRM /route/v1 response (one geometry per
// route, legs carrying only aggregate distance/duration since steps=false
// was requested) into googleRoutes. Each leg's start/end location comes
// from the top-level snapped waypoints array (in input-stop order), not
// from the leg itself, since OSRM only includes per-step locations when
// steps=true - which this bridge doesn't request, see
// handleDirectionsStub's doc comment.
func parseOSRMRoutes(body []byte, stops []string) ([]googleRoute, string, error) {
	var resp struct {
		Code   string `json:"code"`
		Routes []struct {
			Geometry struct {
				Coordinates [][]float64 `json:"coordinates"`
			} `json:"geometry"`
			Legs []struct {
				Distance float64 `json:"distance"`
				Duration float64 `json:"duration"`
			} `json:"legs"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, "", fmt.Errorf("decode: %w", err)
	}
	switch resp.Code {
	case "NoRoute", "NoSegment":
		return nil, "ZERO_RESULTS", nil
	case "Ok":
	default:
		return nil, "UNKNOWN_ERROR", nil
	}

	var routes []googleRoute
	for _, r := range resp.Routes {
		var route googleRoute
		minLat, minLng := math.Inf(1), math.Inf(1)
		maxLat, maxLng := math.Inf(-1), math.Inf(-1)
		for _, c := range r.Geometry.Coordinates {
			if len(c) < 2 {
				continue
			}
			lng, lat := c[0], c[1]
			route.OverviewPath = append(route.OverviewPath, googleLatLng{Lat: lat, Lng: lng})
			minLat, maxLat = math.Min(minLat, lat), math.Max(maxLat, lat)
			minLng, maxLng = math.Min(minLng, lng), math.Max(maxLng, lng)
		}
		if len(route.OverviewPath) == 0 {
			continue
		}
		route.Bounds.Northeast = googleLatLng{Lat: maxLat, Lng: maxLng}
		route.Bounds.Southwest = googleLatLng{Lat: minLat, Lng: minLng}
		for i, leg := range r.Legs {
			if i+1 >= len(stops) {
				break
			}
			startLat, startLng, _ := strings.Cut(strings.TrimSpace(stops[i]), ",")
			endLat, endLng, _ := strings.Cut(strings.TrimSpace(stops[i+1]), ",")
			var g googleLeg
			g.Distance.Value = leg.Distance
			g.Duration.Value = leg.Duration
			g.StartAddress = stops[i]
			g.EndAddress = stops[i+1]
			if f, err := strconv.ParseFloat(startLat, 64); err == nil {
				g.StartLocation.Lat = f
			}
			if f, err := strconv.ParseFloat(startLng, 64); err == nil {
				g.StartLocation.Lng = f
			}
			if f, err := strconv.ParseFloat(endLat, 64); err == nil {
				g.EndLocation.Lat = f
			}
			if f, err := strconv.ParseFloat(endLng, 64); err == nil {
				g.EndLocation.Lng = f
			}
			route.Legs = append(route.Legs, g)
		}
		routes = append(routes, route)
	}
	if len(routes) == 0 {
		return nil, "ZERO_RESULTS", nil
	}
	return routes, "OK", nil
}

// weatherCity is one entry in weatherCities - a small curated set of
// well-known world cities, used the same way WiiStreetU-Revival's own
// documented approach does (a static public city list avoids a reverse-
// geocode round trip per pan, per that project's NINTENDO-FEATURE-AUDIT.md),
// just a hand-picked list here rather than importing the full Natural Earth
// dataset for a feature this small. Nagahama is included because it's the
// city Nintendo's own manual uses as its documented example.
type weatherCity struct {
	Name string
	Lat  float64
	Lng  float64
}

var weatherCities = []weatherCity{
	{"Tokyo", 35.6762, 139.6503}, {"Nagahama", 35.3833, 136.2667}, {"Osaka", 34.6937, 135.5023},
	{"Sapporo", 43.0618, 141.3545}, {"Fukuoka", 33.5904, 130.4017}, {"Seoul", 37.5665, 126.9780},
	{"Beijing", 39.9042, 116.4074}, {"Shanghai", 31.2304, 121.4737}, {"Hong Kong", 22.3193, 114.1694},
	{"Taipei", 25.0330, 121.5654}, {"Singapore", 1.3521, 103.8198}, {"Bangkok", 13.7563, 100.5018},
	{"Manila", 14.5995, 120.9842}, {"Jakarta", -6.2088, 106.8456}, {"Ho Chi Minh City", 10.8231, 106.6297},
	{"Mumbai", 19.0760, 72.8777}, {"New Delhi", 28.6139, 77.2090}, {"Dubai", 25.2048, 55.2708},
	{"Istanbul", 41.0082, 28.9784}, {"Moscow", 55.7558, 37.6173}, {"Cairo", 30.0444, 31.2357},
	{"Nairobi", -1.2921, 36.8219}, {"Cape Town", -33.9249, 18.4241}, {"Lagos", 6.5244, 3.3792},
	{"London", 51.5074, -0.1278}, {"Paris", 48.8566, 2.3522}, {"Berlin", 52.5200, 13.4050},
	{"Madrid", 40.4168, -3.7038}, {"Rome", 41.9028, 12.4964}, {"Amsterdam", 52.3676, 4.9041},
	{"Vienna", 48.2082, 16.3738}, {"Athens", 37.9838, 23.7275}, {"Stockholm", 59.3293, 18.0686},
	{"Oslo", 59.9139, 10.7522}, {"Helsinki", 60.1699, 24.9384}, {"Warsaw", 52.2297, 21.0122},
	{"Dublin", 53.3498, -6.2603}, {"Lisbon", 38.7223, -9.1393}, {"Zurich", 47.3769, 8.5417},
	{"Reykjavik", 64.1466, -21.9426}, {"New York", 40.7128, -74.0060}, {"Los Angeles", 34.0522, -118.2437},
	{"Chicago", 41.8781, -87.6298}, {"Houston", 29.7604, -95.3698}, {"Miami", 25.7617, -80.1918},
	{"San Francisco", 37.7749, -122.4194}, {"Seattle", 47.6062, -122.3321}, {"Toronto", 43.6532, -79.3832},
	{"Vancouver", 49.2827, -123.1207}, {"Mexico City", 19.4326, -99.1332}, {"Honolulu", 21.3069, -157.8583},
	{"Bogota", 4.7110, -74.0721}, {"Lima", -12.0464, -77.0428}, {"Santiago", -33.4489, -70.6693},
	{"Buenos Aires", -34.6037, -58.3816}, {"Sao Paulo", -23.5505, -46.6333}, {"Rio de Janeiro", -22.9068, -43.1729},
	{"Sydney", -33.8688, 151.2093}, {"Melbourne", -37.8136, 144.9631}, {"Auckland", -36.8485, 174.7633},
	{"Perth", -31.9523, 115.8613}, {"Anchorage", 61.2181, -149.9003}, {"Reno", 39.5296, -119.8138},
	{"Denver", 39.7392, -104.9903}, {"Dallas", 32.7767, -96.7970}, {"Atlanta", 33.7490, -84.3880},
	{"Boston", 42.3601, -71.0589}, {"Washington DC", 38.9072, -77.0369}, {"Montreal", 45.5017, -73.5673},
}

// nearestWeatherCities returns up to n cities from weatherCities within
// maxKM of (lat,lng), nearest first - the real client only shows weather at
// low zoom (Config.Map.WEATHER_ZOOM_LEVEL=12, see
// project_wiistreetu_jump_map_gamepad_only for how that constant survived
// even though the display call itself didn't), so a city on the far side of
// the globe from wherever the map happens to be panned should never appear
// just because the curated list is sparse in that region.
func nearestWeatherCities(lat, lng float64, n int, maxKM float64) []weatherCity {
	type scored struct {
		city weatherCity
		km   float64
	}
	scoredCities := make([]scored, 0, len(weatherCities))
	for _, c := range weatherCities {
		km := haversineKM(lat, lng, c.Lat, c.Lng)
		if km <= maxKM {
			scoredCities = append(scoredCities, scored{c, km})
		}
	}
	sort.Slice(scoredCities, func(i, j int) bool { return scoredCities[i].km < scoredCities[j].km })
	if len(scoredCities) > n {
		scoredCities = scoredCities[:n]
	}
	result := make([]weatherCity, len(scoredCities))
	for i, s := range scoredCities {
		result[i] = s.city
	}
	return result
}

func haversineKM(lat1, lng1, lat2, lng2 float64) float64 {
	const earthRadiusKM = 6371.0
	toRad := func(deg float64) float64 { return deg * math.Pi / 180 }
	dLat := toRad(lat2 - lat1)
	dLng := toRad(lng2 - lng1)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(toRad(lat1))*math.Cos(toRad(lat2))*math.Sin(dLng/2)*math.Sin(dLng/2)
	return earthRadiusKM * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// weatherCacheTTL is short, unlike bridgeCacheTTL's 14 days - actual weather
// changes, so a stale cached reading is wrong in a way a stale map tile
// isn't.
const weatherCacheTTL = 30 * time.Minute

// weatherConditionFromWMOCode buckets Open-Meteo's WMO weather codes (see
// https://open-meteo.com/en/docs, "WMO Weather interpretation codes") into
// the handful of icons the client needs to draw, rather than the client
// having to know all ~28 WMO codes itself.
func weatherConditionFromWMOCode(code int) string {
	switch {
	case code == 0:
		return "clear"
	case code <= 3:
		return "cloudy"
	case code == 45 || code == 48:
		return "fog"
	case code >= 51 && code <= 67:
		return "rain"
	case code >= 71 && code <= 86:
		return "snow"
	case code >= 95:
		return "storm"
	default:
		return "cloudy"
	}
}

type weatherCityResult struct {
	Name        string  `json:"name"`
	Lat         float64 `json:"lat"`
	Lng         float64 `json:"lng"`
	Temperature float64 `json:"temperature"`
	Condition   string  `json:"condition"`
}

// handleWeatherStub answers this bridge's own /maps/api/weather (not a real
// Google REST endpoint - Google discontinued the JS Maps API's weather
// layer years before Nintendo's own data feed died, so there's no real
// endpoint to bridge to even with a valid key; see mapsAPIStubBody's
// WeatherLayer for the client side of this). Finds up to 3 curated cities
// near the requested center and bridges each to Open-Meteo's free, keyless
// current-weather API - same provider already used for elevation
// (handleElevationStub), just a different endpoint.
func handleWeatherStub(w http.ResponseWriter, r *http.Request) {
	center := strings.TrimSpace(r.URL.Query().Get("center"))
	latStr, lngStr, ok := strings.Cut(center, ",")
	if !ok {
		http.Error(w, "missing center", http.StatusBadRequest)
		return
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(latStr), 64)
	lng, err2 := strconv.ParseFloat(strings.TrimSpace(lngStr), 64)
	if err1 != nil || err2 != nil {
		http.Error(w, "invalid center", http.StatusBadRequest)
		return
	}
	unit := strings.ToUpper(r.URL.Query().Get("unit"))
	tempUnitParam := "celsius"
	if unit == "FAHRENHEIT" {
		tempUnitParam = "fahrenheit"
	}

	cities := nearestWeatherCities(lat, lng, 3, 800)
	results := make([]weatherCityResult, 0, len(cities))
	for _, city := range cities {
		weatherURL := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.4f&longitude=%.4f&current_weather=true&temperature_unit=%s",
			city.Lat, city.Lng, tempUnitParam)
		ctx := context.Background()
		cacheKey := bridgeCacheKeyPrefix + "weather:" + tempUnitParam + ":" + city.Name
		var body []byte
		if cached, err := runtimeCacheClient.Get(ctx, cacheKey).Result(); err == nil {
			body = []byte(cached)
		} else {
			fetched, _, err := bridgeUpstreamWithHeaders(weatherURL, map[string]string{"User-Agent": streetViewSearchUserAgent})
			if err != nil {
				log.Printf("weather bridge: %s from %s -> %v", weatherURL, realIP(r), err)
				continue
			}
			body = fetched
			if err := runtimeCacheClient.Set(ctx, cacheKey, body, weatherCacheTTL).Err(); err != nil {
				log.Printf("weather cache: failed to store %s: %v", cacheKey, err)
			}
		}
		var parsed struct {
			CurrentWeather struct {
				Temperature float64 `json:"temperature"`
				WeatherCode int     `json:"weathercode"`
			} `json:"current_weather"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			log.Printf("weather bridge: %s from %s -> parse failed: %v", weatherURL, realIP(r), err)
			continue
		}
		results = append(results, weatherCityResult{
			Name:        city.Name,
			Lat:         city.Lat,
			Lng:         city.Lng,
			Temperature: parsed.CurrentWeather.Temperature,
			Condition:   weatherConditionFromWMOCode(parsed.CurrentWeather.WeatherCode),
		})
	}
	log.Printf("weather bridge: center=%.3f,%.3f from %s -> %d cities", lat, lng, realIP(r), len(results))

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(struct {
		Cities []weatherCityResult `json:"cities"`
	}{Cities: results})
}

// writePlaceholderPNG writes a single flat-color PNG of the given size -
// used where there is no real upstream to bridge to at all (the Street View
// JSON metadata's synthetic fallback draws its own image separately).
func writePlaceholderPNG(w http.ResponseWriter, width, height int, c color.RGBA) {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: c}, image.Point{}, draw.Src)

	w.Header().Set("Content-Type", "image/png")
	if err := png.Encode(w, img); err != nil {
		log.Printf("placeholder png encode failed: %v", err)
	}
}

// errorTileStyle is a background/foreground color pair for writeErrorTile.
type errorTileStyle struct {
	bg color.RGBA
	fg color.RGBA
}

// errorTileFont is a minimal 5x7 bitmap font covering only the characters
// "Error!" needs - there's no reason to drag in a text-rendering dependency
// (and the version-bump that comes with one) for a single fixed caption.
var errorTileFont = map[rune][7]string{
	'E': {"11111", "10000", "10000", "11110", "10000", "10000", "11111"},
	'r': {"00000", "00000", "01011", "01100", "01000", "01000", "01000"},
	'o': {"00000", "00000", "00000", "01110", "10001", "10001", "01110"},
	'!': {"00100", "00100", "00100", "00100", "00100", "00000", "00100"},
}

// errorTileCaption is fixed per the user's request - these tiles exist only
// to make a failed real-upstream bridge visually obvious in the client.
const errorTileCaption = "Error!"

// writeErrorTile draws errorTileCaption centered on a flat background at the
// given size, in the given style, and writes it as a PNG - the fallback for
// both the Maps Static/Street View image bridge and the cbk tile bridge when
// the real upstream request fails.
func writeErrorTile(w http.ResponseWriter, width, height int, style errorTileStyle) {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: style.bg}, image.Point{}, draw.Src)

	const glyphW, glyphH, glyphGap = 5, 7, 1
	scale := height / 70
	if scale < 2 {
		scale = 2
	}
	if scale > 12 {
		scale = 12
	}
	totalW := (len(errorTileCaption)*(glyphW+glyphGap) - glyphGap) * scale
	totalH := glyphH * scale
	originX := (width - totalW) / 2
	originY := (height - totalH) / 2

	fg := &image.Uniform{C: style.fg}
	for i, ch := range errorTileCaption {
		glyph, ok := errorTileFont[ch]
		if !ok {
			continue
		}
		baseX := originX + i*(glyphW+glyphGap)*scale
		for row := 0; row < glyphH; row++ {
			for col := 0; col < glyphW; col++ {
				if glyph[row][col] != '1' {
					continue
				}
				px := baseX + col*scale
				py := originY + row*scale
				draw.Draw(img, image.Rect(px, py, px+scale, py+scale), fg, image.Point{}, draw.Src)
			}
		}
	}

	w.Header().Set("Content-Type", "image/png")
	if err := png.Encode(w, img); err != nil {
		log.Printf("error tile png encode failed: %v", err)
	}
}

// cbkStreetViewTileSize is the real API's fixed tile size (512x512) for both
// "tile" and "supertile" outputs - see Config.StreetView in MargeFile10.js.
const cbkStreetViewTileSize = 512

// cbkStreetViewImageWidth/Height are the synthetic panorama's full
// resolution, matching the real API's historical zoom-level-3 values
// (3328x1664, a 2:1 equirectangular sphere) so the client's own tile-grid
// math (image size / tile size, per zoom level) produces a sane, bounded
// number of tile requests instead of garbage.
const (
	cbkStreetViewImageWidth  = 3328
	cbkStreetViewImageHeight = 1664
	cbkStreetViewZoomLevels  = 3
)

// handleStreetViewStub answers cbk2.google.com/cbk - the real, undocumented
// legacy Street View panorama/tile API the recovered client talks to
// directly (Config.StreetView.BASE_URL in MargeFile10.js), completely
// separate from the documented maps.googleapis.com REST APIs. Unlike the
// Maps JS stub this one is load-bearing for correctness, not just presence:
// SvModel._onLoadJson (MargeFile03.js) reads several fields off the metadata
// JSON with no null-guards (data.Projection, data.Location, data.Data.*) -
// a response missing any of them throws, and that exception surfaces as
// SvModel._dispatchErrorEvent("server_down"/"refresh_cannnot"), which is
// FATAL in SvViewModel - it resets the whole app back to the title screen,
// not just "no street view here" (confirmed on real hardware 2026-12-15).
// This is a deliberately minimal placeholder (flat-color tiles, no real
// panoramas, no navigable Links) - see project memory
// project_wiistreetu_streetview_stub for the plan to replace it with real
// captured/reconstructed panorama data later.
func handleStreetViewStub(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	output := q.Get("output")
	log.Printf("cbk2.google.com stub: %s %s output=%q from %s", r.Method, r.URL.Path, output, realIP(r))

	switch output {
	case "json":
		if body, contentType, err := bridgeUpstreamCached("https://cbk2.google.com/cbk?" + cbkBridgeQuery(q)); err == nil {
			log.Printf("cbk2.google.com bridge: output=json from %s -> real upstream (%d bytes)", realIP(r), len(body))
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			w.Write(body)
			return
		} else {
			log.Printf("cbk2.google.com bridge: output=json from %s -> upstream failed (%v), serving synthetic metadata", realIP(r), err)
		}
		handleStreetViewMetaStub(w, q)
	case "tile":
		reconstructStreetViewTile(w, r, q, cbkStreetViewTileSize, cbkStreetViewTileSize)
	case "supertile":
		reconstructStreetViewTile(w, r, q, cbkStreetViewTileSize*2, cbkStreetViewTileSize*2)
	case "thumbnail":
		reconstructStreetViewTile(w, r, q, 150, 100)
	case "overlay":
		bridgeOrErrorTile(w, r, 256, 256)
	case "report":
		w.WriteHeader(http.StatusOK)
	default:
		log.Printf("cbk2.google.com stub: unhandled output %q", output)
		http.NotFound(w, r)
	}
}

// reconstructStreetViewTile answers a dead cbk2.google.com tile/supertile/
// thumbnail request (confirmed permanently retired server-side by Google -
// a bare request to the real host 404s identically with or without an API
// key) with REAL imagery. A thumbnail is just a flat 2D preview icon in the
// real client's UI, never mapped onto the sphere mesh, so it's served as a
// direct rectilinear passthrough from the still-live, documented Street View
// Static API. A tile/supertile IS mapped onto a sphere by the sphere
// renderer (MargeFile03/04.js), which expects a true equirectangular slice -
// for these, nativeStreetViewTileOrSupertile fetches the REAL tile directly
// from Google's own internal tile backend (streetviewpixels-pa.googleapis.com,
// confirmed 2026-12-16 to NOT actually be access-gated against real
// requests - see nativeStreetViewUserAgent's doc comment - overturning this
// project's earlier 2026-12-15 conclusion that it was), which is already in
// the exact equirectangular projection and tile grid the renderer expects,
// no resampling needed. If that fails for any reason (no resolvable
// coverage at this location, upstream hiccup), this falls back to
// reprojectStreetViewTile, which fetches a rectilinear photo from the
// Static API instead and resamples it pixel by pixel into the equirectangular
// patch the renderer expects - a plain rectilinear photo (pixel position
// linear in tan(angle)) wrapped onto the sphere mesh untouched produces the
// "tiny planet" warping seen on real hardware 2026-12-15.
func reconstructStreetViewTile(w http.ResponseWriter, r *http.Request, q url.Values, width, height int) {
	if q.Get("output") != "thumbnail" {
		if body, contentType, ok := nativeStreetViewTileOrSupertile(q, width, height); ok {
			log.Printf("cbk2.google.com reconstruct: %s from %s -> real native Street View tile (%d bytes)", q.Get("output"), realIP(r), len(body))
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			} else {
				w.Header().Set("Content-Type", "image/jpeg")
			}
			w.Write(body)
			return
		}
		log.Printf("cbk2.google.com reconstruct: %s from %s -> native tile unavailable, falling back to reprojection", q.Get("output"), realIP(r))
		reprojectStreetViewTile(w, r, q, width, height)
		return
	}

	if _, ok := offlineStreetViewPanos[q.Get("panoid")]; ok {
		if body, ok := offlineStreetViewPreview(q.Get("panoid")); ok {
			log.Printf("cbk2.google.com reconstruct: thumbnail from %s -> offline preview image", realIP(r))
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(body)
			return
		}
	}

	upstreamURL := streetViewThumbnailURL(q, width, height)
	if upstreamURL == "" {
		log.Printf("cbk2.google.com reconstruct: thumbnail from %s -> no location in request, serving error tile %dx%d", realIP(r), width, height)
		writeErrorTile(w, width, height, streetViewErrorTileStyle)
		return
	}
	if body, contentType, err := bridgeUpstreamCached(upstreamURL); err == nil {
		log.Printf("cbk2.google.com reconstruct: thumbnail from %s -> real Street View Static photo (%d bytes)", realIP(r), len(body))
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.Write(body)
		return
	} else {
		log.Printf("cbk2.google.com reconstruct: thumbnail from %s -> upstream failed (%v), serving error tile %dx%d", realIP(r), err, width, height)
	}
	writeErrorTile(w, width, height, streetViewErrorTileStyle)
}

// clampFloat keeps a computed heading/pitch/fov within the range the real
// Street View Static API accepts.
func clampFloat(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// streetViewLocationParam sets whichever of pano=/location= the request
// actually has (panoid takes priority, matching the real cbk tile loader's
// own preference - see loadByPanoId/loadByLatLng in MargeFile03.js), or
// reports false if the request has neither.
func streetViewLocationParam(v url.Values, q url.Values) bool {
	switch {
	case q.Get("panoid") != "":
		v.Set("pano", q.Get("panoid"))
		return true
	case q.Get("ll") != "":
		v.Set("location", q.Get("ll"))
		return true
	default:
		return false
	}
}

// streetViewThumbnailURL builds a real Street View Static API request for a
// cbk output=thumbnail - the client already computed real yaw/pitch/thumbfov
// for this (see getThumbnailURL in MargeFile01.js), so they're passed
// through directly with no reprojection needed (see reconstructStreetViewTile's
// doc comment for why thumbnails are exempt).
func streetViewThumbnailURL(q url.Values, width, height int) string {
	v := url.Values{}
	if !streetViewLocationParam(v, q) {
		return ""
	}
	v.Set("size", fmt.Sprintf("%dx%d", width, height))

	heading, pitch, fov := 0.0, 0.0, 90.0
	if f, err := strconv.ParseFloat(q.Get("yaw"), 64); err == nil {
		heading = f
	}
	if f, err := strconv.ParseFloat(q.Get("pitch"), 64); err == nil {
		pitch = f
	}
	if f, err := strconv.ParseFloat(q.Get("thumbfov"), 64); err == nil {
		fov = f
	}
	v.Set("heading", fmt.Sprintf("%.2f", clampFloat(heading, 0, 360)))
	v.Set("pitch", fmt.Sprintf("%.2f", clampFloat(pitch, -90, 90)))
	v.Set("fov", fmt.Sprintf("%.2f", clampFloat(fov, 10, 120)))
	if key := os.Getenv("GOOGLE_MAPS_API_KEY"); key != "" {
		v.Set("key", key)
	}
	return "https://maps.googleapis.com/maps/api/streetview?" + v.Encode()
}

// streetViewTileAngles computes the center heading/pitch and full angular
// width/height (in degrees) a numbered tile/supertile covers, using the real
// historical cbk tile grid: at zoom z there are cols=2^(zoom+1) columns and
// rows=2^zoom rows spanning the whole sphere. A supertile has no x/y/zoom at
// all (it's the lowest-detail whole-panorama overview), so it's treated as
// the single zoom=0, x=0 tile - heading 0, the full 180x180 degree quadrant
// that implies. Most of a supertile will fall outside what one rectilinear
// photo can cover (see reprojectEquirectPatch's doc comment); that's an
// inherent, accepted limit of this stand-in, not a bug.
//
// y=0 maps to pitch -90 (nadir/ground), not +90 (zenith/sky) - confirmed
// empirically 2026-12-15: a y=0 tile fetched with the opposite convention
// (90 - ...) came back showing real sky, and the sphere rendered upside
// down with it (ground at the top). The real cbk protocol's own row
// convention runs the other way from an ordinary top-down equirectangular
// image's row order, and the game's sphere mesh expects that, not image
// convention.
func streetViewTileAngles(q url.Values) (headingCenter, pitchCenter, fovWidthDeg, fovHeightDeg float64) {
	zoom, _ := strconv.Atoi(q.Get("zoom"))
	x, _ := strconv.ParseFloat(q.Get("x"), 64)
	y, _ := strconv.ParseFloat(q.Get("y"), 64)
	cols := float64(uint(1) << uint(zoom+1))
	rows := float64(uint(1) << uint(zoom))
	headingCenter = (x + 0.5) / cols * 360.0
	pitchCenter = -90.0 + (y+0.5)/rows*180.0
	fovWidthDeg = 360.0 / cols
	fovHeightDeg = 180.0 / rows
	return
}

// reprojectTileCacheTTL matches bridgeCacheTTL - the reprojected tile is
// just as static as the underlying real photo it's derived from.
const reprojectTileCacheTTL = bridgeCacheTTL

const reprojectTileCacheKeyPrefix = "wiistreetu:tile:reproj:"

// streetViewMaxSourceFov keeps each fetched source photo's own field of view
// comfortably under the Static API's 120-degree ceiling - a tile wider than
// this (low zoom levels, the supertile) needs multiple photos stitched
// together instead of one, see reprojectStreetViewTile.
const streetViewMaxSourceFov = 100.0

// skyPitchThresholdDeg is how far from the horizon the real street-level
// camera car never actually photographed (nothing shoots straight up/down) -
// beyond it there's no real imagery to reconstruct, so it's flat-filled with
// skyFillColor instead, same as the real cbk service's own synthetic sky/
// ground fill up there.
const skyPitchThresholdDeg = 75.0

var skyFillColor = color.RGBA{R: 0xcd, G: 0xd3, B: 0xd8, A: 0xff}

// streetViewSourcePhoto is one fetched, decoded Street View Static API photo
// and the heading/pitch/fov it was requested at - reprojectEquirectPatchMulti
// needs all three to know which real-world directions it covers.
type streetViewSourcePhoto struct {
	img                          image.Image
	headingDeg, pitchDeg, fovDeg float64
}

// reprojectStreetViewTile answers a cbk tile/supertile request by fetching
// real rectilinear Street View Static photo(s) covering the tile's angular
// extent and resampling them into the true equirectangular patch the sphere
// renderer expects - see reconstructStreetViewTile's doc comment for why
// that resampling step matters. A tile wider or taller than one photo's own
// 120-degree ceiling (low zoom levels, the supertile) is covered by a small
// grid of photos blended together at their overlapping edges, see
// reprojectEquirectPatchMulti. A tile that's entirely sky/ground (beyond
// skyPitchThresholdDeg) skips fetching real photos altogether - there's
// nothing real up there to fetch. The finished tile is cached under its own
// key (separate from bridgeUpstreamCached's cache of each raw source photo)
// so the reprojection/blending work itself - not just the network fetch(es)
// - is never repeated.
func reprojectStreetViewTile(w http.ResponseWriter, r *http.Request, q url.Values, width, height int) {
	loc := url.Values{}
	if !streetViewLocationParam(loc, q) {
		log.Printf("cbk2.google.com reproject: %s from %s -> no location in request, serving error tile %dx%d", q.Get("output"), realIP(r), width, height)
		writeErrorTile(w, width, height, streetViewErrorTileStyle)
		return
	}

	var headingCenter, pitchCenter, fovW, fovH float64
	if q.Get("zoom") != "" {
		headingCenter, pitchCenter, fovW, fovH = streetViewTileAngles(q)
	} else {
		// Supertile.
		headingCenter, pitchCenter, fovW, fovH = 0, 0, 180, 180
	}

	ctx := context.Background()
	cacheKey := reprojectTileCacheKeyPrefix + hashStrings(q.Get("output"), loc.Encode(), q.Get("zoom"), q.Get("x"), q.Get("y"), fmt.Sprint(width), fmt.Sprint(height))
	if cached, err := runtimeCacheClient.Get(ctx, cacheKey).Result(); err == nil {
		log.Printf("cbk2.google.com reproject: %s from %s -> cache hit", q.Get("output"), realIP(r))
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte(cached))
		return
	}

	writeAndCache := func(img image.Image, logSuffix string) {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
			log.Printf("cbk2.google.com reproject: jpeg encode failed: %v", err)
			writeErrorTile(w, width, height, streetViewErrorTileStyle)
			return
		}
		log.Printf("cbk2.google.com reproject: %s from %s -> %s (%d bytes)", q.Get("output"), realIP(r), logSuffix, buf.Len())
		if err := runtimeCacheClient.Set(ctx, cacheKey, buf.Bytes(), reprojectTileCacheTTL).Err(); err != nil {
			log.Printf("reproject tile cache: failed to store %s: %v", cacheKey, err)
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(buf.Bytes())
	}

	// Pure sky/ground - the street-level camera never photographed this
	// direction at all, so there's no point fetching anything.
	pitchLow := pitchCenter - fovH/2
	pitchHigh := pitchCenter + fovH/2
	if pitchLow >= skyPitchThresholdDeg || pitchHigh <= -skyPitchThresholdDeg {
		flat := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.Draw(flat, flat.Bounds(), &image.Uniform{C: skyFillColor}, image.Point{}, draw.Src)
		writeAndCache(flat, fmt.Sprintf("pure sky/ground region (pitch %.1f..%.1f), flat fill, no fetch needed", pitchLow, pitchHigh))
		return
	}

	const marginFactor = 1.15
	const sourceSize = 640

	nw := int(math.Ceil(fovW / streetViewMaxSourceFov))
	if nw < 1 {
		nw = 1
	}
	nh := int(math.Ceil(fovH / streetViewMaxSourceFov))
	if nh < 1 {
		nh = 1
	}

	var sources []streetViewSourcePhoto
	attemptedAnyCell := false
	for j := 0; j < nh; j++ {
		cellPitch := clampFloat(pitchCenter-fovH/2+fovH*(float64(j)+0.5)/float64(nh), -90, 90)
		if cellPitch >= skyPitchThresholdDeg || cellPitch <= -skyPitchThresholdDeg {
			// This slice of the tile is pure sky/ground - skip the fetch; the
			// per-pixel blending loop below flat-fills this region instead.
			continue
		}
		attemptedAnyCell = true
		cellFovH := fovH / float64(nh)
		for i := 0; i < nw; i++ {
			cellHeading := math.Mod(headingCenter-fovW/2+fovW*(float64(i)+0.5)/float64(nw)+360, 360)
			cellFovW := fovW / float64(nw)
			cellFov := clampFloat(math.Max(cellFovW, cellFovH)*marginFactor, 10, 120)

			srcQ := url.Values{}
			for k, v := range loc {
				srcQ[k] = v
			}
			srcQ.Set("size", fmt.Sprintf("%dx%d", sourceSize, sourceSize))
			srcQ.Set("heading", fmt.Sprintf("%.2f", cellHeading))
			srcQ.Set("pitch", fmt.Sprintf("%.2f", cellPitch))
			srcQ.Set("fov", fmt.Sprintf("%.2f", cellFov))
			if key := os.Getenv("GOOGLE_MAPS_API_KEY"); key != "" {
				srcQ.Set("key", key)
			}
			sourceURL := "https://maps.googleapis.com/maps/api/streetview?" + srcQ.Encode()

			body, _, err := bridgeUpstreamCached(sourceURL)
			if err != nil {
				log.Printf("cbk2.google.com reproject: %s from %s -> source photo failed (%v) at heading %.1f pitch %.1f, skipping", q.Get("output"), realIP(r), err, cellHeading, cellPitch)
				continue
			}
			srcImg, _, err := image.Decode(bytes.NewReader(body))
			if err != nil {
				log.Printf("cbk2.google.com reproject: %s from %s -> source photo decode failed (%v), skipping", q.Get("output"), realIP(r), err)
				continue
			}
			sources = append(sources, streetViewSourcePhoto{img: srcImg, headingDeg: cellHeading, pitchDeg: cellPitch, fovDeg: cellFov})
		}
	}

	if len(sources) == 0 {
		if !attemptedAnyCell {
			// Every cell this tile needed fell in the polar skip zone - this
			// tile is effectively all sky/ground even though its own full
			// pitch range didn't entirely clear the threshold above (e.g. a
			// single-cell tile, the common case, straddling the threshold).
			// Flat-fill rather than error, same as the fully-polar case.
			flat := image.NewRGBA(image.Rect(0, 0, width, height))
			draw.Draw(flat, flat.Bounds(), &image.Uniform{C: skyFillColor}, image.Point{}, draw.Src)
			writeAndCache(flat, "pure sky/ground region (all cells skipped), flat fill")
			return
		}
		log.Printf("cbk2.google.com reproject: %s from %s -> no source photos available, serving error tile %dx%d", q.Get("output"), realIP(r), width, height)
		writeErrorTile(w, width, height, streetViewErrorTileStyle)
		return
	}

	out := reprojectEquirectPatchMulti(sources, headingCenter, pitchCenter, fovW, fovH, width, height)
	writeAndCache(out, fmt.Sprintf("real Street View Static photo(s) (%d source(s)), reprojected", len(sources)))
}

// hashStrings is bridgeCacheKey's generic form - joins and hashes an
// arbitrary set of fields into one deterministic cache key component.
func hashStrings(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// reprojectEquirectPatchMulti resamples one or more rectilinear (gnomonic/
// perspective) source photos into a true equirectangular patch (pixel
// position linear in angle, not tan(angle)) spanning fovWDeg x fovHDeg
// degrees centered on (patchHeadingDeg, patchPitchDeg), at outW x outH
// pixels - the real sphere renderer expects this linear mapping, while a
// plain rectilinear photo (tan-based) produces the "tiny planet" warp seen
// on real hardware 2026-12-15 if served directly. For every output pixel,
// every source photo whose field of view actually reaches that real-world
// direction contributes a sample, standard camera/gnomonic projection
// (screen position = tan of the angle off that photo's own optical axis),
// weighted by how close to that photo's own center the sample falls - this
// feathers overlapping photos together smoothly across the seam between
// them instead of one abruptly cutting off where the next begins. A pixel
// no supplied photo's cone reaches (the polar cells reprojectStreetViewTile
// skipped fetching, or any small gap between non-exactly-tiling cones) is
// flat-filled with skyFillColor past skyPitchThresholdDeg, or black
// otherwise, as a last-resort fallback that should be rare in practice.
func reprojectEquirectPatchMulti(sources []streetViewSourcePhoto, patchHeadingDeg, patchPitchDeg, fovWDeg, fovHDeg float64, outW, outH int) *image.RGBA {
	out := image.NewRGBA(image.Rect(0, 0, outW, outH))
	deg2rad := math.Pi / 180

	type basis struct {
		forward, right, up [3]float64
		tanH, tanV         float64
		srcW, srcH         int
		img                image.Image
		bounds             image.Rectangle
	}
	bases := make([]basis, len(sources))
	for i, s := range sources {
		bounds := s.img.Bounds()
		srcW, srcH := bounds.Dx(), bounds.Dy()
		hFov0 := s.fovDeg * deg2rad
		vFov0 := 2 * math.Atan(math.Tan(hFov0/2)*float64(srcH)/float64(srcW))
		theta0 := s.headingDeg * deg2rad
		phi0 := s.pitchDeg * deg2rad
		forward := [3]float64{math.Cos(phi0) * math.Sin(theta0), math.Sin(phi0), math.Cos(phi0) * math.Cos(theta0)}
		right := [3]float64{math.Cos(theta0), 0, -math.Sin(theta0)}
		up := [3]float64{
			right[1]*forward[2] - right[2]*forward[1],
			right[2]*forward[0] - right[0]*forward[2],
			right[0]*forward[1] - right[1]*forward[0],
		}
		bases[i] = basis{forward: forward, right: right, up: up, tanH: math.Tan(hFov0 / 2), tanV: math.Tan(vFov0 / 2), srcW: srcW, srcH: srcH, img: s.img, bounds: bounds}
	}

	patchThetaC := patchHeadingDeg * deg2rad
	patchPhiC := patchPitchDeg * deg2rad
	halfFovW := fovWDeg * deg2rad / 2
	halfFovH := fovHDeg * deg2rad / 2
	skyThresholdRad := skyPitchThresholdDeg * deg2rad

	for py := 0; py < outH; py++ {
		v := 1 - 2*(float64(py)+0.5)/float64(outH)
		phi := patchPhiC + v*halfFovH
		for px := 0; px < outW; px++ {
			u := 2*(float64(px)+0.5)/float64(outW) - 1
			theta := patchThetaC + u*halfFovW

			// Past the threshold, skip real photo sampling entirely rather
			// than only falling back to it when no photo's cone happens to
			// reach here. A rectilinear photo degenerates badly this close
			// to a pole (every heading converges toward the same point),
			// and blending several of them there produces a visible
			// pinwheel/starburst seam pattern even for a tile that's only
			// partially this close to the pole, not just a fully polar one
			// - confirmed on real hardware 2026-12-15 looking straight down.
			if math.Abs(phi) >= skyThresholdRad {
				out.SetRGBA(px, py, skyFillColor)
				continue
			}

			d := [3]float64{math.Cos(phi) * math.Sin(theta), math.Sin(phi), math.Cos(phi) * math.Cos(theta)}

			var rSum, gSum, bSum, wSum float64
			for _, bs := range bases {
				lx := d[0]*bs.right[0] + d[1]*bs.right[1] + d[2]*bs.right[2]
				ly := d[0]*bs.up[0] + d[1]*bs.up[1] + d[2]*bs.up[2]
				lz := d[0]*bs.forward[0] + d[1]*bs.forward[1] + d[2]*bs.forward[2]
				if lz <= 0.01 {
					continue
				}
				sx := (lx / lz) / bs.tanH
				sy := (ly / lz) / bs.tanV
				if sx < -1 || sx > 1 || sy < -1 || sy > 1 {
					continue
				}
				weight := 1 - math.Max(math.Abs(sx), math.Abs(sy))
				if weight < 0.001 {
					weight = 0.001
				}
				spx := int((sx + 1) / 2 * float64(bs.srcW))
				spy := int((1 - sy) / 2 * float64(bs.srcH))
				if spx < 0 {
					spx = 0
				} else if spx >= bs.srcW {
					spx = bs.srcW - 1
				}
				if spy < 0 {
					spy = 0
				} else if spy >= bs.srcH {
					spy = bs.srcH - 1
				}
				r, g, b, _ := bs.img.At(bs.bounds.Min.X+spx, bs.bounds.Min.Y+spy).RGBA()
				rSum += float64(r>>8) * weight
				gSum += float64(g>>8) * weight
				bSum += float64(b>>8) * weight
				wSum += weight
			}

			if wSum > 0 {
				out.SetRGBA(px, py, color.RGBA{R: uint8(rSum / wSum), G: uint8(gSum / wSum), B: uint8(bSum / wSum), A: 0xff})
			} else {
				// No supplied photo's cone reached here despite being within
				// the sky threshold - a small gap between non-exactly-tiling
				// cones. Should be rare; black is an acceptable last resort.
				out.SetRGBA(px, py, color.RGBA{A: 0xff})
			}
		}
	}
	return out
}

// nativeStreetViewUserAgent identifies this bridge to
// streetviewpixels-pa.googleapis.com, the real internal tile backend behind
// Google's own web Maps frontend. Confirmed 2026-12-16: a bare/default
// User-Agent (e.g. curl's) gets a 403 PERMISSION_DENIED from this host - the
// same error this project originally took as proof the whole host was
// access-gated (see reconstructStreetViewTile's doc comment, written
// 2026-12-15) - but swapping in ANY identifying custom User-Agent string
// passes straight through to real argument validation (400
// INVALID_ARGUMENT on a bad/made-up panoid, not a permission error). This
// isn't a real auth gate, just a bot filter on generic/empty-looking
// clients; no API key, cookie, or other credential is involved.
const nativeStreetViewUserAgent = "PretendoBridge-WiiStreetU/1.0"

// streetViewLegacyMetadataLookup replicates the unauthenticated
// SingleImageSearch RPC WiiStreetU-Revival's plugin uses (see
// plugin/streetview.c's fetchMetadata, coordinate path) - needed because the
// documented Street View Static API's own pano_id (a different ID scheme -
// confirmed by testing) is rejected by
// streetviewpixels-pa.googleapis.com/v1/tile with 400 INVALID_ARGUMENT
// (confirmed 2026-12-16 against a real panoid, not just a guessed one - the
// two Google services use different pano ID schemes). Returns the raw
// response body; see parseStreetViewLegacyPanoInfo for the panoid/zoom-level
// extraction, and streetViewLegacyMetadataLookupCached for the Redis-cached
// entry point callers should actually use (this one hits the network every
// time).
func streetViewLegacyMetadataLookup(lat, lng float64, radius int) ([]byte, error) {
	post := fmt.Sprintf(
		`[["apiv3",null,null,null,"US"],[[null,null,%.6f,%.6f],%d],`+
			`[null,["en","en"],null,null,null,null,null,null,[2],null,[[[2,true,2]]]],`+
			`[[1,2,3,4,6,8,12],null,null,null,[],[]]]`,
		lat, lng, radius)
	ctx, cancel := context.WithTimeout(context.Background(), bridgeUpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://maps.googleapis.com/$rpc/google.internal.maps.mapsjs.v1.MapsJsInternalService/SingleImageSearch",
		strings.NewReader(post))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json+protobuf")
	req.Header.Set("User-Agent", nativeStreetViewUserAgent)
	resp, err := bridgeHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream status %d: %s", resp.StatusCode, string(body))
	}
	return body, nil
}

// streetViewLegacyMetadataLookupByID is streetViewLegacyMetadataLookup's
// counterpart for when the request already carries a real legacy panoid
// (e.g. re-requesting tiles for an already-resolved pano) rather than a
// lat/lng - same unauthenticated host, GET instead of POST, replicating
// plugin/streetview.c's fetchMetadata "id/" path.
func streetViewLegacyMetadataLookupByID(panoID string) ([]byte, error) {
	metaURL := "https://www.google.com/maps/photometa/v1?authuser=0&hl=en&gl=en&pb=" +
		"!1m4!1smaps_sv.tactile!11m2!2m1!1b1!2m2!1sen!2sen!3m3!1m2!1e2!2s" + url.QueryEscape(panoID) +
		"!4m54!1e1!1e2!1e3!1e4!1e5!1e6!1e8!1e12!2m1!1e1!4m1!1i48!5m0!6m0!9m36" +
		"!1m3!1e2!2b1!3e2!1m3!1e2!2b0!3e3!1m3!1e3!2b1!3e2!1m3!1e3!2b0!3e3" +
		"!1m3!1e8!2b0!3e3!1m3!1e1!2b0!3e3!1m3!1e4!2b0!3e3!1m3!1e10!2b1!3e2" +
		"!1m3!1e10!2b0!3e3!11m2!3m1!4b1"
	body, _, err := bridgeUpstreamCachedWithHeaders(metaURL, map[string]string{"User-Agent": nativeStreetViewUserAgent})
	return body, err
}

// streetViewLegacyPanoCacheKeyPrefix/streetViewLegacyMetadataLookupCached
// cache streetViewLegacyMetadataLookup's POST response in Redis the same way
// bridgeUpstreamCached does for a GET - it can't reuse that helper directly
// since the cache key there is derived from a GET URL, and this request's
// identity is its POST body (lat/lng/radius) instead.
const streetViewLegacyPanoCacheKeyPrefix = "wiistreetu:legacypano:"

func streetViewLegacyMetadataLookupCached(lat, lng float64, radius int) ([]byte, error) {
	ctx := context.Background()
	key := streetViewLegacyPanoCacheKeyPrefix + fmt.Sprintf("%.6f,%.6f,%d", lat, lng, radius)
	if cached, err := runtimeCacheClient.Get(ctx, key).Result(); err == nil {
		return []byte(cached), nil
	}
	body, err := streetViewLegacyMetadataLookup(lat, lng, radius)
	if err != nil {
		return nil, err
	}
	if err := runtimeCacheClient.Set(ctx, key, body, bridgeCacheTTL).Err(); err != nil {
		log.Printf("legacy pano cache: failed to store %s: %v", key, err)
	}
	return body, nil
}

// streetViewLegacyPanoInfo is what reconstructStreetViewTile and
// handleStreetViewMetaStub need from the unauthenticated legacy metadata
// lookups above: the real panoid (in the ID scheme
// streetviewpixels-pa.googleapis.com actually accepts) plus its real
// per-zoom-level image/tile size, so the synthetic metadata this stub serves
// can describe the pano's REAL tile grid - letting the client's own later
// zoom/x/y tile requests map 1:1 onto fetchNativeStreetViewTile with no
// translation needed, unlike the old reprojection path's synthetic
// power-of-two grid (streetViewTileAngles), which never matched a real
// pano's actual capture resolution.
type streetViewLegacyPanoInfo struct {
	PanoID      string
	ZoomLevels  int
	ImageWidth  int
	ImageHeight int
	TileWidth   int
	TileHeight  int

	// Zoom0Width/Zoom0Height are the real image size at zoom level 0 - the
	// single zoom=0,x=0,y=0 tile fetchNativeStreetViewTile returns is padded
	// out to the full TileWidth x TileHeight square with black (confirmed
	// 2026-12-16: a 208x416 zoom-0 image came back as a 512x512 JPEG), so
	// nativeStreetViewTileOrSupertile's supertile path needs these to crop
	// the real content out before resizing.
	Zoom0Width, Zoom0Height int

	// Links are the panoramas directly walkable from this one - each a
	// real neighbor panoid plus the compass yaw (degrees) MargeFile04.js's
	// arrow-overlay renderer (_redrawArrowsByJSON) and dash-move logic
	// (_calcDashMode) need, see extractStreetViewLinks.
	Links []streetViewLegacyLink

	// Lat/Lng are the pano's own real captured position (entry[5][0][1][0][2],
	// [3] - same array this file already reads neighbor positions from in
	// extractStreetViewLinks) - needed so a by-panoid metadata request (e.g.
	// the client walking from one pano to a Links neighbor, which has no ll
	// of its own) can still report a real position instead of handleStreetViewMetaStub's
	// "0,0" fallback.
	Lat, Lng float64

	// ImageDate is the pano's own real capture date ("YYYY-MM"), or "" if
	// extractStreetViewImageDate couldn't find it - see its doc comment.
	ImageDate string

	// PanoYawDeg/TiltYawDeg/TiltPitchDeg are the pano's own real capture
	// orientation - see extractStreetViewOrientation's doc comment.
	// HasOrientation is false (all three left zero) if that extraction
	// failed, same "don't fabricate a value" convention as ImageDate.
	PanoYawDeg, TiltYawDeg, TiltPitchDeg float64
	HasOrientation                      bool

	// Copyright overrides handleStreetViewMetaStub's default "(c) Google"
	// attribution - only set for an offlineStreetViewPanos entry, since that
	// imagery isn't Google's own. Left "" for every live-resolved pano.
	Copyright string
}

// streetViewLegacyLink mirrors the {panoId, yawDeg, scene} shape the real
// recovered client reads off each cbk metadata response's Links array -
// confirmed by grepping MargeFile03/04/05.js for "link." field accesses
// (link.panoId, link.yawDeg, link.scene).
type streetViewLegacyLink struct {
	PanoID string
	YawDeg float64
}

// parseStreetViewLegacyPanoInfo extracts streetViewLegacyPanoInfo from a raw
// response of either streetViewLegacyMetadataLookup(Cached) or
// streetViewLegacyMetadataLookupByID. Both are an unlabeled, undocumented
// nested JSON array (no public schema) with slightly different wrapping -
// the by-ID response carries a ")]}'" XSSI-protection prefix the RPC
// response doesn't, and its pano entry sits one level deeper - but both
// converge on the same inner shape once unwrapped, confirmed empirically
// 2026-12-16 against a real pano (zoom levels 0..5, sizes from 208x416 up to
// 6656x13312, tile size 512x512):
//
//	entry[1]    = [2, panoID]
//	entry[2][3]    = [levels, tileSize] pair
//	entry[2][3][0] = per-zoom-level [[w,h]] entries, one per zoom level
//	entry[2][3][1] = [tileWidth, tileHeight]
// filterLinks controls whether neighboring links get their own recursive
// validity check (filterValidStreetViewLinks, which itself calls back into
// streetViewPanoIDIsReal for each neighbor). Pass false for a validity-only
// probe (e.g. from streetViewPanoIDIsReal itself, checking whether panoID
// resolves at all): Street View's neighbor graph is naturally cyclic (A's
// neighbor list includes B, B's includes A, ...), and recursing into it
// created genuine circular waits - A's validation blocked on B's, B's
// blocked on A's - that no amount of de-duplicating identical concurrent
// requests for the same panoID could fix, since A and B are different keys
// each legitimately waiting on the other. Confirmed 2026-12-18. Only the
// top-level metadata fetch that actually serves a pano's links to a client
// needs filterLinks=true.
func parseStreetViewLegacyPanoInfo(body []byte, filterLinks bool) (*streetViewLegacyPanoInfo, error) {
	body = bytes.TrimPrefix(bytes.TrimSpace(body), []byte(")]}'"))

	var root []interface{}
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	isPanoEntry := func(v interface{}) ([]interface{}, bool) {
		entry, ok := v.([]interface{})
		if !ok || len(entry) < 3 {
			return nil, false
		}
		panoField, ok := jsonArrIdx(entry, 1)
		if !ok {
			return nil, false
		}
		panoIDVal, ok := jsonArrIdx(panoField, 1)
		if !ok {
			return nil, false
		}
		if _, ok := panoIDVal.(string); !ok {
			return nil, false
		}
		return entry, true
	}

	var entry []interface{}
	var ok bool
	// The RPC (coords/sphere) response has the pano entry at root[1]
	// directly; the by-ID response wraps it one level deeper at root[1][0].
	if v, found := jsonArrIdx(root, 1); found {
		if entry, ok = isPanoEntry(v); !ok {
			if inner, found := jsonArrIdx(v, 0); found {
				entry, ok = isPanoEntry(inner)
			}
		}
	}
	if !ok {
		return nil, fmt.Errorf("no pano entry found in response")
	}

	panoField, _ := jsonArrIdx(entry, 1)
	panoIDVal, _ := jsonArrIdx(panoField, 1)
	panoID := panoIDVal.(string)
	if panoID == "" {
		return nil, fmt.Errorf("empty panoid")
	}

	sizeField, ok := jsonArrIdx(entry, 2)
	if !ok {
		return nil, fmt.Errorf("no size field")
	}
	// sizeField[3] is itself a [levels, tileSize] pair, not two separate
	// sizeField elements - confirmed 2026-12-16 against a real response
	// after an initial by-eye miscount of the nesting depth.
	sizePair, ok := jsonArrIdx(sizeField, 3)
	if !ok {
		return nil, fmt.Errorf("no level/tile size pair")
	}
	levelsVal, ok := jsonArrIdx(sizePair, 0)
	if !ok {
		return nil, fmt.Errorf("no zoom level sizes")
	}
	levels, ok := levelsVal.([]interface{})
	if !ok || len(levels) == 0 {
		return nil, fmt.Errorf("empty zoom level sizes")
	}
	tileVal, ok := jsonArrIdx(sizePair, 1)
	if !ok {
		return nil, fmt.Errorf("no tile size field")
	}
	tileH, tileW, ok := parseHWPair(tileVal)
	if !ok {
		return nil, fmt.Errorf("bad tile size")
	}
	lastLevel, ok := jsonArrIdx(levels[len(levels)-1], 0)
	if !ok {
		return nil, fmt.Errorf("bad last zoom level entry")
	}
	imgH, imgW, ok := parseHWPair(lastLevel)
	if !ok {
		return nil, fmt.Errorf("bad image size")
	}
	firstLevel, ok := jsonArrIdx(levels[0], 0)
	if !ok {
		return nil, fmt.Errorf("bad first zoom level entry")
	}
	zoom0H, zoom0W, ok := parseHWPair(firstLevel)
	if !ok {
		return nil, fmt.Errorf("bad zoom-0 image size")
	}

	lat, lng := extractStreetViewPosition(entry)
	panoYaw, tiltYaw, tiltPitch, hasOrientation := extractStreetViewOrientation(entry)

	links := extractStreetViewLinks(entry)
	if filterLinks {
		links = filterValidStreetViewLinks(links)
	}

	return &streetViewLegacyPanoInfo{
		PanoID:         panoID,
		ZoomLevels:     len(levels),
		ImageWidth:     imgW,
		ImageHeight:    imgH,
		TileWidth:      tileW,
		TileHeight:     tileH,
		Zoom0Width:     zoom0W,
		Zoom0Height:    zoom0H,
		Links:          links,
		Lat:            lat,
		Lng:            lng,
		ImageDate:      extractStreetViewImageDate(entry),
		PanoYawDeg:     panoYaw,
		TiltYawDeg:     tiltYaw,
		TiltPitchDeg:   tiltPitch,
		HasOrientation: hasOrientation,
	}, nil
}

// extractStreetViewPosition reads a pano entry's own real captured lat/lng -
// entry[5][0][1][0][2],[3] (the same position array extractStreetViewLinks
// reads from each neighbor, just one level shallower since this is the
// entry's own position, not a neighbor's). Returns 0,0 if missing/malformed
// rather than erroring - position is a nice-to-have for the metadata
// response, not required for tile serving.
func extractStreetViewPosition(entry []interface{}) (lat, lng float64) {
	e5, ok := jsonArrIdx(entry, 5)
	if !ok {
		return 0, 0
	}
	e50, ok := jsonArrIdx(e5, 0)
	if !ok {
		return 0, 0
	}
	posWrap, ok := jsonArrIdx(e50, 1)
	if !ok {
		return 0, 0
	}
	pos, ok := jsonArrIdx(posWrap, 0)
	if !ok {
		return 0, 0
	}
	latVal, ok := jsonArrIdx(pos, 2)
	if !ok {
		return 0, 0
	}
	lngVal, ok := jsonArrIdx(pos, 3)
	if !ok {
		return 0, 0
	}
	latF, ok1 := latVal.(float64)
	lngF, ok2 := lngVal.(float64)
	if !ok1 || !ok2 {
		return 0, 0
	}
	return latF, lngF
}

// extractStreetViewImageDate pulls the real capture date out of a parsed
// pano entry - confirmed 2026-12-18 against a real response:
//
//	entry[6][7] = [year, month]
//
// Returns "" (not a guess) if this entry doesn't have the expected shape, so
// callers fall back to their own default rather than serving a fabricated
// date.
func extractStreetViewImageDate(entry []interface{}) string {
	e6, ok := jsonArrIdx(entry, 6)
	if !ok {
		return ""
	}
	dateVal, ok := jsonArrIdx(e6, 7)
	if !ok {
		return ""
	}
	yearVal, ok := jsonArrIdx(dateVal, 0)
	if !ok {
		return ""
	}
	monthVal, ok := jsonArrIdx(dateVal, 1)
	if !ok {
		return ""
	}
	year, ok1 := yearVal.(float64)
	month, ok2 := monthVal.(float64)
	if !ok1 || !ok2 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d", int(year), int(month))
}

// extractStreetViewOrientation pulls a pano's own real capture
// orientation - heading/pitch/roll, confirmed 2026-12-18 against a real
// response at entry[5][0][1][2] = [heading, pitchRaw, roll] (independently
// confirmed against the streetlevel Python library's parser, which reads
// this exact path for the same undocumented endpoint) - and converts it to
// the historical cbk Projection field shapes
// (pano_yaw_deg/tilt_yaw_deg/tilt_pitch_deg) SvModel._adjustPanoramaTiles
// reads directly off the metadata response and passes straight to the
// native sphere renderer's setPanoTiltParams. These were never populated
// before (always the Go zero value), so the renderer always rotated the
// panorama image itself as if its heading were 0 - independent of (and
// NOT a fix to) the separate, already-correct real link/arrow headings
// extractStreetViewLinks reads elsewhere; this only corrects the image's
// own rotation, which is why a mismatch could show up as "the line doesn't
// match the image" - the line (arrow) was already right, the image
// underneath it wasn't.
//
// pitchRaw is "raw" because its own zero point is 90 (level), not 0 -
// streetlevel's own parser computes real pitch as 90-pitchRaw, which this
// mirrors; roll passes straight through unconverted, matching
// streetlevel's own roll field.
func extractStreetViewOrientation(entry []interface{}) (yawDeg, tiltYawDeg, tiltPitchDeg float64, ok bool) {
	e5, ok := jsonArrIdx(entry, 5)
	if !ok {
		return 0, 0, 0, false
	}
	e50, ok := jsonArrIdx(e5, 0)
	if !ok {
		return 0, 0, 0, false
	}
	posWrap, ok := jsonArrIdx(e50, 1)
	if !ok {
		return 0, 0, 0, false
	}
	orientation, ok := jsonArrIdx(posWrap, 2)
	if !ok {
		return 0, 0, 0, false
	}
	headingVal, ok := jsonArrIdx(orientation, 0)
	if !ok {
		return 0, 0, 0, false
	}
	pitchRawVal, ok := jsonArrIdx(orientation, 1)
	if !ok {
		return 0, 0, 0, false
	}
	rollVal, ok := jsonArrIdx(orientation, 2)
	if !ok {
		return 0, 0, 0, false
	}
	heading, ok1 := headingVal.(float64)
	pitchRaw, ok2 := pitchRawVal.(float64)
	roll, ok3 := rollVal.(float64)
	if !ok1 || !ok2 || !ok3 {
		return 0, 0, 0, false
	}
	return heading, roll, 90 - pitchRaw, true
}

// extractStreetViewLinks pulls the walkable-neighbor Links array out of a
// parsed pano entry (see parseStreetViewLegacyPanoInfo), confirmed
// 2026-12-16 against a real response:
//
//	entry[5][0][3][0]    = neighbors, each [[2, panoID], ..., position...]
//	entry[5][0][6]       = connections, each [neighborIndex, [_,_,_,yawDeg]]
//
// Only some neighbors are real walkable connections (most "scout" entries
// here are just other nearby panos in the same capture cluster, not
// necessarily ones with a walk arrow) - connections is the authoritative
// list, indexing into neighbors by position. Any entry that doesn't fit
// this exact shape is skipped rather than erroring the whole lookup - a
// pano with no links at all (a dead end) is a normal, valid case.
func extractStreetViewLinks(entry []interface{}) []streetViewLegacyLink {
	e5, ok := jsonArrIdx(entry, 5)
	if !ok {
		return nil
	}
	e50, ok := jsonArrIdx(e5, 0)
	if !ok {
		return nil
	}
	neighborsWrap, ok := jsonArrIdx(e50, 3)
	if !ok {
		return nil
	}
	neighborsVal, ok := jsonArrIdx(neighborsWrap, 0)
	if !ok {
		return nil
	}
	neighbors, ok := neighborsVal.([]interface{})
	if !ok {
		return nil
	}
	connectionsVal, ok := jsonArrIdx(e50, 6)
	if !ok {
		return nil
	}
	connections, ok := connectionsVal.([]interface{})
	if !ok {
		return nil
	}

	var links []streetViewLegacyLink
	for _, c := range connections {
		neighborIdxVal, ok := jsonArrIdx(c, 0)
		if !ok {
			continue
		}
		neighborIdxF, ok := neighborIdxVal.(float64)
		if !ok {
			continue
		}
		neighbor, ok := jsonArrIdx(neighbors, int(neighborIdxF))
		if !ok {
			continue
		}
		neighborPanoField, ok := jsonArrIdx(neighbor, 0)
		if !ok {
			continue
		}
		neighborPanoIDVal, ok := jsonArrIdx(neighborPanoField, 1)
		if !ok {
			continue
		}
		neighborPanoID, ok := neighborPanoIDVal.(string)
		if !ok || neighborPanoID == "" {
			continue
		}
		yawField, ok := jsonArrIdx(c, 1)
		if !ok {
			continue
		}
		yawVal, ok := jsonArrIdx(yawField, 3)
		if !ok {
			continue
		}
		yaw, ok := yawVal.(float64)
		if !ok {
			continue
		}
		links = append(links, streetViewLegacyLink{PanoID: neighborPanoID, YawDeg: yaw})
	}
	return links
}

// filterValidStreetViewLinks drops any link whose target panoID doesn't
// resolve to real Street View content - same streetViewPanoIDIsReal cache
// filterStreetViewSpots uses for data.json, so this only pays a real network
// cost the first time a given link is ever seen. Google's own neighbor list
// for a pano can include IDs that no longer have real tile data behind them
// (confirmed 2026-12-18 at a dense real-world intersection - Shibuya
// Crossing, Tokyo - where one of four listed links pointed at a
// metadata-only stub with no tile/zoom info at all); walking into one of
// those appeared as a "trapped" spot, since that one direction silently led
// nowhere while the others worked fine.
func filterValidStreetViewLinks(links []streetViewLegacyLink) []streetViewLegacyLink {
	if len(links) == 0 {
		return links
	}
	keep := make([]bool, len(links))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, link := range links {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, panoID string) {
			defer wg.Done()
			defer func() { <-sem }()
			keep[i] = streetViewPanoIDIsReal(panoID)
		}(i, link.PanoID)
	}
	wg.Wait()

	out := make([]streetViewLegacyLink, 0, len(links))
	for i, link := range links {
		if keep[i] {
			out = append(out, link)
		}
	}
	return out
}

// jsonArrIdx indexes into a decoded (json.Unmarshal'd into interface{})
// JSON array, used throughout parseStreetViewLegacyPanoInfo and
// extractStreetViewLinks to navigate the legacy metadata response's
// unlabeled nested array shape.
func jsonArrIdx(a interface{}, i int) (interface{}, bool) {
	arr, ok := a.([]interface{})
	if !ok || i < 0 || i >= len(arr) {
		return nil, false
	}
	return arr[i], true
}

// parseHWPair reads a [height, width] pair - confirmed 2026-12-16 against a
// real response's per-zoom-level sizes (each level's first number doubles
// into the second: [208,416], [416,832], ... - consistent with an
// equirectangular pano, always 2x as wide as tall, not the other way
// around).
func parseHWPair(v interface{}) (h, w int, ok bool) {
	arr, ok := v.([]interface{})
	if !ok || len(arr) < 2 {
		return 0, 0, false
	}
	hf, ok1 := arr[0].(float64)
	wf, ok2 := arr[1].(float64)
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return int(hf), int(wf), true
}

// resolveStreetViewLegacyPanoInfo resolves a cbk request's panoid/ll to a
// real streetViewLegacyPanoInfo - by panoid directly if the request already
// has one (re-requesting tiles for an already-resolved pano), otherwise by
// lat/lng (a fresh location load).
func resolveStreetViewLegacyPanoInfo(q url.Values) (*streetViewLegacyPanoInfo, error) {
	if panoID := q.Get("panoid"); panoID != "" {
		if info, ok := offlineStreetViewPanos[panoID]; ok {
			return info, nil
		}
		body, err := streetViewLegacyMetadataLookupByID(panoID)
		if err != nil {
			return nil, err
		}
		return parseStreetViewLegacyPanoInfo(body, true)
	}
	if ll := q.Get("ll"); ll != "" {
		latStr, lngStr, ok := strings.Cut(ll, ",")
		if !ok {
			return nil, fmt.Errorf("malformed ll %q", ll)
		}
		lat, err1 := strconv.ParseFloat(latStr, 64)
		lng, err2 := strconv.ParseFloat(lngStr, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("malformed ll %q", ll)
		}
		body, err := streetViewLegacyMetadataLookupCached(lat, lng, 150)
		if err != nil {
			return nil, err
		}
		return parseStreetViewLegacyPanoInfo(body, true)
	}
	return nil, fmt.Errorf("no location in request")
}

// handleDebugStreetViewNativeMeta is a raw-response inspection endpoint for
// streetViewLegacyMetadataLookup - internal-only, temporary, used to locate
// the panoid field in the RPC's response shape before writing a real parser.
func handleDebugStreetViewNativeMeta(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if panoID := q.Get("panoid"); panoID != "" {
		body, err := streetViewLegacyMetadataLookupByID(panoID)
		if err != nil {
			http.Error(w, fmt.Sprintf("legacy metadata by-id lookup failed: %v", err), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(body)
		return
	}
	ll := q.Get("ll")
	lat, lng, ok := strings.Cut(ll, ",")
	if !ok {
		http.Error(w, "need ll=lat,lng", http.StatusBadRequest)
		return
	}
	latF, err1 := strconv.ParseFloat(lat, 64)
	lngF, err2 := strconv.ParseFloat(lng, 64)
	if err1 != nil || err2 != nil {
		http.Error(w, "bad ll", http.StatusBadRequest)
		return
	}
	radius := 150
	if r := q.Get("radius"); r != "" {
		if n, err := strconv.Atoi(r); err == nil {
			radius = n
		}
	}
	body, err := streetViewLegacyMetadataLookup(latF, lngF, radius)
	if err != nil {
		http.Error(w, fmt.Sprintf("legacy metadata lookup failed: %v", err), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(body)
}

// nativeStreetViewTileOrSupertile is reconstructStreetViewTile's primary
// path for tile/supertile requests - see that function's doc comment.
// Returns ok=false (never writes to w) on any failure, letting the caller
// fall back to reprojectStreetViewTile.
func nativeStreetViewTileOrSupertile(q url.Values, width, height int) ([]byte, string, bool) {
	info, err := resolveStreetViewLegacyPanoInfo(q)
	if err != nil {
		log.Printf("native streetview: resolve pano info failed: %v", err)
		return nil, "", false
	}

	if q.Get("zoom") == "" {
		// Supertile: the real cbk protocol's lowest-detail whole-panorama
		// overview. The native backend has no dedicated equivalent, but its
		// own zoom=0 tile already covers the whole sphere in one image - crop
		// it to its real Zoom0Width x Zoom0Height (the backend pads the
		// returned JPEG out to a full TileWidth x TileHeight square with
		// black - see streetViewLegacyPanoInfo's doc comment) and resize that
		// to the requested dimensions.
		body, ok := offlineStreetViewTile(info.PanoID, 0, 0, 0)
		if !ok {
			var err error
			body, _, err = fetchNativeStreetViewTile(info.PanoID, 0, 0, 0)
			if err != nil {
				log.Printf("native streetview: supertile fetch failed: %v", err)
				return nil, "", false
			}
		}
		resized, err := cropAndResizeJPEGBytes(body, info.Zoom0Width, info.Zoom0Height, width, height)
		if err != nil {
			log.Printf("native streetview: supertile crop/resize failed: %v", err)
			return nil, "", false
		}
		return resized, "image/jpeg", true
	}

	zoom, zerr := strconv.Atoi(q.Get("zoom"))
	x, _ := strconv.Atoi(q.Get("x"))
	y, _ := strconv.Atoi(q.Get("y"))
	if zerr != nil || zoom < 0 || zoom >= info.ZoomLevels {
		log.Printf("native streetview: zoom %q out of range (pano %s has %d levels)", q.Get("zoom"), info.PanoID, info.ZoomLevels)
		return nil, "", false
	}
	if body, ok := offlineStreetViewTile(info.PanoID, zoom, x, y); ok {
		return body, "image/jpeg", true
	}
	body, contentType, err := fetchNativeStreetViewTile(info.PanoID, zoom, x, y)
	if err != nil {
		log.Printf("native streetview: tile fetch failed: %v", err)
		return nil, "", false
	}
	return body, contentType, true
}

// cropAndResizeJPEGBytes decodes an image, crops it to its top-left
// cropW x cropH (the real content area - see
// streetViewLegacyPanoInfo.Zoom0Width/Zoom0Height's doc comment for why a
// crop is needed before resizing), then resizes (simple nearest-neighbor -
// this is only used for the supertile overview, where resampling quality
// doesn't matter) to width x height, returning a fresh JPEG.
func cropAndResizeJPEGBytes(body []byte, cropW, cropH, width, height int) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	sw, sh := bounds.Dx(), bounds.Dy()
	if cropW > 0 && cropW < sw {
		sw = cropW
	}
	if cropH > 0 && cropH < sh {
		sh = cropH
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	for py := 0; py < height; py++ {
		sy := bounds.Min.Y + py*sh/height
		for px := 0; px < width; px++ {
			sx := bounds.Min.X + px*sw/width
			dst.Set(px, py, src.At(sx, sy))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fetchNativeStreetViewTile fetches a REAL, unmodified Street View tile
// directly from Google's own internal tile backend - the same native
// equirectangular grid format and projection the game's sphere renderer
// (MargeFile03/04.js) was built to consume, so (unlike
// reprojectStreetViewTile) no resampling/reprojection is needed at all; see
// nativeStreetViewUserAgent's doc comment for why this works with no
// credentials. This is reconstructStreetViewTile's primary path now (see its
// doc comment); reprojectStreetViewTile is kept only as a fallback for when
// a location has no coverage resolvable this way.
func fetchNativeStreetViewTile(panoID string, zoom, x, y int) ([]byte, string, error) {
	v := url.Values{}
	v.Set("cb_client", "maps_sv.tactile")
	v.Set("panoid", panoID)
	v.Set("zoom", strconv.Itoa(zoom))
	v.Set("x", strconv.Itoa(x))
	v.Set("y", strconv.Itoa(y))
	return fetchNativeStreetViewPixelsURL("https://streetviewpixels-pa.googleapis.com/v1/tile?" + v.Encode())
}

// fetchNativeStreetViewThumbnail is a diagnostic sibling of
// fetchNativeStreetViewTile hitting /v1/thumbnail instead of /v1/tile - used
// to tell apart "this panoid is rejected by this host entirely" from
// "something about the /v1/tile params specifically is wrong", since
// thumbnail takes a yaw/pitch/size instead of zoom/x/y.
func fetchNativeStreetViewThumbnail(panoID string, width, height int) ([]byte, string, error) {
	v := url.Values{}
	v.Set("cb_client", "maps_sv.tactile")
	v.Set("panoid", panoID)
	v.Set("w", strconv.Itoa(width))
	v.Set("h", strconv.Itoa(height))
	v.Set("yaw", "0")
	v.Set("pitch", "0")
	return fetchNativeStreetViewPixelsURL("https://streetviewpixels-pa.googleapis.com/v1/thumbnail?" + v.Encode())
}

// fetchNativeStreetViewPixelsURL fetches and caches (bridgeCacheTTL, same as
// every other real-upstream bridge call in this file) a
// streetviewpixels-pa.googleapis.com URL with nativeStreetViewUserAgent set.
func fetchNativeStreetViewPixelsURL(upstreamURL string) ([]byte, string, error) {
	body, contentType, err := bridgeUpstreamCachedWithHeaders(upstreamURL, map[string]string{"User-Agent": nativeStreetViewUserAgent})
	if err != nil {
		log.Printf("native streetview pixels: %s -> %v", upstreamURL, err)
		return nil, "", err
	}
	return body, contentType, nil
}

// handleDebugStreetViewNativeTile is an internal-only diagnostic endpoint
// for the native tile fetch path, independent of reconstructStreetViewTile's
// own real/reprojection fallback logic. Accepts the same panoid/ll +
// zoom/x/y params as a real cbk tile request; resolves ll to a panoid via
// resolveStreetViewLegacyPanoInfo first if no panoid was given directly.
func handleDebugStreetViewNativeTile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	panoID := q.Get("panoid")
	if panoID == "" {
		info, err := resolveStreetViewLegacyPanoInfo(q)
		if err != nil {
			http.Error(w, fmt.Sprintf("metadata lookup failed: %v", err), http.StatusBadGateway)
			return
		}
		panoID = info.PanoID
	}
	var body []byte
	var contentType string
	var err error
	if q.Get("mode") == "thumbnail" {
		body, contentType, err = fetchNativeStreetViewThumbnail(panoID, 300, 200)
	} else {
		zoom, _ := strconv.Atoi(q.Get("zoom"))
		x, _ := strconv.Atoi(q.Get("x"))
		y, _ := strconv.Atoi(q.Get("y"))
		body, contentType, err = fetchNativeStreetViewTile(panoID, zoom, x, y)
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("native tile fetch failed (panoid=%s): %v", panoID, err), http.StatusBadGateway)
		return
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("X-Resolved-PanoID", panoID)
	w.Write(body)
}

// bridgeOrErrorTile tries the real cbk2.google.com upstream for an
// image-type output (only "overlay" uses this now - tile/supertile/
// thumbnail get real reconstruction instead, see reconstructStreetViewTile)
// and falls back to a fully transparent tile if the real request fails,
// which it always does - cbk2.google.com's overlay route is just as
// permanently dead as its tile route (confirmed 2026-12-15, same generic
// 404 either way). overlay is a route-arrows/lane-markings layer painted
// over the base tile, concentrated on the ground - a black-background
// "Error!" tile (see streetViewErrorTileStyle) looked jarring there,
// especially looking straight down, since it was never meant to be the
// only thing on screen. A transparent tile just leaves the real
// reconstructed ground tile underneath visible with no decoration on it,
// which is a much smaller loss than the route arrows themselves.
func bridgeOrErrorTile(w http.ResponseWriter, r *http.Request, width, height int) {
	upstreamURL := "https://cbk2.google.com/cbk?" + cbkBridgeQuery(r.URL.Query())
	if body, contentType, err := bridgeUpstreamCached(upstreamURL); err == nil {
		log.Printf("cbk2.google.com bridge: %s from %s -> real upstream (%d bytes)", r.URL.Query().Get("output"), realIP(r), len(body))
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.Write(body)
		return
	} else {
		log.Printf("cbk2.google.com bridge: %s from %s -> upstream failed (%v), serving transparent tile %dx%d", r.URL.Query().Get("output"), realIP(r), err, width, height)
	}
	writeTransparentTile(w, width, height)
}

// writeTransparentTile answers with a fully transparent PNG of the given
// size - see bridgeOrErrorTile's doc comment for why overlay specifically
// wants invisible rather than an error caption.
func writeTransparentTile(w http.ResponseWriter, width, height int) {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	w.Header().Set("Content-Type", "image/png")
	png.Encode(w, img)
}

// cbkPanoramaMeta mirrors just the fields SvModel/_onLoadJson and the
// sphere/tile loaders in MargeFile03.js/MargeFile04.js actually read off a
// real "output=json" response - see handleStreetViewStub's doc comment.
type cbkPanoramaMeta struct {
	Location struct {
		PanoID               string  `json:"panoId"`
		ZoomLevels           int     `json:"zoomLevels"`
		Lat                  string  `json:"lat"`
		Lng                  string  `json:"lng"`
		OriginalLat          string  `json:"original_lat"`
		OriginalLng          string  `json:"original_lng"`
		Description          string  `json:"description"`
		Region               string  `json:"region"`
		Country              string  `json:"country"`
		BestViewDirectionDeg float64 `json:"best_view_direction_deg"`
	} `json:"Location"`
	Links      []cbkLink `json:"Links"`
	Projection struct {
		ProjectionType string  `json:"projection_type"`
		PanoYawDeg     float64 `json:"pano_yaw_deg"`
		TiltYawDeg     float64 `json:"tilt_yaw_deg"`
		TiltPitchDeg   float64 `json:"tilt_pitch_deg"`
	} `json:"Projection"`
	Data struct {
		ImageWidth  int    `json:"image_width"`
		ImageHeight int    `json:"image_height"`
		TileWidth   int    `json:"tile_width"`
		TileHeight  int    `json:"tile_height"`
		Copyright   string `json:"copyright"`
		ImageDate   string `json:"image_date"`
		Scene       int    `json:"scene"`
	} `json:"Data"`
}

// cbkLink is one entry of cbkPanoramaMeta.Links - field names match what
// MargeFile03/04/05.js read directly off each array element (link.panoId,
// link.yawDeg, link.scene - confirmed via grep against the recovered
// client), matching the existing panoId/pano_id-style naming convention
// elsewhere in cbkPanoramaMeta.
type cbkLink struct {
	PanoID      string  `json:"panoId"`
	YawDeg      float64 `json:"yawDeg"`
	Scene       int     `json:"scene"`
	Description string  `json:"description"`
}

// cbkFallbackPanoID is used when a request has neither "panoid" nor "ll" -
// SvModel._jsonCache.set keys on Location.panoId, so it must never be empty.
const cbkFallbackPanoID = "wiistreetu-stub-pano-0"

// handleStreetViewMetaStub answers cbk2.google.com's output=json metadata
// request. It prefers the REAL resolved pano - panoid, zoom level count, and
// native image/tile dimensions - from resolveStreetViewLegacyPanoInfo, so
// that the client's own later zoom/x/y tile requests map 1:1 onto
// fetchNativeStreetViewTile's real tile grid with no translation needed (see
// reconstructStreetViewTile). If that resolution fails for any reason (no
// coverage at this location, upstream hiccup, ...), this falls back to the
// synthetic placeholder metadata this stub always used to serve, same as
// before - reconstructStreetViewTile's own reprojection fallback still
// handles tiles for that case.
func handleStreetViewMetaStub(w http.ResponseWriter, q url.Values) {
	var meta cbkPanoramaMeta
	meta.Links = []cbkLink{}

	info, resolveErr := resolveStreetViewLegacyPanoInfo(q)
	if err := resolveErr; err == nil {
		meta.Location.PanoID = info.PanoID
		meta.Location.ZoomLevels = info.ZoomLevels
		meta.Data.ImageWidth = info.ImageWidth
		meta.Data.ImageHeight = info.ImageHeight
		meta.Data.TileWidth = info.TileWidth
		meta.Data.TileHeight = info.TileHeight
		meta.Data.Copyright = "(c) Google"
		if info.Copyright != "" {
			meta.Data.Copyright = info.Copyright
		}
		meta.Data.ImageDate = info.ImageDate
		if info.HasOrientation {
			meta.Projection.PanoYawDeg = info.PanoYawDeg
			meta.Projection.TiltYawDeg = info.TiltYawDeg
			meta.Projection.TiltPitchDeg = info.TiltPitchDeg
			// No separate "best direction to look" value has been found in
			// the real response - the pano's own capture heading is a
			// reasonable stand-in (looking the way the capture camera
			// faced), certainly better than the implicit "due north" a
			// left-at-zero value would mean.
			meta.Location.BestViewDirectionDeg = info.PanoYawDeg
		}
		for _, link := range info.Links {
			meta.Links = append(meta.Links, cbkLink{PanoID: link.PanoID, YawDeg: link.YawDeg})
		}
	} else {
		log.Printf("cbk2.google.com stub: real pano resolution failed (%v), serving synthetic metadata", err)
		meta.Location.PanoID = q.Get("panoid")
		if meta.Location.PanoID == "" {
			meta.Location.PanoID = cbkFallbackPanoID
		}
		meta.Location.ZoomLevels = cbkStreetViewZoomLevels
		meta.Data.ImageWidth = cbkStreetViewImageWidth
		meta.Data.ImageHeight = cbkStreetViewImageHeight
		meta.Data.TileWidth = cbkStreetViewTileSize
		meta.Data.TileHeight = cbkStreetViewTileSize
		meta.Data.Copyright = "(c) Revivetendo"
	}

	if ll := q.Get("ll"); ll != "" {
		if lat, lng, ok := strings.Cut(ll, ","); ok {
			meta.Location.Lat, meta.Location.OriginalLat = lat, lat
			meta.Location.Lng, meta.Location.OriginalLng = lng, lng
		}
	} else if resolveErr == nil && (info.Lat != 0 || info.Lng != 0) {
		lat, lng := fmt.Sprintf("%.6f", info.Lat), fmt.Sprintf("%.6f", info.Lng)
		meta.Location.Lat, meta.Location.OriginalLat = lat, lat
		meta.Location.Lng, meta.Location.OriginalLng = lng, lng
	} else {
		meta.Location.Lat, meta.Location.OriginalLat = "0", "0"
		meta.Location.Lng, meta.Location.OriginalLng = "0", "0"
	}
	meta.Projection.ProjectionType = "spherical"
	// extractStreetViewImageDate (above) already set the real capture date
	// whenever it resolved - this is only a last-resort fallback for the
	// synthetic-metadata path or a real pano whose response didn't have the
	// expected date shape, matching cbkStreetViewImageWidth/Height's own
	// fixed placeholder values right above.
	if meta.Data.ImageDate == "" {
		meta.Data.ImageDate = "2013-01"
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(meta); err != nil {
		log.Printf("cbk2.google.com stub: json encode failed: %v", err)
	}
}

// wiiStreetUDiagIndexKey/wiiStreetUDiagEntryPrefix: a Redis sorted set
// (score=unix seconds, member=entry ID) indexing JSON blobs stored one-per-key
// so each can carry its own TTL - see wiiStreetUDiagRetention's doc comment.
const (
	wiiStreetUDiagIndexKey    = "wiistreetu:diag:idx"
	wiiStreetUDiagEntryPrefix = "wiistreetu:diag:entry:"
)

// wiiStreetUDiagRetention is exactly 7 days: old entries not only expire
// individually (each entry key's own Redis TTL) but are also actively pruned
// from the index on every write and every read, so a listing never shows an
// ID whose entry already expired out from under it.
const wiiStreetUDiagRetention = 7 * 24 * time.Hour

// wiiStreetUDiagEntry is the wire format both the diagnostic shim (see
// wiistreetu-server/diag-shim.js) posts and relay-admin's viewer reads back.
type wiiStreetUDiagEntry struct {
	Time    time.Time `json:"time"`
	IP      string    `json:"ip"`
	Level   string    `json:"level"` // "error" (window.onerror) or "log" (console.log)
	Message string    `json:"message"`
}

const wiiStreetUDiagMaxBody = 8 << 10 // one log line's worth - this is debugging, not a bulk sink

// handleWiiStreetUDiagLog receives client-side error/log reports from the
// temporary diag-shim.js prepended to MargeFile10.js while debugging why the
// real recovered client stalls after loading (2026-12-15) - see
// feedback/project memory once this is written up. Deliberately unauthenticated
// (the console can't authenticate) and deliberately narrow: fixed 7-day
// retention, no query params, no per-client identity beyond source IP. Viewing
// is relay-admin-only - see that service's wiistreetu-diag page.
func handleWiiStreetUDiagLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, wiiStreetUDiagMaxBody+1))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if len(body) > wiiStreetUDiagMaxBody {
		body = body[:wiiStreetUDiagMaxBody]
	}

	level := r.URL.Query().Get("level")
	if level != "error" && level != "log" {
		level = "log"
	}

	entry := wiiStreetUDiagEntry{
		Time:    time.Now().UTC(),
		IP:      realIP(r),
		Level:   level,
		Message: string(body),
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		http.Error(w, "encode error", http.StatusInternalServerError)
		return
	}

	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		http.Error(w, "id error", http.StatusInternalServerError)
		return
	}
	id := hex.EncodeToString(idBytes)

	ctx := context.Background()
	entryKey := wiiStreetUDiagEntryPrefix + id
	if err := runtimeCacheClient.Set(ctx, entryKey, payload, wiiStreetUDiagRetention).Err(); err != nil {
		log.Printf("wiistreetu diag log: redis set failed: %v", err)
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	runtimeCacheClient.ZAdd(ctx, wiiStreetUDiagIndexKey, redis.Z{Score: float64(entry.Time.Unix()), Member: id})
	runtimeCacheClient.ZRemRangeByScore(ctx, wiiStreetUDiagIndexKey, "-inf",
		fmt.Sprintf("%d", time.Now().Add(-wiiStreetUDiagRetention).Unix()))

	w.WriteHeader(http.StatusNoContent)
}

// wiiStreetUDiagRecent returns up to limit entries, newest first, pruning any
// index member whose entry already expired (so retention is enforced on read
// too, not just relying on write-time cleanup catching everything). Used by
// relay-admin's viewer - see that service's wiistreetu-diag page.
func wiiStreetUDiagRecent(ctx context.Context, limit int64) ([]wiiStreetUDiagEntry, error) {
	cutoff := fmt.Sprintf("%d", time.Now().Add(-wiiStreetUDiagRetention).Unix())
	runtimeCacheClient.ZRemRangeByScore(ctx, wiiStreetUDiagIndexKey, "-inf", cutoff)

	ids, err := runtimeCacheClient.ZRevRange(ctx, wiiStreetUDiagIndexKey, 0, limit-1).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = wiiStreetUDiagEntryPrefix + id
	}
	vals, err := runtimeCacheClient.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}

	entries := make([]wiiStreetUDiagEntry, 0, len(vals))
	for _, v := range vals {
		s, ok := v.(string)
		if !ok {
			continue // already expired between ZRevRange and MGet
		}
		var e wiiStreetUDiagEntry
		if err := json.Unmarshal([]byte(s), &e); err != nil {
			continue
		}
		entries = append(entries, e)
	}
	return entries, nil
}
