package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubaleroy/chunkback/internal/engine"
	"github.com/kubaleroy/chunkback/internal/store"
)

func server(t *testing.T, o Options) *Server {
	t.Helper()
	dir := t.TempDir()
	if err := store.Init(dir); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if o.Listen == "" {
		o.Listen = "127.0.0.1:0"
	}
	o.Logf = t.Logf
	s, err := New(engine.New(st, engine.Options{World: t.TempDir()}), o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func do(s *Server, method, path, body string, h ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8427"
	for i := 0; i < len(h); i += 2 {
		if h[i] == "Host" {
			r.Host = h[i+1]
		} else {
			r.Header.Set(h[i], h[i+1])
		}
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	return w
}

func TestGuard(t *testing.T) {
	s := server(t, Options{AllowRestore: true, Hosts: []string{"map.example"}})
	for _, c := range []struct {
		name, method, path string
		code               int
		h                  []string
	}{
		{"page", "GET", "/", 200, nil},
		{"state", "GET", "/api/state", 200, nil},
		{"rebinding", "GET", "/api/state", 403, []string{"Host", "evil.example"}},
		{"look-alike", "GET", "/api/state", 403, []string{"Host", "x.ts.net.evil.example"}},
		{"tailscale", "GET", "/api/state", 200, []string{"Host", "home.tail1.ts.net"}},
		{"configured", "GET", "/api/state", 200, []string{"Host", "map.example:443"}},
		{"ipv6", "GET", "/api/state", 200, []string{"Host", "[::1]:8427"}},
		{"plain form post", "POST", "/api/snapshot", 403, []string{"Content-Type", "text/plain"}},
		{"cross origin", "POST", "/api/restore", 403, []string{"X-Chunkback", "1", "Origin", "https://evil.example"}},
		{"null origin", "POST", "/api/restore", 403, []string{"X-Chunkback", "1", "Origin", "null"}},
		{"same origin", "POST", "/api/restore", 404, []string{"X-Chunkback", "1", "Origin", "http://127.0.0.1:8427"}},
		{"get does not change", "GET", "/api/restore", 404, nil},
		{"tile traversal", "GET", "/tile/..%2f..%2fetc/x/0/0/0.png", 404, nil},
	} {
		if w := do(s, c.method, c.path, `{"snapshot":"x"}`, c.h...); w.Code != c.code {
			t.Errorf("%s: %d, want %d: %s", c.name, w.Code, c.code, w.Body)
		}
	}
	if w := do(s, "GET", "/", ""); !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Error("no content security policy")
	}
}

func TestRestoreSwitchedOff(t *testing.T) {
	s := server(t, Options{})
	for _, p := range []string{"/api/restore", "/api/pin"} {
		if w := do(s, "POST", p, `{}`, "X-Chunkback", "1"); w.Code != 403 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	for listen, ok := range map[string]bool{"0.0.0.0:1": false, ":1": false, "192.168.1.5:1": false, "127.0.0.1:1": true, "[::1]:1": true, "localhost:1": true} {
		if _, err := New(s.e, Options{Listen: listen, AllowRestore: true}); (err == nil) != ok {
			t.Errorf("%s without a password: %v", listen, err)
		}
	}
}

func TestPassword(t *testing.T) {
	s := server(t, Options{Password: "right horse"})
	for _, p := range []string{"/api/state", "/api/job", "/tile/a/b/0/0/0.png"} {
		if w := do(s, "GET", p, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a login: %d", p, w.Code)
		}
	}
	w := do(s, "POST", "/api/login", `{"password":"right horse"}`, "X-Chunkback", "1")
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("login: %d", w.Code)
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Error("weak cookie")
	}
	if w := do(s, "GET", "/api/state", "", "Cookie", c.Name+"="+c.Value); w.Code != 200 {
		t.Errorf("with the cookie: %d", w.Code)
	}
	if w := do(s, "GET", "/api/state", "", "Cookie", c.Name+"=9"+c.Value); w.Code != 401 {
		t.Errorf("with a changed cookie: %d", w.Code)
	}
	for i := range 11 {
		w := do(s, "POST", "/api/login", `{"password":"wrong"}`, "X-Chunkback", "1")
		if want := map[bool]int{true: 401, false: 429}[i < 10]; w.Code != want {
			t.Errorf("wrong password %d: %d", i, w.Code)
		}
	}
}
