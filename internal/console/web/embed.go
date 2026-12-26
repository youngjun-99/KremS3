// Package web embeds the built console UI (internal/console/web/dist) into
// the binary. Only dist/.gitkeep is committed: a binary built before the
// first `npm run build` serves a "console UI not built" notice instead, and
// the Dockerfile always builds the real UI and mounts it over dist/ during
// go build.
package web

import (
	"embed"
	"io"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed all:dist
var distFS embed.FS

// Handler serves the embedded UI.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic(err) // the embed is broken at build time, not at run time
	}
	return HandlerFS(sub)
}

// HandlerFS serves a built single-page app from fsys: files under assets/
// (content-hashed by Vite) are cached for good, and every other path that
// is not a file gets index.html so the client-side router can take it.
func HandlerFS(fsys fs.FS) http.Handler {
	files := http.FileServer(http.FS(fsys))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path != "" && path != "index.html" && !strings.HasSuffix(path, "/") {
			if st, err := fs.Stat(fsys, path); err == nil && !st.IsDir() {
				if strings.HasPrefix(path, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
				return
			}
			if strings.HasPrefix(path, "assets/") {
				// A stale hashed asset: index.html would only confuse the browser.
				http.NotFound(w, r)
				return
			}
		}
		serveIndex(w, r, fsys)
	})
}

func serveIndex(w http.ResponseWriter, r *http.Request, fsys fs.FS) {
	f, err := fsys.Open("index.html")
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "krems3 console UI not built: run `npm ci && npm run build` in internal/console/web, then rebuild krems3.\n"+
			"The API is up under /api/.\n")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return
	}
	io.Copy(w, f)
}
