package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(h http.Handler, path, remote string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestDevKeyOnlyForThisMachine(t *testing.T) {
	h := Handler("sk_dev")
	if b := get(h, "/ui/config.json", "127.0.0.1:5000").Body.String(); !strings.Contains(b, "sk_dev") {
		t.Fatalf("local page did not get the dev key: %s", b)
	}
	for _, c := range []struct{ remote, hdr, val string }{
		{"192.168.0.7:5000", "", ""},
		{"127.0.0.1:5000", "X-Forwarded-For", "203.0.113.9"},
	} {
		if b := get(h, "/ui/config.json", c.remote, c.hdr, c.val).Body.String(); strings.Contains(b, "sk_dev") {
			t.Fatalf("leaked the dev key to %s %s=%s", c.remote, c.hdr, c.val)
		}
	}
	if b := get(Handler(""), "/ui/config.json", "127.0.0.1:5000").Body.String(); b != "{}" {
		t.Fatalf("server mode handed out a key: %s", b)
	}
}

func TestDeepLinksGetTheApp(t *testing.T) {
	w := get(Handler(""), "/ui/runs/abc", "127.0.0.1:1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `<div id="root">`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}
