package main

import (
	"log"
	"net"
	"net/http"
	"strings"

	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
)

// runtimeCacheClient mirrors account-proxy's own client of the same name
// (same Redis instance, same cache - see that package's doc comment on why
// the pool is sized well above go-redis' default).
var runtimeCacheClient = redis.NewClient(&redis.Options{
	Addr:     "127.0.0.1:6379",
	PoolSize: 500,
})

// realIP is account-proxy's own helper, copied rather than shared across a
// module boundary for one function - account-proxy's reverse proxy to this
// process sets X-Forwarded-For (httputil.ReverseProxy's default Director
// behavior), so this sees the real client IP exactly as it did in-process.
func realIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" {
		return r.RemoteAddr
	}
	return ip
}

func main() {
	godotenv.Load("/nico-pretendo-bridge/wiiu-chat-secure/.env")

	mux := http.NewServeMux()
	// Debug-only, loopback-reachable directly by path (not forwarded through
	// account-proxy's Host-based reverse proxy) - same paths account-proxy
	// used to serve these at before the split.
	mux.HandleFunc("/internal/debug/streetview-native-tile", handleDebugStreetViewNativeTile)
	mux.HandleFunc("/internal/debug/streetview-native-meta", handleDebugStreetViewNativeMeta)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Host {
		case "whx.cdn.nintendo.net":
			handleWiiStreetU(w, r)
		case "maps.googleapis.com":
			handleMapsAPIStub(w, r)
		case "cbk2.google.com":
			handleStreetViewStub(w, r)
		default:
			http.NotFound(w, r)
		}
	})

	log.Printf("wiistreetu listening on 127.0.0.1:9192")
	if err := http.ListenAndServe("127.0.0.1:9192", mux); err != nil {
		log.Fatalf("wiistreetu listener: %v", err)
	}
}
