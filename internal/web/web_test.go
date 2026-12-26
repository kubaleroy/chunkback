package web

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// add writes a snapshot whose overworld has the given regions.
func add(t *testing.T, s *Server, at time.Time, regions ...[2]int) string {
	t.Helper()
	tree := engine.Tree{}
	for _, r := range regions {
		tree.Regions = append(tree.Regions, engine.Region{Dir: "dimensions/minecraft/overworld", Kind: "region", X: r[0], Z: r[1]})
	}
	b, _ := json.Marshal(tree)
	w := s.e.Store.NewWriter()
	h, err := w.Put(b, store.Hash{})
	if err == nil {
		err = w.Commit()
	}
	if err != nil {
		t.Fatal(err)
	}
	x := engine.Snapshot{ID: at.Format("20060102-150405"), Time: at, Tree: h, Reason: "schedule"}
	b, _ = json.Marshal(x)
	if err := os.WriteFile(filepath.Join(s.e.Store.Dir, "snapshots", x.ID+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return x.ID
}

type stateReply struct {
	Tag           string
	AllowSnapshot bool
	Progress      []int
	Snapshots     *[]engine.Snapshot
}

func getState(t *testing.T, s *Server, tag string) (st stateReply) {
	t.Helper()
	w := do(s, "GET", "/api/state?tag="+tag, "")
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return
}

func TestStateSendsTheListOnce(t *testing.T) {
	s := server(t, Options{AllowRestore: true})
	if st := getState(t, s, ""); st.Snapshots == nil || len(*st.Snapshots) != 0 {
		t.Fatal("an empty list has to be sent as a list")
	}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	id := add(t, s, t0, [2]int{0, 0})
	a := getState(t, s, "")
	if a.Snapshots == nil || len(*a.Snapshots) != 1 {
		t.Fatal("no snapshots")
	}
	if b := getState(t, s, a.Tag); b.Snapshots != nil || b.Tag != a.Tag {
		t.Error("an unchanged list was sent again")
	}
	if w := do(s, "POST", "/api/pin", `{"id":"`+id+`","pinned":true,"label":" Spawn "}`, "X-Chunkback", "1"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	c := getState(t, s, a.Tag)
	if c.Snapshots == nil || c.Tag == a.Tag || !(*c.Snapshots)[0].Pinned || (*c.Snapshots)[0].Label != "Spawn" {
		t.Error("a new name was not sent")
	}
	add(t, s, t0.Add(time.Hour), [2]int{0, 0})
	if d := getState(t, s, c.Tag); d.Snapshots == nil || len(*d.Snapshots) != 2 {
		t.Error("a new snapshot was not sent")
	}
}

func TestLongRepliesArePacked(t *testing.T) {
	s := server(t, Options{})
	for i := range 40 {
		add(t, s, time.Date(2026, 12, 1, i, 0, 0, 0, time.UTC))
	}
	w := do(s, "GET", "/api/state", "", "Accept-Encoding", "gzip")
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("not packed")
	}
	z, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	var st stateReply
	if err := json.NewDecoder(z).Decode(&st); err != nil || len(*st.Snapshots) != 40 {
		t.Error(err)
	}
}

func TestProgress(t *testing.T) {
	s := server(t, Options{})
	s.Progress(3, 9)
	if p := getState(t, s, "").Progress; len(p) != 2 || p[0] != 3 {
		t.Errorf("progress %v", p)
	}
	s.SetError(nil)
	if p := getState(t, s, "").Progress; p != nil {
		t.Errorf("progress %v after the end", p)
	}
}

func TestJobs(t *testing.T) {
	s := server(t, Options{})
	start := func(f func(func(done, total int)) (*engine.Result, error)) (int, int64) {
		w := httptest.NewRecorder()
		s.start(w, httptest.NewRequest("POST", "/", nil), "Work", f)
		var j job
		json.Unmarshal(w.Body.Bytes(), &j)
		return w.Code, j.ID
	}
	get := func(id int64) (j job) {
		json.Unmarshal(do(s, "GET", "/api/job?id="+strconv.FormatInt(id, 10), "").Body.Bytes(), &j)
		return
	}
	wait := func(id int64) job {
		for range 200 {
			if j := get(id); j.Done {
				return j
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("not done")
		return job{}
	}
	hold := make(chan struct{})
	code, a := start(func(p func(done, total int)) (*engine.Result, error) {
		p(1, 2)
		<-hold
		return &engine.Result{Chunks: 7}, nil
	})
	if code != 200 {
		t.Fatal(code)
	}
	if code, _ := start(nil); code != http.StatusConflict {
		t.Errorf("a second job at the same time: %d", code)
	}
	close(hold)
	wait(a)
	_, b := start(func(func(done, total int)) (*engine.Result, error) { return nil, errors.New("disk full") })
	if j := wait(b); j.Error != "disk full" || b == a {
		t.Errorf("%+v", j)
	}
	// The page that started the first one asks a little late.
	if j := get(a); j.ID != a || j.Result == nil || j.Result.Chunks != 7 {
		t.Errorf("first job: %+v", j)
	}
	if j := get(5); j.ID != 0 {
		t.Errorf("unknown job: %+v", j)
	}
}

func TestWhoMaySnapshot(t *testing.T) {
	for _, c := range []struct {
		o  Options
		ok bool
	}{
		{Options{}, true},
		{Options{Listen: "0.0.0.0:8427"}, false},
		{Options{Listen: "0.0.0.0:8427", Password: "x"}, true},
	} {
		s := server(t, c.o)
		h := []string{"X-Chunkback", "1"}
		if c.o.Password != "" {
			k := do(s, "POST", "/api/login", `{"password":"x"}`, h...).Result().Cookies()[0]
			h = append(h, "Cookie", k.Name+"="+k.Value)
		}
		if w := do(s, "POST", "/api/snapshot", `{}`, h...); (w.Code == 200) != c.ok {
			t.Errorf("%+v: %d", c.o, w.Code)
		}
		for busy := true; busy; time.Sleep(time.Millisecond) { // it writes into the folder of this test
			s.mu.Lock()
			busy = s.running() != nil
			s.mu.Unlock()
		}
	}
}

func TestHugeAreaIsCut(t *testing.T) {
	s := server(t, Options{AllowRestore: true})
	x, err := s.e.Find(add(t, s, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), [2]int{-2, 0}, [2]int{1, 3}, [2]int{50, 50}))
	if err != nil {
		t.Fatal(err)
	}
	const far = 30000000
	for _, c := range []struct {
		in, out engine.Area
		ok      bool
	}{
		{engine.Area{X1: far, Z1: far, X2: -far, Z2: -far}, engine.Area{X1: -1024, Z1: 0, X2: 50*512 + 511, Z2: 50*512 + 511}, true},
		{engine.Area{X1: -700, Z1: 5, X2: -600, Z2: 9}, engine.Area{X1: -700, Z1: 5, X2: -600, Z2: 9}, true},
		{engine.Area{X1: -far, Z1: 5, X2: 1000, Z2: 1700}, engine.Area{X1: -1024, Z1: 5, X2: 1000, Z2: 1700}, true},
		{engine.Area{X1: 5000, Z1: 5000, X2: 5100, Z2: 5100}, engine.Area{}, false},
	} {
		c.in.Dim, c.out.Dim = "minecraft:overworld", "minecraft:overworld"
		if err := s.fit(x, &c.in); (err == nil) != c.ok || c.ok && c.in != c.out {
			t.Errorf("%+v, want %+v (%v)", c.in, c.out, err)
		}
	}
}

// A server whose lock cannot be seen is found through RCON, but the page's
// poll must neither wait for that nor ask every time.
func TestServerUpIsRemembered(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var asked atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			asked.Add(1)
			c.Close()
		}
	}()
	s := server(t, Options{})
	if err := os.WriteFile(filepath.Join(s.e.Opt.World, "level.dat"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s.e.Opt.RCON = l.Addr().String()
	up := func(q string) bool {
		var st struct{ Running bool }
		json.Unmarshal(do(s, "GET", "/api/state"+q, "").Body.Bytes(), &st)
		return st.Running
	}
	for range 5 {
		if !up("") {
			t.Fatal("not running")
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times", n)
	}
	l.Close()
	if !up("") {
		t.Error("the answer was not remembered")
	}
	if up("?fresh=1") {
		t.Error("a fresh answer was not fetched")
	}
}
