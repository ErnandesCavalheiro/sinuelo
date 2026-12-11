// Package ui serves the web UI, built from ../../ui and embedded in the
// binary. The UI talks to the same public HTTP API as everyone else.
package ui

import (
	"embed"
	"io/fs"
	"net"
	"net/http"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// Handler serves the UI under /ui/. Unknown paths get index.html, so deep
// links work. devKey, when set (`sinuelo dev` only), is handed to pages
// opened from this machine so they need no sign-in.
func Handler(devKey string) http.Handler {
	files, _ := fs.Sub(dist, "dist")
	static := http.StripPrefix("/ui/", http.FileServer(http.FS(files)))
	index, _ := fs.ReadFile(files, "index.html")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui/config.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if devKey == "" || !loopback(r) {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"api_key":"` + devKey + `"}`))
	})
	mux.HandleFunc("GET /ui/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/ui/")
		if name != "" && name != "index.html" {
			if _, err := fs.Stat(files, name); err == nil {
				if strings.HasPrefix(name, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // hashed names
				}
				static.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
	return mux
}

// loopback is true for requests from this machine that did not come
// through a proxy (a proxy would make every visitor look local).
func loopback(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
