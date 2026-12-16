package main

// --- Samurai (3DS eShop catalog) as a video platform ---
//
// The eShop app (mint) reads its whole catalog from samurai: telops (top-screen
// ticker), news, directories (the home tiles), directory/<id> (a tile's
// contents) and movie/<id> (a video page). Nobody runs a real 3DS eShop any
// more, so instead of games we list videos: the eShop already has a native
// "movie" content type (ids 5004...) that its own player plays as a 400x240
// Mobiclip .moflex file. Directories are channels, movies are videos.
//
// mint asks for `_type=json`. Response shapes follow ReShop-3ds's MIT-licensed
// Metadata server (github.com/ReShop-3ds/Metadata), which got real consoles
// into the eShop with JSON in this notation (XML attributes become plain
// fields, repeated elements become arrays). The movie fields come from
// archived real responses (web.archive.org, samurai.ctr.shop.nintendo.net
// .../movie/50040000049382?shop_id=1): name, banner_url (400x168),
// thumbnail_url (120x88), files.file[] {format, movie_url, width, height,
// dimension, play_time_sec}. Directory icons were 102x76 on the 3DS.
//
// The catalog lives in samuraiDir/catalog.json and is re-read on every
// request, so videos and channels can be added without a rebuild. Media files
// are served from samuraiDir/media at https://samurai.nicoch.net/media/....
//
// The Wii U eShop is different: it is a browser applet whose start page is
// https://ninja.wup.shop.nintendo.net/ninja/wood_index.html, which our Inkay
// fork rewrites to http://samurai.wup.shop.nicoch.net/ninja/wood_index.html
// (plain http, like upstream Inkay's allowlist entry; nginx proxies that port-80
// host here). Pretendo's own page there is just a wiiuErrorViewer
// "eShop is not available" script, so ours is an ordinary HTML page built from
// the same catalog, playing each video's .mp4 with <video>.

import (
	"encoding/json"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const samuraiDir = "/nico-pretendo-bridge/eshop-video"

type samuraiVideo struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Banner      string `json:"banner"`    // media path, 400x168 jpg
	Thumbnail   string `json:"thumbnail"` // media path, 120x88 jpg
	File        string `json:"file"`      // media path, .moflex
	MP4         string `json:"mp4"`       // media path, H.264/AAC .mp4 for the Wii U page
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Dimension   string `json:"dimension"` // "2d" or "3d"
	Seconds     int    `json:"seconds"`
	New         bool   `json:"new"`
	// Uploader's download option (relay-admin videos_download.go): nil = not
	// downloadable, else mode "free" or "paid" with a price in coins.
	Download *struct {
		Mode  string `json:"mode"`
		Price int    `json:"price"`
	} `json:"download"`
}

// samuraiDownloadsDirID is the channel listing every downloadable video.
const samuraiDownloadsDirID = 9001

// samuraiDownloadsDirectory is the "Downloadable videos" channel, with its
// own green artwork (custom-tools/eshop-art; TV is red, Apps blue).
func samuraiDownloadsDirectory(c *samuraiCatalog) map[string]any {
	icon, banner := "i/downloads-channel-icon.jpg", "i/downloads-channel-banner.jpg"
	return map[string]any{
		"id": samuraiDownloadsDirID, "type": "normal", "standard": false, "new": true,
		"name": "Downloadable videos", "description": "Videos you can download to your Nintendo 3DS",
		"icon_url": samuraiMediaURL(icon), "icon_width": 102, "icon_height": 76,
		"banner_url": samuraiMediaURL(banner),
	}
}

type samuraiChannel struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Icon        string  `json:"icon"`   // media path, 102x76 jpg
	Banner      string  `json:"banner"` // media path, 400x168 jpg
	Videos      []int64 `json:"videos"`
	New         bool    `json:"new"`
}

type samuraiCatalog struct {
	Telops   []string         `json:"telops"`
	News     []samuraiNews    `json:"news"`
	About    string           `json:"about"`
	Channels []samuraiChannel `json:"channels"`
	Videos   []samuraiVideo   `json:"videos"`
	Apps     []samuraiApp     `json:"apps"` // homebrew titles, see eshop_apps.go
}

type samuraiNews struct {
	ID       int64  `json:"id"`
	Headline string `json:"headline"`
	Body     string `json:"body"`
	Date     string `json:"date"` // 2006-01-02
}

func loadSamuraiCatalog() (*samuraiCatalog, error) {
	raw, err := os.ReadFile(filepath.Join(samuraiDir, "catalog.json"))
	if err != nil {
		return nil, err
	}
	var c samuraiCatalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *samuraiCatalog) video(id int64) *samuraiVideo {
	for i := range c.Videos {
		if c.Videos[i].ID == id {
			return &c.Videos[i]
		}
	}
	return nil
}

func samuraiMediaURL(p string) string {
	if p == "" {
		return ""
	}
	return "https://samurai.nicoch.net/media/" + strings.TrimPrefix(p, "/")
}

// samuraiMovieJSON is one movie as samurai listed it, in both directory
// contents and movie/<id>.
func samuraiMovieJSON(v *samuraiVideo) map[string]any {
	w, h, dim := v.Width, v.Height, v.Dimension
	if w == 0 {
		w = 400
	}
	if h == 0 {
		h = 240
	}
	if dim == "" {
		dim = "2d"
	}
	m := map[string]any{
		"id":            v.ID,
		"new":           v.New,
		"name":          v.Name,
		"banner_url":    samuraiMediaURL(v.Banner),
		"thumbnail_url": samuraiMediaURL(v.Thumbnail),
		"files": map[string]any{"file": []any{map[string]any{
			"format":        "moflex",
			"movie_url":     samuraiMediaURL(v.File),
			"width":         w,
			"height":        h,
			"dimension":     dim,
			"play_time_sec": v.Seconds,
		}}},
	}
	if v.Description != "" {
		m["description"] = v.Description
	}
	return m
}

func handleSamurai(w http.ResponseWriter, r *http.Request) {
	ip := realIP(r)
	if strings.HasPrefix(r.URL.Path, "/media/") {
		serveSamuraiMedia(w, r)
		return
	}
	if r.URL.Path == "/addfunds/redeem" {
		handleAddFundsRedeem(w, r)
		return
	}
	log.Printf("samurai: %s %s from %s", r.Method, r.URL.RequestURI(), ip)

	// /samurai/ws/<country>/<endpoint...>
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[0] != "samurai" || parts[1] != "ws" {
		handleShopStub(w, r)
		return
	}
	endpoint := parts[3:]

	cat, err := loadSamuraiCatalog()
	if err != nil {
		log.Printf("samurai: catalog: %v", err)
		handleShopStub(w, r)
		return
	}

	var out any
	switch endpoint[0] {
	case "telops":
		telops := cat.Telops
		if telops == nil {
			telops = []string{}
		}
		out = map[string]any{"telops": map[string]any{"telop": telops, "length": len(telops)}}

	case "news":
		entries := []any{}
		for _, n := range cat.News {
			ts := time.Now().Unix()
			if t, err := time.Parse("2006-01-02", n.Date); err == nil {
				ts = t.Unix()
			}
			entries = append(entries, map[string]any{"id": n.ID, "headline": n.Headline, "description": n.Body, "date": ts})
		}
		out = map[string]any{"news": map[string]any{"news_entry": entries, "length": len(entries)}}

	case "languages":
		lang := r.URL.Query().Get("lang")
		if lang == "" {
			lang = "en"
		}
		out = map[string]any{"languages": map[string]any{"language": []any{map[string]any{"iso_code": lang, "name": "English"}}}}

	case "eshop_message":
		out = map[string]any{"text": map[string]any{"type": "html", "body": cat.About}}

	case "directories":
		dirs := []any{}
		for i, ch := range cat.Channels {
			dirs = append(dirs, map[string]any{
				"index":       i + 1,
				"id":          ch.ID,
				"type":        "normal",
				"standard":    false,
				"new":         ch.New,
				"name":        ch.Name,
				"icon_url":    samuraiMediaURL(ch.Icon),
				"icon_width":  102,
				"icon_height": 76,
				"banner_url":  samuraiMediaURL(ch.Banner),
				"description": ch.Description,
			})
		}
		if samuraiHasApps(cat, true) {
			d := samuraiDownloadsDirectory(cat)
			d["index"] = len(dirs) + 1
			dirs = append(dirs, d)
		}
		// Apps (community submissions) and Official Apps stay unlisted until
		// something is actually live on them - see appChannel()'s doc comment.
		if samuraiHasAppsInChannel(cat, "official") {
			d := samuraiOfficialAppsDirectory(cat)
			d["index"] = len(dirs) + 1
			dirs = append(dirs, d)
		}
		if samuraiHasAppsInChannel(cat, "community") {
			d := samuraiAppsDirectory(cat)
			d["index"] = len(dirs) + 1
			dirs = append(dirs, d)
		}
		if samuraiHasAppsInChannel(cat, "testing") {
			d := samuraiTestingDirectory(cat)
			d["index"] = len(dirs) + 1
			dirs = append(dirs, d)
		}
		out = map[string]any{"directories": map[string]any{"directory": dirs, "length": len(dirs), "catalog_id": 1}}

	case "directory":
		if len(endpoint) < 2 {
			break
		}
		id, _ := strconv.ParseInt(endpoint[1], 10, 64)
		// Downloadable videos: their installable titles (relay-admin builds one
		// per downloadable video, videos_titles.go), bought like apps.
		if id == samuraiDownloadsDirID && samuraiHasApps(cat, true) {
			out = samuraiTitlesDirectory(samuraiDownloadsDirectory(cat), cat, true, "")
			break
		}
		if id == samuraiAppsDirID && samuraiHasAppsInChannel(cat, "community") {
			out = samuraiAppsDirectoryContents(cat)
			break
		}
		if id == samuraiOfficialAppsDirID && samuraiHasAppsInChannel(cat, "official") {
			out = samuraiOfficialAppsDirectoryContents(cat)
			break
		}
		if id == samuraiTestingDirID && samuraiHasAppsInChannel(cat, "testing") {
			out = samuraiTestingDirectoryContents(cat)
			break
		}
		for _, ch := range cat.Channels {
			if ch.ID != id {
				continue
			}
			contents := []any{}
			for _, vid := range ch.Videos {
				if v := cat.video(vid); v != nil {
					contents = append(contents, map[string]any{"index": len(contents) + 1, "movie": samuraiMovieJSON(v)})
				}
			}
			out = map[string]any{"directory": map[string]any{
				"id":          ch.ID,
				"name":        ch.Name,
				"type":        "normal",
				"component":   "movie",
				"icon_url":    samuraiMediaURL(ch.Icon),
				"icon_width":  102,
				"icon_height": 76,
				"banner_url":  samuraiMediaURL(ch.Banner),
				"description": ch.Description,
				"contents":    map[string]any{"content": contents, "length": len(contents), "offset": 0, "total": len(contents)},
			}}
		}

	case "movie":
		if len(endpoint) < 2 {
			break
		}
		id, _ := strconv.ParseInt(endpoint[1], 10, 64)
		if v := cat.video(id); v != nil {
			out = map[string]any{"movie": samuraiMovieJSON(v)}
		}

	case "title":
		if len(endpoint) < 2 {
			break
		}
		id, _ := strconv.ParseInt(endpoint[1], 10, 64)
		if t := cat.titleByNSUID(id); t != nil {
			log.Printf("eshop apps: title page %d (%s) from %s", id, t.name(), ip)
			out = map[string]any{"title": samuraiShopTitleJSON(t, true)}
		}

	// Title lists: by id (title[]=…, the eShop looks up an update title this
	// way) or by our Homebrew genre (95, the search screen).
	case "titles":
		q := r.URL.Query()
		var list []any
		var ids []string
		for _, v := range append(q["title[]"], q["title"]...) {
			ids = append(ids, strings.Split(v, ",")...)
		}
		for _, s := range ids {
			id, _ := strconv.ParseInt(s, 10, 64)
			if t := cat.titleByNSUID(id); t != nil {
				list = append(list, samuraiShopTitleJSON(t, false))
			}
		}
		if len(ids) == 0 && q.Get("title_type") == "patch" {
			for _, t := range cat.shopTitles() {
				if t.IsUpdate {
					list = append(list, samuraiShopTitleJSON(t, false))
				}
			}
			if list == nil {
				list = []any{}
			}
		} else if len(ids) == 0 && strings.Contains(r.URL.RawQuery, "genre%5B%5D=95") {
			for i := range cat.Apps {
				list = append(list, samuraiShopTitleJSON(cat.Apps[i].baseTitle(), false))
			}
		}
		if list != nil {
			log.Printf("eshop apps: titles %s -> %d from %s", r.URL.RawQuery, len(list), ip)
			out = map[string]any{"titles": map[string]any{"title": list, "length": len(list), "offset": 0, "total": len(list)}}
		}

	// Search screen. Shapes from archived samurai.ctr.shop.nintendo.net XML (genres
	// 2022, searchcategory 2023, publishers 2024), attributes as JSON fields like the
	// rest of this file. One entry each: everything here is a video.
	case "genres":
		out = map[string]any{"genres": map[string]any{"genre": []any{map[string]any{"id": 94, "name": "Video"}}, "length": 1}}

	case "publishers":
		out = map[string]any{"publishers": map[string]any{"publisher": []any{map[string]any{"id": 1, "name": "Revivetendo"}}, "length": 1}}

	case "searchcategory":
		// Apps and their updates get a group of their own, like Nintendo's
		// eShop listed software updates under their own filter. The filter
		// params are ours (the eShop passes them back to "titles" as-is).
		out = map[string]any{"search_categories": map[string]any{"search_category_group": []any{
			map[string]any{
				"id":   3,
				"name": "Revivetendo TV",
				"search_category": []any{map[string]any{
					"id":     6,
					"name":   "All Videos",
					"params": map[string]any{"param": []any{map[string]any{"key": "genre[]", "value": "94"}}},
				}},
			},
			map[string]any{
				"id":   4,
				"name": "Revivetendo Apps",
				"search_category": []any{
					map[string]any{"id": 7, "name": "All Apps", "params": map[string]any{"param": []any{map[string]any{"key": "genre[]", "value": "95"}}}},
					map[string]any{"id": 8, "name": "Software Updates", "params": map[string]any{"param": []any{map[string]any{"key": "title_type", "value": "patch"}}}},
				},
			},
		}}}

	case "movies", "contents":
		contents := []any{}
		for i := range cat.Videos {
			contents = append(contents, map[string]any{"index": len(contents) + 1, "movie": samuraiMovieJSON(&cat.Videos[i])})
		}
		out = map[string]any{"contents": map[string]any{"content": contents, "length": len(contents), "offset": 0, "total": len(contents)}}
	}

	if out == nil {
		handleShopStub(w, r)
		return
	}
	body, _ := json.Marshal(out)
	w.Header().Set("Content-Type", ninjaContentType(r))
	w.Write(body)
}

// wiiuIndexPage is the applet's real entry point (wood_index.html, also
// served at "/"): a menu linking to the two sub-apps below. Startup/curtain
// dismissal (see wiiuShopPage's comment) happens here since this is always
// the first page the applet loads.
var wiiuIndexPage = template.Must(template.New("index").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Revivetendo</title>
<style>
body{margin:0;background:#141414;color:#fff;font-family:sans-serif}
#top{padding:16px 28px;background:#e2231a}
#top h1{margin:0;font-size:32px}
.menu{max-width:520px;margin:60px auto;padding:0 20px}
.menu a{display:block;background:#222;color:#fff;text-decoration:none;font-size:26px;padding:26px 24px;border-radius:10px;margin-bottom:18px}
.menu a:active{background:#333}
#close{position:fixed;top:16px;right:28px;font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a}
</style></head><body>
<div id="top"><h1>Revivetendo</h1></div>
<button id="close" onclick="closeApp()">Close</button>
<div class="menu">
<a href="/revivetendo-tv">Revivetendo TV</a>
<a href="/add-funds">Add Funds</a>
<a href="/balance">Balance</a>
</div>
<script>
function wood(obj,fn,args){try{if(obj&&obj[fn])obj[fn].apply(obj,args)}catch(e){}}
wood(window.wiiuBrowser,'endStartUp',[true]);
wood(window.wiiuCurtain,'close',[]);
wood(window.wiiuDialog,'hideLoading',[]);
wood(window.wiiuBrowser,'showLoadingIcon',[false]);
wiiuSound.playSoundByName('BGM_WAVE_BOOT_0', 3);
function closeApp(){if(window.wiiuBrowser&&wiiuBrowser.closeApplication){wiiuBrowser.closeApplication()}else{history.back()}}
</script></body></html>`))

// wiiuAddFundsPage is the gift-code redeem page: no native Add Funds parsing
// to match (that's the 3DS side, giftcodes.go's handleRedeemableCard) since
// this whole page is ours. Same X-TV-PID account check as the TV social
// features (samurai_social.go's tvViewer) backs the actual redeem.
var wiiuAddFundsPage = template.Must(template.New("addfunds").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Add Funds</title>
<style>
body{margin:0;background:#141414;color:#fff;font-family:sans-serif}
#top{display:-webkit-box;-webkit-box-align:center;padding:16px 28px;background:#e2231a}
#top h1{-webkit-box-flex:1;margin:0;font-size:32px}
#close{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a}
#home{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a;margin-right:10px;text-decoration:none;display:inline-block}
.box{max-width:520px;margin:60px auto;padding:0 28px}
.box h2{margin:0 0 16px;font-size:26px}
#rcode{width:100%;box-sizing:border-box;font-size:24px;padding:12px;border:0;border-radius:8px;text-transform:uppercase;letter-spacing:2px}
#rmsg{min-height:24px;font-size:18px;margin:14px 0;color:#ff8a80}
#rmsg.ok{color:#8aff9a}
.box button{font-size:20px;padding:12px 24px;border:0;border-radius:8px;background:#e2231a;color:#fff}
</style></head><body>
<div id="top"><h1>Add Funds</h1><a id="home" href="/">Menu</a><button id="close" onclick="closeApp()">Close</button></div>
<div class="box"><h2>Redeem a RevivetendoCoin Code</h2>
<input id="rcode" type="text" maxlength="19" placeholder="Enter your code">
<p id="rmsg"></p>
<button onclick="submitRedeem()">Redeem</button>
</div>
<script>
function wood(obj,fn,args){try{if(obj&&obj[fn])obj[fn].apply(obj,args)}catch(e){}}
wood(window.wiiuBrowser,'endStartUp',[true]);
wood(window.wiiuCurtain,'close',[]);
wood(window.wiiuDialog,'hideLoading',[]);
wood(window.wiiuBrowser,'showLoadingIcon',[false]);
function closeApp(){if(window.wiiuBrowser&&wiiuBrowser.closeApplication){wiiuBrowser.closeApplication()}else{history.back()}}
function $(i){return document.getElementById(i)}
var PID='';
try{if(window.wiiuNNA){var p=wiiuNNA.principalId;PID=String(typeof p==='function'?wiiuNNA.principalId():p)}}catch(e){}
function submitRedeem(){var c=$('rcode').value.replace(/^\s+|\s+$/g,'');if(!c)return;var x=new XMLHttpRequest();
x.open('POST','/ninja/redeem',true);x.setRequestHeader('X-TV-PID',PID);x.setRequestHeader('Content-Type','application/json');
x.onreadystatechange=function(){if(x.readyState!==4)return;var d={};try{d=JSON.parse(x.responseText)}catch(e){}
var m=$('rmsg');if(x.status===200){m.className='ok';m.textContent='Success! +'+d.coins+' coins (balance: '+d.balance+').';$('rcode').value=''}
else{m.className='';m.textContent=d.error||'Something went wrong, please try again.'}};
x.send(JSON.stringify({code:c}))}
</script></body></html>`))

// wiiuBalancePage shows the signed-in account's current RevivetendoCoin
// balance. Same X-TV-PID/tvViewer account check as Add Funds; the amount
// comes from /ninja/balance (handleWiiUShopBalance), which just calls the
// same walletBalance used everywhere else (main.go).
var wiiuBalancePage = template.Must(template.New("balance").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Balance</title>
<style>
body{margin:0;background:#141414;color:#fff;font-family:sans-serif}
#top{display:-webkit-box;-webkit-box-align:center;padding:16px 28px;background:#e2231a}
#top h1{-webkit-box-flex:1;margin:0;font-size:32px}
#close{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a}
#home{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a;margin-right:10px;text-decoration:none;display:inline-block}
.box{max-width:520px;margin:60px auto;padding:0 28px}
.box h2{margin:0 0 16px;font-size:26px}
#bamt{font-size:48px;font-weight:bold}
#bmsg{min-height:24px;font-size:18px;margin:14px 0;color:#ff8a80}
#hist h3{margin:28px 0 10px;font-size:20px;color:#ccc}
.h{border-top:1px solid #333;padding:10px 0;font-size:18px;display:-webkit-box;-webkit-box-align:center}
.h .reason{-webkit-box-flex:1;color:#ddd}
.h .date{color:#888;font-size:14px;margin-right:14px}
.h .delta{font-weight:bold;min-width:70px;text-align:right}
.h .delta.pos{color:#8aff9a}
.h .delta.neg{color:#ff8a80}
</style></head><body>
<div id="top"><h1>Balance</h1><a id="home" href="/">Menu</a><button id="close" onclick="closeApp()">Close</button></div>
<div class="box"><h2>Your RevivetendoCoin Balance</h2>
<div id="bamt">...</div>
<p id="bmsg"></p>
<div id="hist"><h3>Recent Activity</h3><div id="hlist"></div></div>
</div>
<script>
function wood(obj,fn,args){try{if(obj&&obj[fn])obj[fn].apply(obj,args)}catch(e){}}
wood(window.wiiuBrowser,'endStartUp',[true]);
wood(window.wiiuCurtain,'close',[]);
wood(window.wiiuDialog,'hideLoading',[]);
wood(window.wiiuBrowser,'showLoadingIcon',[false]);
function closeApp(){if(window.wiiuBrowser&&wiiuBrowser.closeApplication){wiiuBrowser.closeApplication()}else{history.back()}}
function $(i){return document.getElementById(i)}
var PID='';
try{if(window.wiiuNNA){var p=wiiuNNA.principalId;PID=String(typeof p==='function'?wiiuNNA.principalId():p)}}catch(e){}
var x=new XMLHttpRequest();x.open('GET','/ninja/balance',true);x.setRequestHeader('X-TV-PID',PID);
x.onreadystatechange=function(){if(x.readyState!==4)return;var d={};try{d=JSON.parse(x.responseText)}catch(e){}
if(x.status===200){$('bamt').textContent=d.balance+' coins';renderHist(d.history||[])}else{$('bamt').textContent='--';$('bmsg').textContent=d.error||'Something went wrong, please try again.'}};
x.send()
function renderHist(h){var l=$('hlist');l.innerHTML='';for(var i=0;i<h.length;i++){var e=h[i],row=document.createElement('div'),d=document.createElement('span'),r=document.createElement('span'),delta=document.createElement('span');
row.className='h';d.className='date';d.textContent=e.date;r.className='reason';r.textContent=e.reason;delta.className='delta '+(e.delta>=0?'pos':'neg');delta.textContent=(e.delta>=0?'+':'')+e.delta;
row.appendChild(d);row.appendChild(r);row.appendChild(delta);l.appendChild(row)}
if(!h.length){var n=document.createElement('div');n.className='h';n.textContent='No activity yet.';l.appendChild(n)}}
</script></body></html>`))

// wiiuWeightPage is EXPERIMENTAL (2026-12-15): a Balance Board diagnostic
// page. The real Wii U eShop browser's "wood" WebKit port (WiiU_NWF_1.9.5
// OSS, Source/WebKit/wiiu/WiiUExtensions/JSSystemEventDispatcher.cpp)
// confirms Balance Board support is wired into the browser's DOM event
// system: HasBalanceBoard()/BalanceBoardGetTGCWeight() etc. (LibPlatform's
// PlatformInput.h) are dispatched as window-level custom events with these
// exact literal type strings baked into the source - "BALANCE_BOARD_CONNECT",
// "BALANCE_BOARD_DISCONNECT", "BALANCEBOARD_READ" (channel 3, corrected/TGC
// weight as a single scalar), "BALANCEBOARD_READ0".."BALANCEBOARD_READ3"
// (per-channel raw+avg weight), "BALANCE_BOARD_BATTERYCHANGED". Every such
// event gets generic target/timestamp/type properties
// (JSObjectAddGenericEventData in JSExtensionUtils.cpp), but the exact
// property name the weight value itself is set under was NOT found in the
// available source (no WiiUScalarData/WiiUVector2Data->JS conversion site
// turned up outside JSSystemEventDispatcher.cpp itself) - so this page
// dumps every own-enumerable property of each received event with a for-in
// loop instead of assuming a field name, and logs the whole raw object to
// wii_weight_log (main.go) so nothing is lost. Needs a Balance Board synced
// and standing-ready BEFORE opening the eShop to mean anything.
var wiiuWeightPage = template.Must(template.New("weight").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Weight</title>
<style>
body{margin:0;background:#141414;color:#fff;font-family:sans-serif}
#top{display:-webkit-box;-webkit-box-align:center;padding:16px 28px;background:#e2231a}
#top h1{-webkit-box-flex:1;margin:0;font-size:32px}
#close{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a}
#home{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a;margin-right:10px;text-decoration:none;display:inline-block}
.box{max-width:700px;margin:40px auto;padding:0 28px}
.box h2{margin:0 0 10px;font-size:26px}
.box p.note{color:#aaa;font-size:15px}
#status{font-size:20px;margin:16px 0;color:#ff8a80}
#status.on{color:#8aff9a}
#dump{background:#222;border-radius:8px;padding:14px;font-family:monospace;font-size:15px;white-space:pre-wrap;min-height:60px}
#log{margin-top:20px}
.l{border-top:1px solid #333;padding:8px 0;font-size:15px;font-family:monospace;color:#ccc;white-space:pre-wrap;word-break:break-all}
</style></head><body>
<div id="top"><h1>Weight (experimental)</h1><a id="home" href="/">Menu</a><button id="close" onclick="closeApp()">Close</button></div>
<div class="box"><h2>Balance Board</h2>
<p class="note">You can sync the Balance Board while this page is open. If nothing happens after connecting, try standing fully off it for a few seconds, then on - calibration may need that. This page just dumps whatever the console's browser sends us - the exact reading field isn't confirmed yet.</p>
<div id="status">Waiting for a Balance Board event...</div>
<div id="dump">(nothing received yet)</div>
<div id="probe"></div>
<div id="log"></div>
</div>
<script>
function wood(obj,fn,args){try{if(obj&&obj[fn])obj[fn].apply(obj,args)}catch(e){}}
wood(window.wiiuBrowser,'endStartUp',[true]);
wood(window.wiiuCurtain,'close',[]);
wood(window.wiiuDialog,'hideLoading',[]);
wood(window.wiiuBrowser,'showLoadingIcon',[false]);
function closeApp(){if(window.wiiuBrowser&&wiiuBrowser.closeApplication){wiiuBrowser.closeApplication()}else{history.back()}}
function $(i){return document.getElementById(i)}
var PID='';
try{if(window.wiiuNNA){var p=wiiuNNA.principalId;PID=String(typeof p==='function'?wiiuNNA.principalId():p)}}catch(e){}
function dumpObj(e){var o={};for(var k in e){try{var v=e[k];o[k]=(typeof v==='function')?'[function]':v}catch(ex){}}return o}
function logLine(s){var l=$('log'),d=document.createElement('div');d.className='l';d.textContent=s;l.insertBefore(d,l.firstChild)}
function onConnect(){$('status').className='on';$('status').textContent='Balance Board connected.';logLine('connected')}
function onDisconnect(){$('status').className='';$('status').textContent='Balance Board disconnected.';logLine('disconnected')}
function onBattery(e){logLine('battery changed: '+JSON.stringify(dumpObj(e)))}
function onRead(e){var o=dumpObj(e);$('dump').textContent=JSON.stringify(o,null,2);logLine(JSON.stringify(o));
var x=new XMLHttpRequest();x.open('POST','/ninja/weight',true);x.setRequestHeader('X-TV-PID',PID);x.setRequestHeader('Content-Type','application/json');x.send(JSON.stringify(o))}

// Round 1 of this probe found: no global require(); window.wiiuDevice is
// real but is a title/ticket/SKU management API (existsTitle, getSKU etc,
// unrelated to input); window.wiiuBalanceBoard/wiiuBalanceboard don't
// exist; window.wiiu DOES exist matching the documented gamepad/remote/
// videoplayer/imageview shape (WiiUBrew wiki), but its dump ran off the
// right edge of the screen before an undocumented extra key (like
// "balanceboard") could be confirmed or ruled out - #log/#probe lines had
// no CSS wrapping. Round 2: list Object.keys() explicitly instead of a
// dump that can run off-screen, and also try wiiu.gamepad-style polling
// (an update() method call, not an event) on any candidate sub-object,
// since wiiu.gamepad itself is documented as poll-based (call update(),
// read properties back), not event-based - a balance board sub-object
// may well follow the same pattern instead of ever using the
// BALANCEBOARD_READ* events this page also still listens for.
function keysLine(label,obj){
	if(obj===undefined||obj===null)return label+' -> '+obj;
	var ks=[];for(var k in obj){ks.push(k)}
	return label+' -> '+typeof obj+', keys: ['+ks.join(', ')+']';
}
var probeLines=[];
probeLines.push(keysLine('window.wiiu',window.wiiu));
if(window.wiiu){
	// Round 1/2 only checked a handful of names and only window.wiiu's own
	// for-in enumeration at the top level - a non-enumerable property (set
	// via JSObjectSetProperty with kJSPropertyAttributeDontEnum) would be
	// invisible to for-in but still reachable by direct bracket access, so
	// check a much wider set of candidate names directly this round
	// (same shared engine everywhere per Nico - if it's anywhere, it may
	// just not be under a name/visibility this probe already tried).
	var subs=['gamepad','remote','balanceboard','balanceBoard','BalanceBoard','balance','scale','board','wiiFit','wiifit','weightScale','wbc','controller','Controller','pro','procontroller','videoplayer','imageview'];
	for(var s=0;s<subs.length;s++){
		if(window.wiiu[subs[s]]!==undefined){
			probeLines.push('  window.wiiu.'+subs[s]+keysLine('',window.wiiu[subs[s]]))
		}
	}
	// Also check whether gamepad/remote themselves hide an addEventListener
	// (possible non-enumerable method the earlier key dump wouldn't show).
	probeLines.push('  window.wiiu.gamepad.addEventListener: '+(typeof (window.wiiu.gamepad&&window.wiiu.gamepad.addEventListener)));
	probeLines.push('  window.wiiu.remote.addEventListener: '+(typeof (window.wiiu.remote&&window.wiiu.remote.addEventListener)));
}
probeLines.push(keysLine('window.wiiuDevice',window.wiiuDevice));
probeLines.push('typeof require: '+(typeof require));
probeLines.push('typeof window.addEventListener: '+(typeof window.addEventListener));
var topCandidates=['wiiuBalance','wiiuScale','wiiuWBC','wiiuWeight','wiiuController','wiiuGamepad','wiiuRemote','wiiuInput'];
for(var tc=0;tc<topCandidates.length;tc++){
	var tv=window[topCandidates[tc]];
	if(tv!==undefined)probeLines.push('  window.'+topCandidates[tc]+keysLine('',tv));
}
$('probe').innerHTML='<div style="margin-top:20px;font-size:15px;color:#aaa">Module probe (diagnostic):</div>';
for(var k=0;k<probeLines.length;k++){var d=document.createElement('div');d.className='l';d.textContent=probeLines[k];$('probe').appendChild(d)}

// Poll any wiiu.* sub-object that has an update() method (gamepad-style)
// and dump its full state each tick, in case a balance-board-shaped
// sub-object exists under a name this probe didn't guess.
if(window.wiiu){
	var pollNames=['gamepad','remote','balanceboard','balanceBoard','BalanceBoard','balance','scale','board','wiiFit','wiifit','weightScale','wbc'];
	for(var p=0;p<pollNames.length;p++){(function(name){
		var obj=window.wiiu[name];
		if(obj&&typeof obj.update==='function'){
			setInterval(function(){
				try{obj.update();logLine('wiiu.'+name+'.update() -> '+JSON.stringify(dumpObj(obj)))}catch(e){}
			},2000);
		}
	})(pollNames[p])}
}

// Also still listen for the native BALANCEBOARD_READ* DOM events in case
// they do reach window directly after all.
var evNames=['BALANCE_BOARD_CONNECT','BALANCE_BOARD_DISCONNECT','BALANCE_BOARD_BATTERYCHANGED','BALANCEBOARD_READ','BALANCEBOARD_READ0','BALANCEBOARD_READ1','BALANCEBOARD_READ2','BALANCEBOARD_READ3'];
var handlers={BALANCE_BOARD_CONNECT:onConnect,BALANCE_BOARD_DISCONNECT:onDisconnect,BALANCE_BOARD_BATTERYCHANGED:onBattery};
for(var n=0;n<evNames.length;n++){
	try{window.addEventListener(evNames[n],handlers[evNames[n]]||onRead)}catch(e){}
}
</script></body></html>`))

// wiiuShopPage is the Revivetendo TV video catalog, at /revivetendo-tv. The
// applet is an old WebKit (Safari 6 era), so the script sticks to ES5.
var wiiuShopPage = template.Must(template.New("wood").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Revivetendo TV</title>
<style>
body{margin:0;background:#141414;color:#fff;font-family:sans-serif}
#top{display:-webkit-box;-webkit-box-align:center;padding:16px 28px;background:#e2231a}
#top h1{-webkit-box-flex:1;margin:0;font-size:32px}
#close{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a}
#home{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#fff;color:#e2231a;margin-right:10px;text-decoration:none;display:inline-block}
#telop{padding:10px 28px;background:#222;color:#ccc;font-size:18px}
.ch h2{margin:24px 28px 12px;font-size:26px}
.row{padding:0 28px}
.v{display:inline-block;vertical-align:top;width:260px;margin:0 18px 18px 0;background:#222;border-radius:10px;overflow:hidden}
.v img{display:block;width:260px;height:109px;background:#333}
.v p{margin:8px 12px 12px;font-size:18px}
#player{display:none;position:fixed;top:0;left:0;right:0;bottom:0;background:#000;text-align:center;overflow-y:auto}
#player video{width:1280px;height:600px;max-width:100%;background:#000}
#player h2{margin:8px 0 0;font-size:24px}
#player .err{display:none;font-size:22px;color:#ff8a80}
#player #back{position:absolute;top:12px;right:12px;font-size:22px;padding:10px 22px;border:0;border-radius:8px}
.v .st{margin:-6px 12px 12px;font-size:15px;color:#aaa}
#social{display:none;text-align:left;max-width:900px;margin:12px auto 40px;padding:0 20px}
#social .bar{display:-webkit-box;-webkit-box-align:center;margin-bottom:14px}
#stats{-webkit-box-flex:1;font-size:20px;color:#ccc}
#social button{font-size:22px;padding:10px 22px;border:0;border-radius:8px;background:#333;color:#fff;margin-left:10px}
#social button.on{background:#e2231a}
.cform{display:-webkit-box;margin-bottom:10px}
#ctext{-webkit-box-flex:1;font-size:22px;padding:10px;border:0;border-radius:8px}
#smsg{color:#ff8a80;font-size:18px;min-height:22px;margin:4px 0 10px}
.c{border-top:1px solid #333;padding:10px 0;font-size:20px;word-wrap:break-word}
.c b{color:#fff}.c span{color:#888;font-size:16px;margin-left:8px}.c div{color:#ddd;margin-top:4px;white-space:pre-wrap}
</style></head><body>
<div id="top"><h1>Revivetendo TV</h1><a id="home" href="/">Menu</a><button id="close" onclick="closeApp()">Close</button></div>
{{range .Telops}}<div id="telop">{{.}}</div>{{end}}
{{range .Channels}}<div class="ch"><h2>{{.Name}}</h2><div class="row">
{{range .Videos}}<a class="v" href="#" onclick="play('{{.URL}}','{{.Name}}',{{.ID}},{{.Social}});return false"><img src="{{.Banner}}" alt=""><p>{{.Name}}</p>{{if .Social}}<p class="st">{{.Views}} views &middot; {{.Likes}} likes</p>{{end}}</a>{{end}}
</div></div>{{end}}
<div id="player"><video id="vid" controls onerror="vidErr()"></video><h2 id="vname"></h2><p id="verr" class="err">This video can't be loaded right now. Please try again later.</p><button id="back" onclick="stop()">Back</button>
<div id="social"><div class="bar"><span id="stats"></span><button id="like" onclick="like()">Like</button></div>
<div class="cform"><input id="ctext" type="text" maxlength="200" placeholder="Write a comment..."><button onclick="comment()">Post</button></div>
<p id="smsg"></p><div id="clist"></div></div></div>
<script>
// The applet (wood) keeps its loading screen up until the page ends startup.
// Unlike Miiverse, wood's endStartUp takes one argument (no-arg call throws
// "Arguments count is not match"); found by probing a real Wii U, 2026-10-09.
// wiiuCurtain is the TV cover ("Use the GamePad to input text"), not the
// loading screen: open() puts it up, close() takes it down, after which the TV
// mirrors the page and plays videos too (found on a real Wii U, 2026-10-10).
function wood(obj,fn,args){try{if(obj&&obj[fn])obj[fn].apply(obj,args)}catch(e){}}
wood(window.wiiuBrowser,'endStartUp',[true]);
wood(window.wiiuCurtain,'close',[]);
wood(window.wiiuDialog,'hideLoading',[]);
wood(window.wiiuBrowser,'showLoadingIcon',[false]);
wiiuSound.playSoundByName('BGM_WAVE_BOOT_0', 3);
function closeApp(){if(window.wiiuBrowser&&wiiuBrowser.closeApplication){wiiuBrowser.closeApplication()}else{history.back()}}
function vidErr(){document.getElementById('verr').style.display='block'}
function $(i){return document.getElementById(i)}
function play(u,n,id,social){$('verr').style.display='none';var v=$('vid');$('vname').textContent=n;$('player').style.display='block';$('player').scrollTop=0;v.src=u;v.play();
curID=id;$('social').style.display=social?'block':'none';$('clist').innerHTML='';$('stats').textContent='';$('smsg').textContent='';if(social)tvLoad()}
// Views, likes and comments (samurai_social.go). The server checks the
// account against this console's recent logins.
var curID=0,PID='';
try{if(window.wiiuNNA){var p=wiiuNNA.principalId;PID=String(typeof p==='function'?wiiuNNA.principalId():p)}}catch(e){}
function tvReq(method,path,body,cb){var x=new XMLHttpRequest();x.open(method,'/ninja/tv/'+path+'?id='+curID,true);x.setRequestHeader('X-TV-PID',PID);x.setRequestHeader('Content-Type','application/json');
x.onreadystatechange=function(){if(x.readyState!==4)return;var d={};try{d=JSON.parse(x.responseText)}catch(e){}if(x.status===200)cb(d);else $('smsg').textContent=d.error||'Something went wrong, please try again.'};x.send(body?JSON.stringify(body):null)}
function tvLoad(){tvReq('GET','video',null,tvRender)}
function tvRender(d){$('smsg').textContent='';$('stats').textContent=d.views+' views \u00b7 '+d.likes+' likes \u00b7 '+d.commentCount+' comments';
var b=$('like');b.textContent=d.liked?'Liked':'Like';b.className=d.liked?'on':'';
var l=$('clist');l.innerHTML='';for(var i=0;i<d.comments.length;i++){var c=d.comments[i],e=document.createElement('div'),h=document.createElement('b'),t=document.createElement('span'),m=document.createElement('div');
e.className='c';h.textContent=c.name||'?';t.textContent=c.date;m.textContent=c.body;e.appendChild(h);e.appendChild(t);e.appendChild(m);l.appendChild(e)}
if(!d.comments.length){var n=document.createElement('div');n.className='c';n.textContent='No comments yet.';l.appendChild(n)}}
function like(){tvReq('POST','like',{},tvRender)}
function comment(){var t=$('ctext').value.replace(/^\s+|\s+$/g,'');if(!t)return;tvReq('POST','comment',{body:t},function(d){$('ctext').value='';tvRender(d)})}
function stop(){var v=document.getElementById('vid');v.pause();v.removeAttribute('src');v.load();document.getElementById('player').style.display='none'}
</script></body></html>`))

// handleWiiUShop is the whole samurai.wup.shop.nicoch.net surface: an index
// page at "/" (and the applet's real entry point, wood_index.html) linking to
// the sub-apps, /revivetendo-tv (the video catalog), /add-funds (the
// gift-code redeem page) and /balance, plus their shared API/media endpoints.
func handleWiiUShop(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/media/") {
		serveSamuraiMedia(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/ninja/tv/") {
		handleTVAPI(w, r)
		return
	}
	if r.URL.Path == "/ninja/redeem" {
		handleWiiUShopRedeem(w, r)
		return
	}
	if r.URL.Path == "/ninja/balance" {
		handleWiiUShopBalance(w, r)
		return
	}
	if r.URL.Path == "/ninja/weight" {
		handleWiiUShopWeightLog(w, r)
		return
	}
	log.Printf("wiiu shop: %s %s from %s (UA %q)", r.Method, r.URL.RequestURI(), realIP(r), r.UserAgent())
	if r.URL.Path == "/add-funds" {
		handleWiiUAddFundsPage(w, r)
		return
	}
	if r.URL.Path == "/balance" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := wiiuBalancePage.Execute(w, nil); err != nil {
			log.Printf("wiiu shop: render balance: %v", err)
		}
		return
	}
	if r.URL.Path == "/weight" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := wiiuWeightPage.Execute(w, nil); err != nil {
			log.Printf("wiiu shop: render weight: %v", err)
		}
		return
	}
	if r.URL.Path == "/ninja/wood_index.html" || r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := wiiuIndexPage.Execute(w, nil); err != nil {
			log.Printf("wiiu shop: render index: %v", err)
		}
		return
	}
	if r.URL.Path != "/revivetendo-tv" {
		http.NotFound(w, r)
		return
	}
	cat, err := loadSamuraiCatalog()
	if err != nil {
		log.Printf("wiiu shop: catalog: %v", err)
		http.Error(w, "catalog unavailable", http.StatusServiceUnavailable)
		return
	}
	// Media links are relative to the host the page came from, so they keep
	// the page's own (http) scheme and stay inside the applet's allowlist.
	type pageVideo struct {
		Name, Banner, URL string
		ID                int64
		Social            bool // an upload: has views, likes and comments
		Views, Likes      int64
	}
	type pageChannel struct {
		Name   string
		Videos []pageVideo
	}
	data := struct {
		Telops   []string
		Channels []pageChannel
	}{Telops: cat.Telops}
	var uploads []int64
	for _, v := range cat.Videos {
		if id, ok := tvUploadID(v.ID); ok {
			uploads = append(uploads, id)
		}
	}
	stats := tvStatsFor(uploads)
	for _, ch := range cat.Channels {
		pc := pageChannel{Name: ch.Name}
		for _, id := range ch.Videos {
			if v := cat.video(id); v != nil && v.MP4 != "" {
				pv := pageVideo{Name: v.Name, Banner: "/media/" + v.Banner, URL: "/media/" + v.MP4, ID: v.ID}
				if uid, ok := tvUploadID(v.ID); ok {
					st := stats[uid]
					pv.Social, pv.Views, pv.Likes = true, st.Views, st.Likes
				}
				pc.Videos = append(pc.Videos, pv)
			}
		}
		if len(pc.Videos) > 0 {
			data.Channels = append(data.Channels, pc)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := wiiuShopPage.Execute(w, data); err != nil {
		log.Printf("wiiu shop: render: %v", err)
	}
}

func handleWiiUAddFundsPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := wiiuAddFundsPage.Execute(w, nil); err != nil {
		log.Printf("wiiu shop: render add-funds: %v", err)
	}
}

// handleWiiUShopRedeem backs the Add Funds page's redeem form. PID comes from
// the same X-TV-PID header/tvViewer check as the TV social features
// (samurai_social.go) - nothing Add-Funds-specific about that check, it just
// already does what's needed here: confirm the header's PID really is this
// console's signed-in account rather than trust it outright.
func handleWiiUShopRedeem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pid := tvViewer(r)
	if pid <= 0 {
		tvJSON(w, http.StatusUnauthorized, map[string]string{"error": "Please sign in on this console first."})
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "Bad request."})
		return
	}
	res, err := giftCodeRedeem(uint32(pid), body.Code)
	switch err {
	case nil:
		log.Printf("wiiu redeem: PID %d redeemed code, +%d coins, balance=%d", pid, res.Coins, res.Balance)
		tvJSON(w, http.StatusOK, map[string]any{"coins": res.Coins, "balance": res.Balance})
	case giftCodeErrUsed:
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "This code has already been redeemed."})
	case giftCodeErrNotFound:
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "That code isn't recognized."})
	default:
		log.Printf("wiiu redeem: PID %d code %q: %v", pid, body.Code, err)
		tvJSON(w, http.StatusInternalServerError, map[string]string{"error": "Something went wrong, please try again."})
	}
}

// handleAddFundsRedeem backs the native "Revivetendo Add Funds" 3DS app
// (custom-tools/addfunds-app), built 2026-12-15 to replace the real eShop's
// Add Funds flow: coin crediting there always worked, but the console shows
// a generic 009-2001 on the next screen (nim's own generic/malformed-JSON
// code, unrelated to Add Funds specifically - see the eshop_apps.go/
// giftcodes.go history). A plain native app has no equivalent native
// result-code path to get wrong.
//
// Unlike the Wii U page, this app has no NNA-identity JS global to read a
// PID from (no X-TV-PID), so it relies purely on fetchRealPID (main.go) -
// the same IP-based account lookup every other NEX/eShop call on this
// console already resolves against (ip_pid_cache / pidCache), since by the
// time a player opens this app their console has already done other
// authenticated Pretendo network activity this session.
func handleAddFundsRedeem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pid := fetchRealPID(r)
	if pid == 0 {
		tvJSON(w, http.StatusUnauthorized, map[string]string{"error": "Could not identify your account. Please go online once (e.g. open the eShop) and try again."})
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "Bad request."})
		return
	}
	res, err := giftCodeRedeem(pid, body.Code)
	switch err {
	case nil:
		log.Printf("addfunds app: PID %d redeemed code, +%d coins, balance=%d", pid, res.Coins, res.Balance)
		tvJSON(w, http.StatusOK, map[string]any{"coins": res.Coins, "balance": res.Balance})
	case giftCodeErrUsed:
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "This code has already been redeemed."})
	case giftCodeErrNotFound:
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "That code isn't recognized."})
	default:
		log.Printf("addfunds app: PID %d code %q: %v", pid, body.Code, err)
		tvJSON(w, http.StatusInternalServerError, map[string]string{"error": "Something went wrong, please try again."})
	}
}

// handleWiiUShopBalance backs the Balance page. Same X-TV-PID/tvViewer
// account check as redeem above; walletBalance is the same one used
// everywhere else in account-proxy (main.go).
func handleWiiUShopBalance(w http.ResponseWriter, r *http.Request) {
	pid := tvViewer(r)
	if pid <= 0 {
		tvJSON(w, http.StatusUnauthorized, map[string]string{"error": "Please sign in on this console first."})
		return
	}
	type histEntry struct {
		Date   string `json:"date"`
		Reason string `json:"reason"`
		Delta  int    `json:"delta"`
	}
	var history []histEntry
	// Same coin_ledger query/shape as the web dashboard's own spending history
	// (relay-admin/patreon.go's myPatreonHandler), queried directly since
	// account-proxy already owns this table.
	rows, err := db.Query(`SELECT delta, reason, created_at FROM coin_ledger WHERE pid = $1 ORDER BY id DESC LIMIT 20`, pid)
	if err != nil {
		log.Printf("wiiu balance: history for %d: %v", pid, err)
	} else {
		defer rows.Close()
		for rows.Next() {
			var e histEntry
			var createdAt time.Time
			if rows.Scan(&e.Delta, &e.Reason, &createdAt) == nil {
				e.Date = createdAt.Format("Jan 2 15:04")
				history = append(history, e)
			}
		}
	}
	tvJSON(w, http.StatusOK, map[string]any{"balance": walletBalance(uint32(pid)), "history": history})
}

// handleWiiUShopWeightLog backs the experimental Weight page (see
// wiiuWeightPage's doc comment): logs whatever raw object the page's
// for-in dump of a BALANCEBOARD_READ* event captured, as-is, into
// wii_weight_log for later inspection once the real field name is found.
func handleWiiUShopWeightLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pid := tvViewer(r)
	if pid <= 0 {
		tvJSON(w, http.StatusUnauthorized, map[string]string{"error": "Please sign in on this console first."})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
	if err != nil || !json.Valid(raw) {
		tvJSON(w, http.StatusBadRequest, map[string]string{"error": "Bad request."})
		return
	}
	if _, err := db.Exec(`INSERT INTO wii_weight_log(pid, raw) VALUES($1, $2)`, pid, raw); err != nil {
		log.Printf("wiiu weight: log for %d: %v", pid, err)
		tvJSON(w, http.StatusInternalServerError, map[string]string{"error": "Something went wrong, please try again."})
		return
	}
	tvJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Uploaded videos (relay-admin/videos*.go) are listed in the catalog as
// u/{id}/{file} and stored in S3 as videos/{id}/{file} in a private bucket;
// the consoles can't reach Exoscale themselves, so they are streamed through
// here, and only while the catalog lists them (videos in review stay private).
const samuraiVideoBucket = "revivetendo-tv"

var (
	samuraiS3Once   sync.Once
	samuraiS3Client *minio.Client
	samuraiUploadRe = regexp.MustCompile(`^/u/([0-9]+)/(video\.moflex|video\.mp4|thumb\.jpg|banner\.jpg)$`)
)

func samuraiS3() *minio.Client {
	samuraiS3Once.Do(func() {
		if s3Endpoint == "" || s3AccessKey == "" {
			return
		}
		c, err := minio.New(s3Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s3AccessKey, s3SecretKey, ""), Region: s3Region, Secure: true})
		if err != nil {
			log.Printf("samurai: S3 client: %v", err)
			return
		}
		samuraiS3Client = c
	})
	return samuraiS3Client
}

// samuraiListed reports whether the catalog points at media path p (e.g. "u/7/video.mp4").
func samuraiListed(p string) bool {
	cat, err := loadSamuraiCatalog()
	if err != nil {
		return false
	}
	for _, v := range cat.Videos {
		if v.File == p || v.MP4 == p || v.Thumbnail == p || v.Banner == p {
			return true
		}
	}
	return false
}

func samuraiContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".mp4":
		return "video/mp4"
	}
	return "application/octet-stream"
}

type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

func serveSamuraiUpload(w http.ResponseWriter, r *http.Request, rel string, m []string) {
	if !samuraiListed(strings.TrimPrefix(rel, "/")) {
		http.NotFound(w, r)
		return
	}
	if m[2] == "video.moflex" || m[2] == "video.mp4" {
		tvCountView(r, m[1])
		// How fast the console really receives the video: a stream it can't
		// download faster than its bitrate stutters whatever the encoding.
		cw := &countingWriter{ResponseWriter: w}
		w = cw
		start := time.Now()
		defer func() {
			d := time.Since(start).Seconds()
			if d > 0 && cw.n > 0 {
				log.Printf("samurai media: sent %s %.1f MB in %.1fs = %.0f kbps to %s", rel, float64(cw.n)/1048576, d, float64(cw.n)*8/1000/d, realIP(r))
			}
		}()
	}
	w.Header().Set("Content-Type", samuraiContentType(m[2]))
	// A conversion that never reached S3 (no S3 configured) is still local.
	if f, err := os.Open(filepath.Join(samuraiDir, "submissions", m[1], m[2])); err == nil {
		defer f.Close()
		if st, err := f.Stat(); err == nil {
			http.ServeContent(w, r, "", st.ModTime(), f)
			return
		}
	}
	c := samuraiS3()
	if c == nil {
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	obj, err := c.GetObject(r.Context(), samuraiVideoBucket, "videos/"+m[1]+"/"+m[2], minio.GetObjectOptions{})
	if err == nil {
		defer obj.Close()
		var st minio.ObjectInfo
		if st, err = obj.Stat(); err == nil {
			http.ServeContent(w, r, "", st.LastModified, obj) // minio.Object seeks with ranged GETs
			return
		}
	}
	log.Printf("samurai media: S3 read %s failed: %v", rel, err)
	http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
}

func serveSamuraiMedia(w http.ResponseWriter, r *http.Request) {
	rel := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/media/"))
	log.Printf("samurai media: %s %s (range %q) from %s", r.Method, rel, r.Header.Get("Range"), realIP(r))
	if m := samuraiUploadRe.FindStringSubmatch(rel); m != nil {
		serveSamuraiUpload(w, r, rel, m)
		return
	}
	f, err := os.Open(filepath.Join(samuraiDir, "media", filepath.FromSlash(rel)))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", samuraiContentType(rel))
	http.ServeContent(w, r, "", st.ModTime(), f)
}
