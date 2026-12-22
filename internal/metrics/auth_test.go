package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequireToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	get := func(token, header string) int {
		r := httptest.NewRequest("GET", "/metrics", nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		RequireToken(token, ok).ServeHTTP(w, r)
		return w.Code
	}
	if code := get("", ""); code != 200 {
		t.Fatalf("no token configured: %d", code)
	}
	for _, header := range []string{"", "Bearer", "Bearer wrong", "Bearer s3cr3", "Bearer s3cr3t2", "Basic s3cr3t", "s3cr3t"} {
		if code := get("s3cr3t", header); code != 401 {
			t.Errorf("%q: %d", header, code)
		}
	}
	for _, header := range []string{"Bearer s3cr3t", "bearer s3cr3t"} {
		if code := get("s3cr3t", header); code != 200 {
			t.Errorf("%q: %d", header, code)
		}
	}
}
