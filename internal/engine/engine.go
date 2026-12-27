package engine

import (
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/rcon"
	"github.com/kubaleroy/chunkback/internal/share"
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

	ask  func(used bool) (problem string) // asks the server to save
	busy sync.Mutex                       // one snapshot, restore or prune at a time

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
	e := &Engine{Store: s, Opt: o, meta: map[string]cachedMeta{}, slotCache: map[Hash]*Slots{}, diffCache: map[[2]Hash][]Site{}}
	e.ask = e.flush
	return e
}

// known is what the last snapshot saw in a region file. A chunk whose header
// entry has not changed since does not have to be read again.
type known struct {
	Head anvil.Header
	Tree Hash
	At   int64 // Unix seconds just before the file was read
	Bad  []int // slots that could not be read
	Mod  int64 // modification time and size of the file
	Size int64
}

const stateVersion = 2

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
	if gob.NewDecoder(f).Decode(&st) != nil || st.Version != stateVersion || st.Regions == nil {
		return map[string]*known{}
	}
	return st.Regions
}

func (e *Engine) saveState(m map[string]*known) {
	f, err := os.CreateTemp(filepath.Dir(e.statePath()), "state-*.tmp")
	if err != nil {
		return
	}
	err = gob.NewEncoder(f).Encode(stateFile{stateVersion, m})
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

// skipAny is skip for a path of which the folders were not looked at one by one.
func (e *Engine) skipAny(rel string) bool {
	for ; rel != "." && rel != "/"; rel = path.Dir(rel) {
		if e.skip(rel) {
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

// Skipped is returned instead of a snapshot when the world has not changed, but
// there was a problem in finding out.
type Skipped struct{ Problem string }

func (s *Skipped) Error() string { return s.Problem }

// Snapshot records the current state of the world. With SkipUnchanged it
// returns neither a snapshot nor an error if there is nothing new.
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
	e.Store.Clean()
	w, err := world.Open(e.Opt.World)
	if err != nil {
		return nil, err
	}
	used, err := e.Running(w)
	if err != nil {
		e.Opt.Logf("cannot tell whether a server is running: %v", err)
		used = true
	}
	all, lost, err := e.list()
	if err != nil {
		return nil, err
	}
	s := &Snapshot{Reason: o.Reason, Label: o.Label, Pinned: o.Pinned}
	for id := range lost {
		s.Problems = append(s.Problems, "the description of snapshot "+id+" is damaged and it cannot be used; see chunkback verify")
	}
	var prev, last *Snapshot
	if len(all) > 0 {
		last = all[len(all)-1]
	}
	prevRegion, prevFile := map[string]Region{}, map[string]File{}
	prevDim := map[string]Region{} // updating a world to 26.1 moves its folders
	for _, p := range slices.Backward(all) {
		t, err := e.TreeOf(p)
		if err != nil {
			s.Problems = append(s.Problems, fmt.Sprintf("snapshot %s %s: %v", p.ID, afreshText, err))
			continue
		}
		prev = p
		for _, r := range t.Regions {
			prevRegion[r.key()] = r
			prevDim[r.dimKey()] = r
		}
		for _, f := range t.Files {
			prevFile[f.Root+"|"+f.Path] = f
		}
		break
	}
	unsaved := e.ask(used)
	s.stale = unsaved != ""
	s.Time = time.Now().UTC().Truncate(time.Second)
	if last != nil && !s.Time.After(last.Time) {
		if last.Time.Sub(s.Time) > 10*time.Minute {
			s.Problems = append(s.Problems, "the clock of this computer is behind the time of the snapshots before, so the time of this one is not right")
		}
		s.Time = last.Time.Add(time.Second)
	}
	s.ID = s.Time.Format(idFormat)
	found, err := w.Scan(e.skip)
	if err != nil {
		return nil, err
	}
	// What could not be looked at stays as it was, instead of seeming deleted.
	under := func(root, rel string) bool {
		for _, u := range found.Unread {
			if u.Root == root && (rel == u.Rel || strings.HasPrefix(rel, u.Rel+"/")) {
				return true
			}
		}
		return false
	}
	keptFiles := []File{}
	for k, f := range prevFile {
		if under(f.Root, f.Path) {
			keptFiles = append(keptFiles, f)
			delete(prevFile, k)
		}
	}
	regions, files := found.Regions, e.reappeared(w, found.Files, prevFile)
	for _, n := range found.Renamed {
		s.Problems = append(s.Problems, fmt.Sprintf("the name of %s has characters that are not valid UTF-8; the snapshot has it under this changed name", n))
	}
	state := e.loadState()
	next := map[string]*known{}
	wr := e.Store.NewWriter()
	defer wr.Abort()

	var mu sync.Mutex
	tree := &Tree{Regions: make([]Region, 0, len(regions)), Files: keptFiles}
	var diffs []changed
	var firstErr error
	jobs := make(chan world.RegionFile)
	var wg sync.WaitGroup
	done, gone, healed := 0, 0, 0
	for range e.Opt.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rf := range jobs {
				mu.Lock()
				stop := firstErr != nil
				mu.Unlock()
				if stop {
					continue
				}
				r := Region{Root: rf.Root, Dir: rf.Dir, Kind: rf.Kind, X: rf.X, Z: rf.Z}
				old, hadOld := prevRegion[r.key()]
				if !hadOld {
					old, hadOld = prevDim[r.dimKey()]
				}
				kn := state[r.key()]
				if o.Full || !hadOld || kn == nil || kn.Tree != old.Tree {
					kn = nil
				}
				res, err := e.readRegion(rf, old, hadOld, kn, wr, used)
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
					gone += res.gone
					healed += res.healed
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
	for _, u := range found.Unread {
		s.Problems = append(s.Problems, fmt.Sprintf("%s could not be read, kept what the previous snapshot has of it: %v", u.Rel, reason(u.Err)))
	}
	have, haveDim := map[string]bool{}, map[string]bool{}
	for _, r := range tree.Regions {
		have[r.key()], haveDim[r.dimKey()] = true, true
	}
	missing := map[string]int{}
	for k, r := range prevRegion {
		rel := path.Join(r.Dir, r.Kind, anvil.FileName(r.X, r.Z))
		if have[k] {
			continue
		}
		if under(r.Root, rel) {
			tree.Regions = append(tree.Regions, r)
			if r.Kind == "region" {
				s.Chunks += r.N
			}
		} else if r.Kind == "region" && r.N > 0 && !haveDim[r.dimKey()] && !e.skipAny(rel) {
			missing[r.Dim()]++
		}
	}
	for dim, n := range missing {
		s.Problems = append(s.Problems, fmt.Sprintf("%d region files of %s%s %s", n, dim, goneText, prev.ID))
	}
	filesChanged := len(files) != len(prevFile)
	names := w.Names()
	for _, pf := range files {
		old, had := prevFile[pf.Root+"|"+pf.Rel]
		if !e.allStored(old.Parts) {
			healed++
		}
		f, content, err := e.readFile(pf, old, had && !o.Full, wr)
		if os.IsNotExist(err) {
			filesChanged = filesChanged || had
			continue
		}
		if se, ok := err.(storeError); ok {
			return nil, se.error
		}
		if err != nil {
			err = reason(err)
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
	sort.Strings(s.Problems)
	if o.SkipUnchanged && prev != nil && prev == last && s.Changed+s.NewChunk+gone+healed == 0 && !filesChanged && !regionsGone && sameProblems(s.Problems, prev.Problems) {
		if unsaved != "" {
			return nil, &Skipped{unsaved}
		}
		return nil, nil
	}
	if unsaved != "" {
		s.Problems = append([]string{unsavedText + unsaved}, s.Problems...)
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
		s.Problems = append(s.Problems, sitesText+err.Error())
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

// These mark problems that are only true for one snapshot.
const (
	goneText    = " are gone since snapshot"
	unsavedText = "The world was not saved first: "
	afreshText  = "cannot be read, so this one starts afresh"
	againText   = "in the repository is damaged; all of it was read again"
	sitesText   = "could not work out what changed: "
)

func passing(problem string) bool {
	for _, t := range []string{goneText, unsavedText, afreshText, againText, sitesText} {
		if strings.Contains(problem, t) {
			return true
		}
	}
	return false
}

func sameProblems(now, before []string) bool {
	var b []string
	for _, p := range before {
		if !passing(p) {
			b = append(b, p)
		}
	}
	return slices.Equal(now, b)
}

// reason is an error without the path, which the message has already.
func reason(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// reappeared adds files that the previous snapshot has and the scan just
// missed: the game replaces level.dat and player files by renaming twice, so
// they do not exist for a moment.
func (e *Engine) reappeared(w *world.World, files []world.PlainFile, prev map[string]File) []world.PlainFile {
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		seen[f.Root+"|"+f.Rel] = true
	}
	for k, f := range prev {
		if seen[k] || e.skipAny(f.Path) {
			continue
		}
		p := filepath.Join(w.RootDir(f.Root), filepath.FromSlash(f.Path))
		if st, err := statSoon(p); err == nil && st.Mode().IsRegular() {
			files = append(files, world.PlainFile{Root: f.Root, Rel: f.Path, Path: p})
		}
	}
	return files
}

// statSoon waits a little for a file that seems to be in the middle of being
// replaced.
func statSoon(p string) (os.FileInfo, error) {
	for try := 0; ; try++ {
		st, err := os.Stat(p)
		if !os.IsNotExist(err) || try == 10 {
			return st, err
		}
		if _, err2 := os.Lstat(p + "_old"); err2 != nil {
			return os.Stat(p) // it may have come back between the two looks
		}
		time.Sleep(20 * time.Millisecond)
	}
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
	gone     int
	healed   int // unchanged, but the repository had lost it
	diffs    []changed
	problems []string
}

const (
	readTries   = 5
	maxProblems = 10 // spelled out per region file
)

func (e *Engine) readRegion(rf world.RegionFile, old Region, hadOld bool, kn *known, wr *store.Writer, live bool) (res regionResult, err error) {
	name := rf.Kind + "/" + anvil.FileName(rf.X, rf.Z)
	if rf.Dir != "" {
		name = rf.Dir + "/" + name
	}
	at := time.Now().Unix()
	prev := &Slots{}
	if hadOld {
		if prev, err = e.slots(old.Tree); err != nil {
			res.problems = append(res.problems, fmt.Sprintf("the last version of %s %s", name, againText))
			prev, kn, hadOld, err = &Slots{}, nil, false, nil
		}
	}
	keepOld := func(why error) regionResult {
		if !hadOld {
			res.problems = append(res.problems, fmt.Sprintf("%s could not be read: %v", name, reason(why)))
			return res
		}
		res.problems = append(res.problems, fmt.Sprintf("%s could not be read, kept the previous version: %v", name, reason(why)))
		res.known, res.n = &known{Tree: old.Tree}, old.N
		for i := range prev.Chunk {
			if !prev.Chunk[i].IsZero() {
				res.known.Bad = append(res.known.Bad, i)
			}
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
	if hadOld && old.N > 0 && wiped(f, prev) {
		return keepOld(errors.New("its list of chunks is empty")), nil
	}
	k := &known{At: at, Head: f.Head, Mod: f.ModTime().UnixNano(), Size: f.Size()}
	if kn != nil && kn.Head == f.Head && (kn.Mod != k.Mod || kn.Size != k.Size) {
		kn = nil // somebody other than the game wrote to it
	}
	waits, complaints := 25, 0
	complain := func(msg string) {
		if complaints++; complaints <= maxProblems {
			res.problems = append(res.problems, msg)
		}
	}
	bad := map[int]bool{}
	if kn != nil {
		for _, i := range kn.Bad {
			bad[i] = true
		}
	}
	cur := &Slots{}
	for i := range anvil.Slots {
		if kn != nil && !bad[i] && f.Head.Loc(i) == kn.Head.Loc(i) && f.Head.Time(i) == kn.Head.Time(i) && int64(f.Head.Time(i)) < kn.At-2 && e.stored(prev, i) {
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
				if !live || waits == 0 {
					break
				}
				why := cerr
				if cerr = f.Reload(); cerr != nil {
					continue
				}
				if time.Since(f.ModTime()) > 30*time.Second {
					cerr = why // nobody is writing, so it will not get better
					break
				}
				waits--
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
			if moved, err := f.Moved(i); moved {
				if cerr = err; err == nil {
					cerr = errors.New("the server keeps writing to it")
				}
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
			complain(msg)
			continue
		}
		if raw == nil {
			if !prev.Chunk[i].IsZero() {
				res.gone++
			}
			continue
		}
		lost := !e.stored(prev, i)
		cur.Time[i] = f.Head.Time(i)
		cur.Updated[i], cur.Inhabited[i] = world.Strip(raw, doc)
		h, err := wr.Put(raw, prev.Chunk[i])
		if err != nil {
			return res, err
		}
		cur.Chunk[i] = h
		res.n++
		if lost && h == prev.Chunk[i] {
			res.healed++
		}
		if h == prev.Chunk[i] && (prev.Surface[i].IsZero() || e.Store.Has(prev.Surface[i])) {
			cur.Surface[i] = prev.Surface[i]
			continue
		}
		if prev.Chunk[i].IsZero() {
			res.fresh++
		} else if h != prev.Chunk[i] {
			res.changed++
		}
		if rf.Kind != "region" {
			continue
		}
		if !prev.Chunk[i].IsZero() && h != prev.Chunk[i] {
			res.diffs = append(res.diffs, changed{rf.Dim(), cx, cz, prev.Chunk[i], h})
		}
		ch, err := world.ParseChunk(doc)
		if err != nil {
			if !errors.Is(err, world.ErrNoBlocks) {
				complain(fmt.Sprintf("chunk %d, %d in %s has blocks chunkback cannot read: %v", cx, cz, name, err))
			}
			continue
		}
		if ch.Full {
			if cur.Surface[i], err = wr.Put(world.SurfaceOf(ch, roofed(rf.Dim())).Encode(), prev.Surface[i]); err != nil {
				return res, err
			}
		}
	}
	if n := complaints - maxProblems; n > 0 {
		res.problems = append(res.problems, fmt.Sprintf("%d more chunks in %s have problems", n, name))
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

// stored reports whether the repository still has a chunk of the previous
// snapshot in good condition.
func (e *Engine) stored(s *Slots, i int) bool {
	return s.Chunk[i].IsZero() || e.Store.Has(s.Chunk[i]) && (s.Surface[i].IsZero() || e.Store.Has(s.Surface[i]))
}

// wiped tells a region file whose header was lost from one whose chunks the
// game removed one by one, which leaves the time in the header. The time only
// has seconds, so a chunk can go in the second it was last written.
func wiped(f *anvil.File, prev *Slots) bool {
	for i := range anvil.Slots {
		if f.Head.Loc(i) != 0 {
			return false
		}
		if t := f.Head.Time(i); !prev.Chunk[i].IsZero() && t != 0 && (t > prev.Time[i] || t == prev.Time[i] && f.ModTime().Unix() <= int64(t)+1) {
			return false
		}
	}
	return f.Size() == 0 || f.Size() > int64(len(f.Head))
}

func roofed(dim string) bool { return strings.Contains(dim, "nether") }

const partSize = 4 << 20

// readFile stores a plain file. The content is returned for the few files that
// are looked into; others can be any size and are not held in memory.
func (e *Engine) readFile(pf world.PlainFile, old File, trust bool, wr *store.Writer) (File, []byte, error) {
	_, player := world.PlayerUUID(pf.Rel)
	whole := player || pf.Rel == "level.dat"
	var all []byte
	f := File{Root: pf.Root, Path: pf.Rel}
	buf := make([]byte, 0)
	for try := 0; ; try++ {
		st, err := statSoon(pf.Path)
		if err != nil {
			return f, nil, err
		}
		if !st.Mode().IsRegular() {
			return f, nil, errors.New("it is no longer a file")
		}
		// Reading many megabytes again every time is only worth it if asked for.
		if trust && !whole && old.Size > partSize && st.Size() == old.Size && st.ModTime().UnixMilli() == old.MTime && time.Since(st.ModTime()) > time.Minute && e.allStored(old.Parts) {
			return old, nil, nil
		}
		in, err := share.Open(pf.Path)
		if os.IsNotExist(err) && try < readTries {
			continue
		}
		if err != nil {
			return f, nil, err
		}
		if n := int(min(st.Size()+1, partSize)); len(buf) < n {
			buf = make([]byte, n)
		}
		f.Size, f.Parts, all = 0, nil, nil
		for {
			n, err := io.ReadFull(in, buf)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				in.Close()
				return f, nil, err
			}
			if n == len(buf) && n < partSize { // it grew
				buf = append(buf, make([]byte, partSize-n)...)
				m, err := io.ReadFull(in, buf[n:])
				if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
					in.Close()
					return f, nil, err
				}
				n += m
			}
			if n == 0 && len(f.Parts) > 0 {
				break
			}
			var base Hash
			if i := len(f.Parts); i < len(old.Parts) {
				base = old.Parts[i]
			}
			h, err := wr.Put(buf[:n], base)
			if err != nil {
				in.Close()
				return f, nil, storeError{err}
			}
			f.Parts = append(f.Parts, h)
			f.Size += int64(n)
			if whole {
				all = append(all, buf[:n]...)
			}
			if n < partSize {
				break
			}
		}
		in.Close()
		st2, err := os.Stat(pf.Path)
		if os.IsNotExist(err) && try < readTries {
			continue
		}
		if err != nil {
			return f, nil, err
		}
		f.MTime = st2.ModTime().UnixMilli()
		if st.ModTime().Equal(st2.ModTime()) && st2.Size() == f.Size || try == readTries {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return f, all, nil
}

// storeError is a failure to write to the repository rather than to read the
// world.
type storeError struct{ error }

func (e *Engine) allStored(hs []Hash) bool {
	for _, h := range hs {
		if !e.Store.Has(h) {
			return false
		}
	}
	return true
}
