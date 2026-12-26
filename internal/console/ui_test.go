package console_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/youngjun-99/krems3/internal/console/web"
)

// The SPA handler from internal/console/web, tested here so that directory
// holds nothing but embed.go and the UI sources.

func serve(t *testing.T, h http.Handler, method, path string) (*http.Response, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	body, _ := io.ReadAll(w.Result().Body)
	return w.Result(), string(body)
}

func TestUIHandler(t *testing.T) {
	h := web.HandlerFS(fstest.MapFS{
		"index.html":           {Data: []byte("<html>app</html>")},
		"favicon.svg":          {Data: []byte("<svg/>")},
		"assets/index-abc1.js": {Data: []byte("js")},
	})
	for _, p := range []string{"/", "/index.html", "/objects/images/a/b", "/users/", "/assets"} {
		resp, body := serve(t, h, "GET", p)
		if resp.StatusCode != 200 || body != "<html>app</html>" || resp.Header.Get("Cache-Control") != "no-cache" ||
			!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			t.Errorf("%s: %d %v %q", p, resp.StatusCode, resp.Header, body)
		}
	}
	resp, body := serve(t, h, "GET", "/assets/index-abc1.js")
	if resp.StatusCode != 200 || body != "js" || resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("asset: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	resp, _ = serve(t, h, "GET", "/favicon.svg")
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "" {
		t.Errorf("favicon: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := serve(t, h, "GET", "/assets/index-old.js"); resp.StatusCode != 404 {
		t.Errorf("stale asset: %d", resp.StatusCode)
	}
	if resp, body := serve(t, h, "HEAD", "/somewhere"); resp.StatusCode != 200 || body != "" {
		t.Errorf("HEAD: %d %q", resp.StatusCode, body)
	}
	if resp, _ := serve(t, h, "POST", "/"); resp.StatusCode != 405 {
		t.Errorf("POST: %d", resp.StatusCode)
	}
}

func TestUINotBuilt(t *testing.T) {
	h := web.HandlerFS(fstest.MapFS{".gitkeep": {}})
	resp, body := serve(t, h, "GET", "/")
	if resp.StatusCode != 404 || !strings.Contains(body, "UI not built") {
		t.Errorf("not built: %d %q", resp.StatusCode, body)
	}
	// The embedded copy works either way: built or just .gitkeep.
	resp, _ = serve(t, web.Handler(), "GET", "/")
	if resp.StatusCode != 200 && resp.StatusCode != 404 {
		t.Errorf("embedded: %d", resp.StatusCode)
	}
}
