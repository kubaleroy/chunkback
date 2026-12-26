// Package web serves the map.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kubaleroy/chunkback/internal/engine"
	"github.com/kubaleroy/chunkback/internal/world"
)

//go:embed ui
var uiFiles embed.FS

type Options struct {
	Listen       string
	AllowRestore bool
	Password     string
	Hosts        []string
	Every        time.Duration
	Version      string
	Logf         func(string, ...any)
}

type Server struct {
	e      *engine.Engine
	o      Options
	secret [32]byte
	mux    http.Handler

	mu      sync.Mutex
	lastErr string
	lastTry time.Time
	job     *job
	jobs    int
	fails   []time.Time

	draw chan struct{}
}

type job struct {
	ID     int            `json:"id"`
	Title  string         `json:"title"`
	Done   bool           `json:"done"`
	Error  string         `json:"error,omitempty"`
	Result *engine.Result `json:"result,omitempty"`
}

func New(e *engine.Engine, o Options) (*Server, error) {
	host, _, err := net.SplitHostPort(o.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	ip := net.ParseIP(host)
	if local := host == "localhost" || ip != nil && ip.IsLoopback(); !local && o.AllowRestore && o.Password == "" {
		return nil, errors.New("allow_restore needs a password when the map is reachable from other machines (listen is " + o.Listen + ")")
	}
	s := &Server{e: e, o: o, draw: make(chan struct{}, 3)}
	if _, err := rand.Read(s.secret[:]); err != nil {
		return nil, err
	}
	m := http.NewServeMux()
	ui, _ := fs.Sub(uiFiles, "ui")
	m.Handle("GET /", http.FileServerFS(ui))
	m.HandleFunc("GET /api/state", s.state)
	m.HandleFunc("GET /api/dims", s.dims)
	m.HandleFunc("GET /api/changes", s.changes)
	m.HandleFunc("GET /api/history", s.history)
	m.HandleFunc("GET /api/player", s.player)
	m.HandleFunc("GET /api/timelapse.gif", s.timelapse)
	m.HandleFunc("GET /api/job", s.getJob)
	m.HandleFunc("GET /tile/{snap}/{dim}/{lod}/{x}/{z}", s.tile)
	m.HandleFunc("POST /api/login", s.login)
	m.HandleFunc("POST /api/snapshot", s.snapshot)
	m.HandleFunc("POST /api/pin", s.pin)
	m.HandleFunc("POST /api/restore", s.restore)
	s.mux = s.guard(m)
	return s, nil
}

// SetError records the outcome of the last scheduled snapshot.
func (s *Server) SetError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastTry = time.Now()
	s.lastErr = ""
	if err != nil {
		s.lastErr = err.Error()
	}
}

func (s *Server) Run(ctx context.Context) error {
	h := &http.Server{Addr: s.o.Listen, Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- h.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.Shutdown(c)
	// A restore must not be cut off half way.
	for {
		s.mu.Lock()
		busy := s.job != nil && !s.job.Done
		s.mu.Unlock()
		if !busy {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// hostOK stops DNS rebinding: a web page elsewhere can point its own name at
// this address, but cannot make the browser send one of these names.
func (s *Server) hostOK(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	return host == "localhost" || net.ParseIP(host) != nil || strings.HasSuffix(host, ".ts.net") || slices.Contains(s.o.Hosts, host)
}

func (s *Server) token(day int64) string {
	m := hmac.New(sha256.New, s.secret[:])
	fmt.Fprint(m, "session ", day)
	return hex.EncodeToString(m.Sum(nil))
}

const session = "chunkback"
const sessionDays = 30

func (s *Server) loggedIn(r *http.Request) bool {
	if s.o.Password == "" {
		return true
	}
	c, err := r.Cookie(session)
	if err != nil {
		return false
	}
	ds, tok, _ := strings.Cut(c.Value, ".")
	day, err := strconv.ParseInt(ds, 10, 64)
	today := time.Now().Unix() / 86400
	return err == nil && day <= today && day > today-sessionDays && hmac.Equal([]byte(tok), []byte(s.token(day)))
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob: data:; connect-src 'self'; manifest-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if !s.hostOK(r.Host) {
			http.Error(w, "chunkback does not know the name "+strconv.Quote(r.Host)+". Add it to hosts in chunkback.toml.", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			// Other sites cannot send this header, nor their own origin as ours.
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "wrong origin", http.StatusForbidden)
					return
				}
			}
			if r.Header.Get("X-Chunkback") == "" {
				http.Error(w, "missing X-Chunkback header", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		}
		api := strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/tile/")
		if api && r.URL.Path != "/api/login" && !s.loggedIn(r) {
			fail(w, http.StatusUnauthorized, errors.New("log in first"))
			return
		}
		if !api {
			h.Set("Cache-Control", "no-cache")
		} else if !strings.HasPrefix(r.URL.Path, "/tile/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Password string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, 400, err)
		return
	}
	s.mu.Lock()
	cut := time.Now().Add(-time.Minute)
	s.fails = slices.DeleteFunc(s.fails, func(t time.Time) bool { return t.Before(cut) })
	blocked := len(s.fails) >= 10
	s.mu.Unlock()
	if blocked {
		fail(w, http.StatusTooManyRequests, errors.New("too many wrong passwords; try again in a minute"))
		return
	}
	a, b := sha256.Sum256([]byte(in.Password)), sha256.Sum256([]byte(s.o.Password))
	if subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
		s.mu.Lock()
		s.fails = append(s.fails, time.Now())
		s.mu.Unlock()
		fail(w, http.StatusUnauthorized, errors.New("wrong password"))
		return
	}
	day := time.Now().Unix() / 86400
	http.SetCookie(w, &http.Cookie{Name: session, Value: fmt.Sprintf("%d.%s", day, s.token(day)), Path: "/", MaxAge: sessionDays * 86400,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
	reply(w, map[string]bool{"ok": true})
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	all, err := s.e.List()
	if err != nil {
		fail(w, 500, err)
		return
	}
	type snap struct {
		*engine.Snapshot
		Tree  *struct{} `json:"tree,omitempty"`
		Sites *struct{} `json:"sites,omitempty"`
	}
	list := make([]snap, len(all))
	for i, x := range all {
		list[i] = snap{Snapshot: x}
	}
	running := false
	if wd, err := world.Open(s.e.Opt.World); err == nil {
		if u, err := wd.InUse(); err == nil {
			running = u
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reply(w, map[string]any{
		"snapshots": list, "allowRestore": s.o.AllowRestore, "rcon": s.e.Opt.RCON != "", "running": running,
		"every": int(s.o.Every.Seconds()), "error": s.lastErr, "checked": s.lastTry.Unix(), "bytes": s.e.Store.Stats().Bytes,
		"version": s.o.Version, "job": s.job, "maxLiveChunks": engine.MaxLiveChunks,
	})
}

func (s *Server) find(w http.ResponseWriter, id string) *engine.Snapshot {
	x, err := s.e.Find(id)
	if err != nil {
		fail(w, 404, err)
		return nil
	}
	return x
}

func (s *Server) dims(w http.ResponseWriter, r *http.Request) {
	x := s.find(w, r.FormValue("s"))
	if x == nil {
		return
	}
	d, err := s.e.Dims(x)
	if err != nil {
		fail(w, 500, err)
		return
	}
	reply(w, d)
}

func (s *Server) tile(w http.ResponseWriter, r *http.Request) {
	x := s.find(w, r.PathValue("snap"))
	if x == nil {
		return
	}
	var n [3]int
	for i, k := range []string{"lod", "x", "z"} {
		v, err := strconv.Atoi(strings.TrimSuffix(r.PathValue(k), ".png"))
		if err != nil {
			fail(w, 400, err)
			return
		}
		n[i] = v
	}
	s.draw <- struct{}{}
	defer func() { <-s.draw }()
	if r.Context().Err() != nil {
		return // the map has moved on
	}
	b, err := s.e.Tile(x, r.PathValue("dim"), n[1], n[2], n[0])
	if err != nil {
		fail(w, 404, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Write(b)
}

func (s *Server) changes(w http.ResponseWriter, r *http.Request) {
	a, b := s.find(w, r.FormValue("a")), (*engine.Snapshot)(nil)
	if a != nil {
		b = s.find(w, r.FormValue("b"))
	}
	if b == nil {
		return
	}
	sites, err := s.e.Compare(a, b)
	if err != nil {
		fail(w, 500, err)
		return
	}
	if sites == nil {
		sites = []engine.Site{}
	}
	reply(w, sites)
}

func area(r *http.Request) (a engine.Area, err error) {
	a.Dim = r.FormValue("dim")
	for k, d := range map[string]*int{"x1": &a.X1, "z1": &a.Z1, "x2": &a.X2, "z2": &a.Z2} {
		if *d, err = strconv.Atoi(r.FormValue(k)); err != nil {
			return
		}
	}
	return
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	a, err := area(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	h, err := s.e.AreaHistory(a.Dim, a.X1, a.Z1, a.X2, a.Z2)
	if err != nil {
		fail(w, 500, err)
		return
	}
	reply(w, h)
}

func (s *Server) player(w http.ResponseWriter, r *http.Request) {
	x := s.find(w, r.FormValue("s"))
	if x == nil {
		return
	}
	p, err := s.e.ViewPlayer(x, r.FormValue("id"))
	if err != nil {
		fail(w, 404, err)
		return
	}
	reply(w, p)
}

func (s *Server) timelapse(w http.ResponseWriter, r *http.Request) {
	a, err := area(r)
	if err != nil {
		fail(w, 400, err)
		return
	}
	s.draw <- struct{}{}
	defer func() { <-s.draw }()
	b, err := s.e.Timelapse(a, r.FormValue("from"), r.FormValue("to"), 80)
	if err != nil {
		fail(w, 400, err)
		return
	}
	w.Header().Set("Content-Type", "image/gif")
	w.Write(b)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reply(w, s.job)
}

// start runs f in the background; the page polls for the outcome.
func (s *Server) start(w http.ResponseWriter, title string, f func() (*engine.Result, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != nil && !s.job.Done {
		fail(w, http.StatusConflict, errors.New("still busy: "+s.job.Title))
		return
	}
	s.jobs++
	j := &job{ID: s.jobs, Title: title}
	s.job = j
	s.o.Logf("from the map: %s", title)
	go func() {
		res, err := f()
		s.mu.Lock()
		defer s.mu.Unlock()
		d := *j
		d.Done, d.Result = true, res
		if err != nil {
			d.Error = err.Error()
			s.o.Logf("%s failed: %v", title, err)
		}
		s.job = &d
	}()
	reply(w, j)
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	var in struct{ Label string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, 400, err)
		return
	}
	s.start(w, "Taking a snapshot", func() (*engine.Result, error) {
		_, err := s.e.Snapshot(engine.SnapshotOptions{Reason: "manual", Label: clip(in.Label)})
		s.SetError(err)
		return nil, err
	})
}

func clip(s string) string {
	r := []rune(strings.TrimSpace(s))
	return string(r[:min(len(r), 200)])
}

func (s *Server) allowed(w http.ResponseWriter) bool {
	if !s.o.AllowRestore {
		fail(w, http.StatusForbidden, errors.New("changing things from the map is switched off; set allow_restore = true in chunkback.toml"))
	}
	return s.o.AllowRestore
}

func (s *Server) pin(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(w) {
		return
	}
	var in struct {
		ID     string
		Pinned bool
		Label  *string
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, 400, err)
		return
	}
	if in.Label != nil {
		*in.Label = clip(*in.Label)
	}
	if err := s.e.SetPinned(in.ID, in.Pinned, in.Label); err != nil {
		fail(w, 400, err)
		return
	}
	reply(w, map[string]bool{"ok": true})
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	if !s.allowed(w) {
		return
	}
	var in struct {
		Snapshot   string
		Area       *engine.Area
		Player     string
		Everything bool
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, 400, err)
		return
	}
	x := s.find(w, in.Snapshot)
	if x == nil {
		return
	}
	switch {
	case in.Area != nil:
		s.start(w, "Restoring the area", func() (*engine.Result, error) { return s.e.Restore(x, *in.Area) })
	case in.Player != "":
		s.start(w, "Restoring the player", func() (*engine.Result, error) { return s.e.RestorePlayer(x, in.Player, in.Everything) })
	default:
		fail(w, 400, errors.New("nothing to restore"))
	}
}
