package engine

import (
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/rcon"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/world"
)

// Options describe the world and server an engine works with.
type Options struct {
	World        string
	Exclude      []string
	RCON         string // host:port, empty when not used
	RCONPassword string
	Workers      int
	Logf         func(format string, args ...any)
}

// Engine works on one world and its repository.
type Engine struct {
	Store *store.Store
	Opt   Options

	busy sync.Mutex // one snapshot, restore or prune at a time

	metaMu sync.Mutex
	meta   map[string]cachedMeta

	slotMu    sync.Mutex
	slotCache map[Hash]*Slots

	warned bool // about a cut-off restore; guarded by busy

	diffMu    sync.Mutex
	diffCache map[[2]Hash][]Site
}

type cachedMeta struct {
	snap  *Snapshot
	mtime time.Time
	size  int64
}

func New(s *store.Store, o Options) *Engine {
	if o.Workers <= 0 {
		o.Workers = max(1, runtime.NumCPU()/2) // leave room for the game server
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	return &Engine{Store: s, Opt: o, meta: map[string]cachedMeta{}, slotCache: map[Hash]*Slots{}, diffCache: map[[2]Hash][]Site{}}
}

// known is what the last snapshot saw in a region file. A chunk whose header
// entry has not changed since does not have to be read again.
type known struct {
	Head anvil.Header
	Tree Hash
	At   int64 // Unix seconds just before the file was read
	Bad  []int // slots that could not be read
}

type stateFile struct {
	Version int
	Regions map[string]*known
}

func (e *Engine) statePath() string { return filepath.Join(e.Store.Dir, "cache", "state.gob") }

func (e *Engine) loadState() map[string]*known {
	f, err := os.Open(e.statePath())
	if err != nil {
		return map[string]*known{}
	}
	defer f.Close()
	var st stateFile
	if gob.NewDecoder(f).Decode(&st) != nil || st.Version != 1 || st.Regions == nil {
		return map[string]*known{}
	}
	return st.Regions
}

func (e *Engine) saveState(m map[string]*known) {
	f, err := os.CreateTemp(filepath.Dir(e.statePath()), "state-*.tmp")
	if err != nil {
		return
	}
	err = gob.NewEncoder(f).Encode(stateFile{1, m})
	f.Close()
	if err == nil {
		err = os.Rename(f.Name(), e.statePath())
	}
	if err != nil {
		os.Remove(f.Name())
		os.Remove(e.statePath()) // only a cache; stale would be worse than none
	}
}

func (e *Engine) skip(rel string) bool {
	for _, p := range e.Opt.Exclude {
		p = strings.TrimSuffix(p, "/")
		if ok, _ := path.Match(p, rel); ok {
			return true
		}
		if ok, _ := path.Match(p, path.Base(rel)); ok && !strings.Contains(p, "/") {
			return true
		}
	}
	return false
}

type changed struct {
	dim      string
	x, z     int
	old, new Hash
}

// SnapshotOptions label a snapshot. Full reads every chunk instead of trusting
// region headers.
type SnapshotOptions struct {
	Reason string
	Label  string
	Pinned bool
	Full   bool
	// Empty snapshots are skipped if the world has not changed.
	SkipUnchanged bool
	// transient snapshots are only looked at, not kept.
	transient bool
	Progress  func(done, total int)
}

// Snapshot records the current state of the world.
func (e *Engine) Snapshot(o SnapshotOptions) (*Snapshot, error) {
	e.busy.Lock()
	defer e.busy.Unlock()
	unlock, err := e.Store.Lock(true, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer unlock()
	e.cleanUp()
	return e.snapshot(o)
}

// Server connects to the server's console if one is configured.
func (e *Engine) Server() (*rcon.Client, error) {
	if e.Opt.RCON == "" {
		return nil, errors.New("RCON is not set up")
	}
	return rcon.Dial(e.Opt.RCON, e.Opt.RCONPassword)
}

func (e *Engine) flush(used bool) (problem string) {
	if e.Opt.RCON == "" || !used {
		return ""
	}
	c, err := e.Server()
	if err != nil {
		return "could not ask the server to save first (" + err.Error() + "); the snapshot has what was on disk"
	}
	defer c.Close()
	// Saving stays switched on: chunkback checks every chunk it reads, and a
	// crash here must never leave a server that no longer saves.
	if out, err := c.Run("save-all flush"); err != nil {
		return "the server did not finish saving: " + err.Error()
	} else if !strings.Contains(strings.ToLower(out), "saved") {
		return "the server did not save, so the snapshot has what was on disk: " + out
	}
	return ""
}

func (e *Engine) snapshot(o SnapshotOptions) (*Snapshot, error) {
	start := time.Now()
	if err := e.Store.Reload(); err != nil {
		return nil, err
	}
	w, err := world.Open(e.Opt.World)
	if err != nil {
		return nil, err
	}
	used, err := e.Running(w)
	if err != nil {
		e.Opt.Logf("cannot tell whether a server is running: %v", err)
		used = true
	}
	all, err := e.List()
	if err != nil {
		return nil, err
	}
	var prev *Snapshot
	prevRegion, prevFile := map[string]Region{}, map[string]File{}
	prevDim := map[string]Region{} // updating a world to 26.1 moves its folders
	if len(all) > 0 {
		prev = all[len(all)-1]
		t, err := e.TreeOf(prev)
		if err != nil {
			return nil, fmt.Errorf("the previous snapshot cannot be read: %w", err)
		}
		for _, r := range t.Regions {
			prevRegion[r.key()] = r
			prevDim[r.dimKey()] = r
		}
		for _, f := range t.Files {
			prevFile[f.Root+"|"+f.Path] = f
		}
	}
	s := &Snapshot{Reason: o.Reason, Label: o.Label, Pinned: o.Pinned}
	if p := e.flush(used); p != "" {
		s.Problems, s.stale = append(s.Problems, p), true
	}
	s.Time = time.Now().UTC().Truncate(time.Second)
	if prev != nil && !s.Time.After(prev.Time) {
		s.Time = prev.Time.Add(time.Second)
	}
	s.ID = s.Time.Format("20060102-150405")
	regions, files, err := w.Scan(e.skip)
	if err != nil {
		return nil, err
	}
	state := e.loadState()
	next := map[string]*known{}
	wr := e.Store.NewWriter()
	defer wr.Abort()

	var mu sync.Mutex
	tree := &Tree{Regions: make([]Region, 0, len(regions)), Files: make([]File, 0, len(files))}
	var diffs []changed
	var firstErr error
	jobs := make(chan world.RegionFile)
	var wg sync.WaitGroup
	done := 0
	for range e.Opt.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rf := range jobs {
				r := Region{Root: rf.Root, Dir: rf.Dir, Kind: rf.Kind, X: rf.X, Z: rf.Z}
				old, hadOld := prevRegion[r.key()]
				if !hadOld {
					old, hadOld = prevDim[r.dimKey()]
				}
				kn := state[r.key()]
				if o.Full || !hadOld || kn == nil || kn.Tree != old.Tree {
					kn = nil
				}
				res, err := e.readRegion(rf, old, hadOld, kn, wr)
				mu.Lock()
				done++
				if o.Progress != nil {
					o.Progress(done, len(regions))
				}
				if err != nil && firstErr == nil {
					firstErr = err
				}
				if err == nil {
					s.Problems = append(s.Problems, res.problems...)
					s.Changed += res.changed
					s.NewChunk += res.fresh
					diffs = append(diffs, res.diffs...)
					if res.known != nil {
						r.Tree, r.N = res.known.Tree, res.n
						if rf.Kind == "region" {
							s.Chunks += res.n
						}
						tree.Regions = append(tree.Regions, r)
						next[r.key()] = res.known
					}
				}
				mu.Unlock()
			}
		}()
	}
	for _, rf := range regions {
		jobs <- rf
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	filesChanged := len(files) != len(prevFile)
	names := w.Names()
	for _, pf := range files {
		old, had := prevFile[pf.Root+"|"+pf.Rel]
		f, content, err := e.readFile(pf, old, had, wr)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			if !had {
				s.Problems = append(s.Problems, fmt.Sprintf("%s could not be read: %v", pf.Rel, err))
				continue
			}
			s.Problems = append(s.Problems, fmt.Sprintf("%s could not be read, kept the previous version: %v", pf.Rel, err))
			tree.Files = append(tree.Files, old)
			continue
		}
		if !had || !sameParts(f.Parts, old.Parts) {
			filesChanged = true
		}
		tree.Files = append(tree.Files, f)
		if pf.Root == "" && pf.Rel == "level.dat" {
			if s.World, err = world.ParseLevel(content); err != nil {
				s.Problems = append(s.Problems, "level.dat is damaged: "+err.Error())
			}
		}
		if id, ok := world.PlayerUUID(pf.Rel); ok && pf.Root == "" {
			if c, err := world.ParseDat(content); err != nil {
				s.Problems = append(s.Problems, fmt.Sprintf("player file %s is damaged: %v", id, err))
			} else if p, ok := world.ParsePlayer(c); ok {
				p.UUID, p.Seen = id, f.MTime/1000
				if n := names[strings.ToLower(id)]; n != "" {
					p.Name = n
				}
				if p.Name == "" && prev != nil { // the server forgets names after a month
					for _, q := range prev.Players {
						if q.UUID == id {
							p.Name = q.Name
						}
					}
				}
				s.Players = append(s.Players, p)
			}
		}
	}
	regionsGone := len(tree.Regions) != len(prevRegion)
	if o.SkipUnchanged && prev != nil && s.Changed == 0 && s.NewChunk == 0 && !filesChanged && !regionsGone && len(s.Problems) == 0 {
		return nil, nil
	}
	for _, l := range w.Links {
		s.Problems = append(s.Problems, l+" is a link, which chunkback does not follow; what it points to is not in the snapshot")
	}
	sort.Slice(tree.Regions, func(i, j int) bool { return tree.Regions[i].key() < tree.Regions[j].key() })
	sort.Slice(tree.Files, func(i, j int) bool {
		a, b := tree.Files[i], tree.Files[j]
		return a.Root+"|"+a.Path < b.Root+"|"+b.Path
	})
	sort.Slice(s.Players, func(i, j int) bool { return s.Players[i].UUID < s.Players[j].UUID })
	b, err := json.Marshal(tree)
	if err != nil {
		return nil, err
	}
	var prevTree Hash
	if prev != nil {
		prevTree = prev.Tree
	}
	if s.Tree, err = wr.Put(b, prevTree); err != nil {
		return nil, err
	}
	if o.transient {
		return s, wr.Commit() // the next clean-up removes the data
	}
	// Commit now so that both versions of the changed chunks can be read back.
	if err := wr.Commit(); err != nil {
		return nil, err
	}
	sites, err := e.sites(diffs, s.Players)
	if err != nil {
		s.Problems = append(s.Problems, "could not work out what changed: "+err.Error())
	} else if len(sites) > 0 {
		for i := range sites {
			p, r := sites[i].Count()
			s.Placed += p
			s.Removed += r
		}
		b, _ := json.Marshal(sites)
		if s.Sites, err = wr.Put(b, Hash{}); err != nil {
			return nil, err
		}
		if err := wr.Commit(); err != nil {
			return nil, err
		}
	}
	s.Bytes, s.Millis = wr.Bytes, time.Since(start).Milliseconds()
	if err := e.save(s); err != nil {
		return nil, err
	}
	e.saveState(next)
	return s, nil
}

func sameParts(a, b []Hash) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type regionResult struct {
	known    *known
	n        int
	changed  int
	fresh    int
	diffs    []changed
	problems []string
}

const readTries = 5

func (e *Engine) readRegion(rf world.RegionFile, old Region, hadOld bool, kn *known, wr *store.Writer) (res regionResult, err error) {
	name := rf.Kind + "/" + anvil.FileName(rf.X, rf.Z)
	if rf.Dir != "" {
		name = rf.Dir + "/" + name
	}
	at := time.Now().Unix()
	var prev *Slots
	if hadOld {
		if prev, err = e.slots(old.Tree); err != nil {
			return res, err
		}
	} else {
		prev = &Slots{}
	}
	keepOld := func(why error) regionResult {
		res.problems = append(res.problems, fmt.Sprintf("%s could not be read, kept the previous version: %v", name, why))
		if hadOld {
			res.known, res.n = &known{Tree: old.Tree}, old.N
		}
		return res
	}
	var f *anvil.File
	for try := 0; ; try++ {
		if f, err = anvil.Open(rf.Path); err == nil {
			break
		}
		if os.IsNotExist(err) {
			return res, nil
		}
		if try == readTries {
			return keepOld(err), nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer f.Close()
	k := &known{At: at, Head: f.Head}
	bad := map[int]bool{}
	if kn != nil {
		for _, i := range kn.Bad {
			bad[i] = true
		}
	}
	cur := &Slots{}
	for i := range anvil.Slots {
		if kn != nil && !bad[i] && f.Head.Loc(i) == kn.Head.Loc(i) && f.Head.Time(i) == kn.Head.Time(i) && int64(f.Head.Time(i)) < kn.At-2 {
			cur.Chunk[i], cur.Surface[i], cur.Time[i], cur.Updated[i], cur.Inhabited[i] = prev.Chunk[i], prev.Surface[i], prev.Time[i], prev.Updated[i], prev.Inhabited[i]
			if !cur.Chunk[i].IsZero() {
				res.n++
			}
			continue
		}
		cx, cz := rf.X*32+(i&31), rf.Z*32+(i>>5)
		var raw []byte
		var doc *nbt.Doc
		var cerr error
		for try := range readTries {
			if try > 0 { // the server may be in the middle of writing it
				time.Sleep(time.Duration(try) * 40 * time.Millisecond)
				if cerr = f.Reload(); cerr != nil {
					continue
				}
			}
			if raw, cerr = f.Chunk(i); cerr != nil || raw == nil {
				if cerr == nil {
					break
				}
				continue
			}
			if doc, cerr = nbt.Decode(raw); cerr != nil {
				continue
			}
			if x, z, ok := world.Position(doc); ok && (x != cx || z != cz) {
				cerr = fmt.Errorf("it says it is chunk %d, %d", x, z)
				continue
			}
			break
		}
		// Remember the header entry that was used, not a newer one.
		copy(k.Head[i*4:i*4+4], f.Head[i*4:i*4+4])
		copy(k.Head[4096+i*4:4096+i*4+4], f.Head[4096+i*4:4096+i*4+4])
		if cerr != nil {
			k.Bad = append(k.Bad, i)
			msg := fmt.Sprintf("chunk %d, %d in %s is damaged: %v", cx, cz, name, cerr)
			if !prev.Chunk[i].IsZero() {
				cur.Chunk[i], cur.Surface[i], cur.Time[i], cur.Updated[i], cur.Inhabited[i] = prev.Chunk[i], prev.Surface[i], prev.Time[i], prev.Updated[i], prev.Inhabited[i]
				msg += "; the last good version is kept in this snapshot"
				res.n++
			}
			res.problems = append(res.problems, msg)
			continue
		}
		if raw == nil {
			continue
		}
		cur.Time[i] = f.Head.Time(i)
		cur.Updated[i], cur.Inhabited[i] = world.Strip(raw, doc)
		h, err := wr.Put(raw, prev.Chunk[i])
		if err != nil {
			return res, err
		}
		cur.Chunk[i] = h
		res.n++
		if h == prev.Chunk[i] {
			cur.Surface[i] = prev.Surface[i]
			continue
		}
		if prev.Chunk[i].IsZero() {
			res.fresh++
		} else {
			res.changed++
		}
		if rf.Kind != "region" {
			continue
		}
		if !prev.Chunk[i].IsZero() {
			res.diffs = append(res.diffs, changed{rf.Dim(), cx, cz, prev.Chunk[i], h})
		}
		ch, err := world.ParseChunk(doc)
		if err != nil {
			if !errors.Is(err, world.ErrNoBlocks) {
				res.problems = append(res.problems, fmt.Sprintf("chunk %d, %d in %s has blocks chunkback cannot read: %v", cx, cz, name, err))
			}
			continue
		}
		if ch.Full {
			if cur.Surface[i], err = wr.Put(world.SurfaceOf(ch, roofed(rf.Dim())).Encode(), prev.Surface[i]); err != nil {
				return res, err
			}
		}
	}
	b, n := cur.encode()
	if n == 0 && !hadOld {
		return res, nil // a region file without chunks
	}
	if k.Tree, err = wr.Put(b, old.Tree); err != nil {
		return res, err
	}
	res.known = k
	return res, nil
}

func roofed(dim string) bool { return strings.Contains(dim, "nether") }

const partSize = 4 << 20

func (e *Engine) readFile(pf world.PlainFile, old File, had bool, wr *store.Writer) (File, []byte, error) {
	f := File{Root: pf.Root, Path: pf.Rel}
	var b []byte
	for try := 0; ; try++ {
		st, err := os.Stat(pf.Path)
		if err != nil {
			return f, nil, err
		}
		if b, err = os.ReadFile(pf.Path); err != nil {
			return f, nil, err
		}
		st2, err := os.Stat(pf.Path)
		if err != nil {
			return f, nil, err
		}
		f.Size, f.MTime = int64(len(b)), st2.ModTime().UnixMilli()
		if st.ModTime().Equal(st2.ModTime()) && st2.Size() == int64(len(b)) || try == readTries {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for i := 0; i == 0 || i*partSize < len(b); i++ {
		var base Hash
		if had && i < len(old.Parts) {
			base = old.Parts[i]
		}
		h, err := wr.Put(b[i*partSize:min((i+1)*partSize, len(b))], base)
		if err != nil {
			return f, nil, err
		}
		f.Parts = append(f.Parts, h)
	}
	return f, b, nil
}
