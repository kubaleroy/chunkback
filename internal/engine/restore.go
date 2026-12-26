package engine

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/world"
)

// Area is a box in block coordinates, inclusive on all sides.
type Area struct {
	Dim string `json:"dim"`
	X1  int    `json:"x1"`
	Z1  int    `json:"z1"`
	X2  int    `json:"x2"`
	Z2  int    `json:"z2"`
	Y1  int    `json:"y1"`
	Y2  int    `json:"y2"`
	// Height says that Y1 and Y2 count even if both are 0, which else means any height.
	Height bool `json:"height,omitempty"`
}

func (a *Area) normalise() {
	// Beyond the edge of any world, but small enough to calculate with.
	for _, v := range []*int{&a.X1, &a.Z1, &a.X2, &a.Z2} {
		*v = min(max(*v, -1<<25), 1<<25)
	}
	if a.X1 > a.X2 {
		a.X1, a.X2 = a.X2, a.X1
	}
	if a.Z1 > a.Z2 {
		a.Z1, a.Z2 = a.Z2, a.Z1
	}
	if a.Y1 == 0 && a.Y2 == 0 && !a.Height {
		a.Y1, a.Y2 = -4096, 4096
	}
	if a.Y1 > a.Y2 {
		a.Y1, a.Y2 = a.Y2, a.Y1
	}
	if a.Dim == "" {
		a.Dim = "minecraft:overworld"
	}
	if !strings.Contains(a.Dim, ":") {
		if a.Dim == "nether" || a.Dim == "end" {
			a.Dim = "the_" + a.Dim
		}
		a.Dim = "minecraft:" + a.Dim
	}
}

// Result says what a restore did.
type Result struct {
	Before   string   `json:"before"` // snapshot taken just before, to undo
	Live     bool     `json:"live"`
	Chunks   int      `json:"chunks"`
	Blocks   int      `json:"blocks,omitempty"`
	Entities int      `json:"entities,omitempty"`
	Missing  int      `json:"missing,omitempty"` // chunks the snapshot does not have
	Differ   int      `json:"differ,omitempty"`  // blocks still different afterwards
	Notes    []string `json:"notes,omitempty"`
}

// begin takes the locks, the safety snapshot and checks versions.
func (e *Engine) begin(src *Snapshot, what string) (pre *Snapshot, w *world.World, done func(), err error) {
	e.busy.Lock()
	unlock, err := e.Store.Lock(true, 30*time.Second)
	if err != nil {
		e.busy.Unlock()
		return nil, nil, nil, err
	}
	done = func() { unlock(); e.busy.Unlock() }
	fail := func(err error) (*Snapshot, *world.World, func(), error) {
		done()
		return nil, nil, nil, err
	}
	if w, err = world.Open(e.Opt.World); err != nil {
		return fail(err)
	}
	label := "Before restoring " + what
	if src != nil {
		label += " from " + src.Time.Local().Format("2 Jan 2006 15:04")
	}
	if pre, err = e.snapshot(SnapshotOptions{Reason: "before-restore", Label: label}); err != nil {
		return fail(fmt.Errorf("nothing was restored, because the current state could not be saved first: %w", err))
	}
	if src != nil && src.World.DataVersion > pre.World.DataVersion && pre.World.DataVersion != 0 {
		return fail(fmt.Errorf("the snapshot is from Minecraft %s, newer than this world (%s); the game cannot load that", src.World.Version, pre.World.Version))
	}
	return pre, w, done, nil
}

// RestoreArea puts whole chunks back by rewriting region files. The world must
// not be open in a server; see RestoreLive for that.
func (e *Engine) RestoreArea(src *Snapshot, a Area) (*Result, error) {
	a.normalise()
	if a.Y1 > -4096 || a.Y2 < 4096 {
		return nil, errors.New("a height range only works while the server is running, with RCON set up")
	}
	release, err := e.hold()
	if err != nil {
		return nil, err
	}
	defer release()
	pre, w, done, err := e.begin(src, fmt.Sprintf("%s %d, %d to %d, %d", a.Dim, a.X1, a.Z1, a.X2, a.Z2))
	if err != nil {
		return nil, err
	}
	defer done()
	cx1, cz1, cx2, cz2 := a.X1>>4, a.Z1>>4, a.X2>>4, a.Z2>>4
	st, err := e.TreeOf(src)
	if err != nil {
		return nil, err
	}
	pt, err := e.TreeOf(pre)
	if err != nil {
		return nil, err
	}
	res := &Result{Before: pre.ID}
	// Terrain decides which chunks take part; entities and points of interest follow.
	take := map[[2]int]bool{}
	var regs [][2]int
	for _, r := range st.Regions {
		if r.Kind != "region" || r.Dim() != a.Dim || r.X < cx1>>5 || r.X > cx2>>5 || r.Z < cz1>>5 || r.Z > cz2>>5 {
			continue
		}
		sl, err := e.slots(r.Tree)
		if err != nil {
			return nil, err
		}
		n := len(take)
		for i := range anvil.Slots {
			x, z := r.X*32+i&31, r.Z*32+i>>5
			if x >= cx1 && x <= cx2 && z >= cz1 && z <= cz2 && !sl.Chunk[i].IsZero() {
				take[[2]int{x, z}] = true
			}
		}
		if len(take) > n {
			regs = append(regs, [2]int{r.X, r.Z})
		}
	}
	res.Missing = (cx2-cx1+1)*(cz2-cz1+1) - len(take)
	if len(take) == 0 {
		return nil, errors.New("that snapshot has no chunks in this area")
	}
	root, dir := "", ""
	found := false
	for _, t := range []*Tree{pt, st} { // where the dimension is now, or else was
		for _, r := range t.Regions {
			if r.Dim() == a.Dim && !found {
				root, dir, found = r.Root, r.Dir, true
			}
		}
	}
	type work struct {
		path      string
		kind      string
		rx, rz    int
		from, cur *Slots
	}
	var todo []work
	for _, q := range regs {
		for _, kind := range world.Kinds {
			k := work{kind: kind, rx: q[0], rz: q[1]}
			if k.from, err = e.regionSlots(st, a.Dim, kind, k.rx, k.rz); err != nil {
				return nil, err
			}
			if k.cur, err = e.regionSlots(pt, a.Dim, kind, k.rx, k.rz); err != nil {
				return nil, err
			}
			if k.from == nil && k.cur == nil {
				continue
			}
			k.path = filepath.Join(w.RootDir(root), filepath.FromSlash(dir), kind, anvil.FileName(k.rx, k.rz))
			if err := saved(k.path, k.cur); err != nil {
				return nil, fmt.Errorf("nothing was restored: %w", err)
			}
			todo = append(todo, k)
		}
	}
	if err := e.mustBeClosed(); err != nil { // a server whose lock cannot be seen may have started meanwhile
		return nil, err
	}
	for _, k := range todo {
		n, notes, err := e.rewrite(k.path, k.cur, func(i int) (bool, Hash, *Slots) {
			if !take[[2]int{k.rx*32 + i&31, k.rz*32 + i>>5}] {
				return false, Hash{}, nil
			}
			if k.from == nil {
				return true, Hash{}, nil
			}
			return true, k.from.Chunk[i], k.from
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w. Part of the area may have been restored; the state before is in snapshot %s", k.path, err, pre.ID)
		}
		res.Notes = append(res.Notes, notes...)
		if k.kind == "region" {
			res.Chunks += n
		}
	}
	return res, nil
}

// saved makes sure that a region file about to be replaced is in the snapshot
// taken just before, whose content is cur. It is not if it is excluded.
func saved(path string, cur *Slots) error {
	f, err := anvil.Open(path)
	var pe *fs.PathError
	if os.IsNotExist(err) || err != nil && !errors.As(err, &pe) {
		return nil // nothing there, or damaged
	}
	if err != nil {
		return err
	}
	defer f.Close()
	for i := range anvil.Slots {
		if cur == nil && f.Head.Loc(i) != 0 {
			return fmt.Errorf("%s is not in the snapshot of the current state, so there would be no way back. Is it excluded in chunkback.toml?", path)
		}
	}
	return nil
}

// hold keeps servers from starting on the world until release is called.
func (e *Engine) hold() (release func(), err error) {
	if err := e.mustBeClosed(); err != nil {
		return nil, err
	}
	w, err := world.Open(e.Opt.World)
	if err != nil {
		return nil, err
	}
	return w.Hold()
}

// Running reports whether a server has the world open. The lock on the world
// cannot always be seen (network folders, Docker Desktop, separate machines),
// so a server that answers on RCON counts as well.
func (e *Engine) Running(w *world.World) (bool, error) {
	used, err := w.InUse()
	if used || err != nil || e.Opt.RCON == "" {
		return used, err
	}
	c, err := e.Server()
	if err == nil {
		c.Close()
	}
	var ne *net.OpError // anything but a failure to connect means somebody is there
	return !errors.As(err, &ne) || ne.Op != "dial", nil
}

func (e *Engine) mustBeClosed() error {
	w, err := world.Open(e.Opt.World)
	if err != nil {
		return err
	}
	used, err := e.Running(w)
	if err != nil {
		return err
	}
	if used {
		return world.ErrInUse
	}
	return nil
}

func (e *Engine) regionSlots(t *Tree, dim, kind string, x, z int) (*Slots, error) {
	for _, r := range t.Regions {
		if r.Kind == kind && r.X == x && r.Z == z && r.Dim() == dim {
			return e.slots(r.Tree)
		}
	}
	return nil, nil
}

func (e *Engine) entry(sl *Slots, i int) (*anvil.Entry, error) {
	b, err := e.Store.Get(sl.Chunk[i])
	if err != nil {
		return nil, err
	}
	if b, err = world.Restamp(b, sl.Updated[i], sl.Inhabited[i]); err != nil {
		return nil, err
	}
	return &anvil.Entry{Raw: b, Time: sl.Time[i]}, nil
}

// rewrite replaces some chunks of a region file and leaves the rest as they
// are. pick says for each slot whether to replace it and with what; a zero
// hash removes it. Chunks that are damaged on disk come from good.
func (e *Engine) rewrite(path string, good *Slots, pick func(i int) (bool, Hash, *Slots)) (n int, notes []string, err error) {
	var out [anvil.Slots]*anvil.Entry
	f, ferr := anvil.Open(path)
	var pe *fs.PathError
	if ferr == nil {
		defer f.Close()
	} else if !os.IsNotExist(ferr) && errors.As(ferr, &pe) {
		return 0, nil, ferr // it may well be fine, but cannot be read right now
	} else if !os.IsNotExist(ferr) {
		notes = append(notes, filepath.Base(path)+" was damaged and was rebuilt from the last good snapshot")
	}
	now := uint32(time.Now().Unix())
	for i := range anvil.Slots {
		if replace, h, sl := pick(i); replace {
			if h.IsZero() {
				continue
			}
			if out[i], err = e.entry(sl, i); err != nil {
				return n, notes, err
			}
			out[i].Time = now
			n++
			continue
		}
		var rerr error
		if ferr == nil {
			if out[i], rerr = f.ReadPacked(i); rerr == nil {
				continue
			}
		}
		if good != nil && !good.Chunk[i].IsZero() {
			if out[i], err = e.entry(good, i); err != nil {
				return n, notes, err
			}
		} else if rerr != nil {
			notes = append(notes, fmt.Sprintf("slot %d of %s was damaged beyond reading and is empty now: %v", i, filepath.Base(path), rerr))
		}
	}
	if f != nil {
		f.Close() // Windows cannot replace an open file
	}
	if err := anvil.MkdirAll(filepath.Dir(path)); err != nil {
		return n, notes, err
	}
	return n, notes, anvil.Write(path, &out)
}

// Damaged lists chunks that could not be read at the last snapshot.
type Damaged struct {
	Path   string
	CX, CZ int
	CanFix bool
	key    string
	slot   int
}

func (e *Engine) damaged(t *Tree) ([]Damaged, error) {
	var out []Damaged
	state := e.loadState()
	for _, r := range t.Regions {
		k := state[r.key()]
		if k == nil || len(k.Bad) == 0 {
			continue
		}
		sl, err := e.slots(r.Tree)
		if err != nil {
			return nil, err
		}
		for _, i := range k.Bad {
			out = append(out, Damaged{
				Path: strings.TrimPrefix(r.Dir+"/"+r.Kind+"/"+anvil.FileName(r.X, r.Z), "/"),
				CX:   r.X*32 + i&31, CZ: r.Z*32 + i>>5, CanFix: !sl.Chunk[i].IsZero(), key: r.key(), slot: i})
		}
	}
	return out, nil
}

// Repair replaces damaged chunks with their last good version. Chunks without
// one are left alone. With dry it only reports.
func (e *Engine) Repair(dry bool) ([]Damaged, *Result, error) {
	if !dry {
		release, err := e.hold()
		if err != nil {
			return nil, nil, err
		}
		defer release()
	}
	pre, w, done, err := e.begin(nil, "damaged chunks")
	if err != nil {
		return nil, nil, err
	}
	defer done()
	t, err := e.TreeOf(pre)
	if err != nil {
		return nil, nil, err
	}
	bad, err := e.damaged(t)
	if err != nil || dry || len(bad) == 0 {
		return bad, nil, err
	}
	res := &Result{Before: pre.ID}
	for _, r := range t.Regions {
		fix := map[int]bool{}
		for _, d := range bad {
			if d.key == r.key() && d.CanFix {
				fix[d.slot] = true
			}
		}
		if len(fix) == 0 {
			continue
		}
		sl, err := e.slots(r.Tree)
		if err != nil {
			return bad, nil, err
		}
		p := filepath.Join(w.RootDir(r.Root), filepath.FromSlash(r.Dir), r.Kind, anvil.FileName(r.X, r.Z))
		n, notes, err := e.rewrite(p, sl, func(i int) (bool, Hash, *Slots) { return fix[i], sl.Chunk[i], sl })
		if err != nil {
			return bad, nil, err
		}
		res.Chunks += n
		res.Notes = append(res.Notes, notes...)
	}
	return bad, res, nil
}

// Export writes a complete world to a new folder.
func (e *Engine) Export(s *Snapshot, dir string) error {
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	unlock, err := e.Store.Lock(false, 30*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	return e.export(s, dir)
}

func (e *Engine) export(s *Snapshot, dir string) error {
	t, err := e.TreeOf(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range t.Files {
		p := filepath.Join(dir+f.Root, filepath.FromSlash(f.Path))
		b, err := e.ReadFile(&f)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
		m := time.UnixMilli(f.MTime)
		_ = os.Chtimes(p, m, m)
	}
	return e.each(len(t.Regions), func(k int) error {
		r := t.Regions[k]
		p := filepath.Join(dir+r.Root, filepath.FromSlash(r.Dir), r.Kind, anvil.FileName(r.X, r.Z))
		sl, err := e.slots(r.Tree)
		if err != nil {
			return err
		}
		var out [anvil.Slots]*anvil.Entry
		for i := range out {
			if !sl.Chunk[i].IsZero() {
				if out[i], err = e.entry(sl, i); err != nil {
					return fmt.Errorf("%s: %w", p, err)
				}
			}
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return anvil.Write(p, &out)
	})
}

// RestoreWorld swaps the whole world for a snapshot. The current folder is
// renamed, not deleted, and its new name is returned.
func (e *Engine) RestoreWorld(src *Snapshot) (*Result, string, error) {
	release, err := e.hold()
	if err != nil {
		return nil, "", err
	}
	defer release()
	pre, w, done, err := e.begin(nil, "the whole world")
	if err != nil {
		return nil, "", err
	}
	defer done()
	for _, r := range w.Roots {
		if inside(r.Dir, e.Store.Dir) {
			return nil, "", fmt.Errorf("the repository is inside the world folder and would be moved away with it. Move it out of %s first, or use chunkback export", r.Dir)
		}
	}
	stamp := time.Now().Format("20060102-150405")
	fresh, aside := w.Dir+".chunkback-new-"+stamp, w.Dir+".before-restore-"+stamp
	clean := func() {
		for _, k := range []string{"", "_nether", "_the_end"} {
			os.RemoveAll(fresh + k)
		}
	}
	if _, _, err := w.Scan(e.skip); err != nil { // to know about links
		return nil, "", err
	}
	links := w.Links
	if err := e.export(src, fresh); err != nil {
		clean()
		return nil, "", err
	}
	if runtime.GOOS == "windows" { // which cannot rename a folder with an open file in it
		release()
	}
	if err := e.mustBeClosed(); err != nil { // a server whose lock cannot be seen may have started meanwhile
		clean()
		return nil, "", err
	}
	var swapped []string
	undo := func(err error) (*Result, string, error) {
		for _, k := range slices.Backward(swapped) {
			os.Rename(w.Dir+k, fresh+k)
			if e2 := os.Rename(aside+k, w.Dir+k); e2 != nil {
				return nil, "", fmt.Errorf("%w. The previous world is in %s and could not be put back: %v", err, aside+k, e2)
			}
		}
		clean()
		return nil, "", fmt.Errorf("the world was not changed: %w", err)
	}
	keys := map[string]bool{"": true}
	for _, r := range w.Roots {
		keys[r.Key] = true
	}
	// The world itself comes last: until then its lock keeps servers out.
	for _, k := range []string{"_nether", "_the_end", ""} {
		_, err := os.Stat(fresh + k)
		has := err == nil
		if !has && !keys[k] {
			continue
		}
		if keys[k] {
			if err := os.Rename(w.Dir+k, aside+k); err != nil {
				return undo(err)
			}
		}
		if has {
			if st, err := os.Stat(aside + k); err == nil {
				matchOwner(fresh+k, st)
			}
			if err := os.Rename(fresh+k, w.Dir+k); err != nil {
				if keys[k] {
					swapped = append(swapped, k)
				}
				return undo(err)
			}
		}
		swapped = append(swapped, k)
	}
	res := &Result{Before: pre.ID, Chunks: src.Chunks}
	for _, l := range links {
		res.Notes = append(res.Notes, l+" was a link and is not part of the restored world")
	}
	return res, aside, nil
}

func inside(dir, p string) bool {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && filepath.IsLocal(rel)
}

// inventoryKeys are the parts of a player's data that a death takes away.
var inventoryKeys = []string{"Inventory", "equipment", "XpLevel", "XpP", "XpTotal", "Score"}

// FindPlayer returns a player's file in a snapshot, by name or UUID.
func (e *Engine) FindPlayer(s *Snapshot, who string) (world.Player, *File, error) {
	t, err := e.TreeOf(s)
	if err != nil {
		return world.Player{}, nil, err
	}
	for _, p := range s.Players {
		if strings.EqualFold(p.UUID, who) || p.Name != "" && strings.EqualFold(p.Name, who) {
			for i, f := range t.Files {
				if id, ok := world.PlayerUUID(f.Path); ok && f.Root == "" && id == p.UUID {
					return p, &t.Files[i], nil
				}
			}
		}
	}
	return world.Player{}, nil, fmt.Errorf("the snapshot has no player %q", who)
}

// RestorePlayer gives a player back their inventory and experience, or with
// everything set their whole state including position and ender chest. The
// player must be offline, because the server overwrites the file when they leave.
func (e *Engine) RestorePlayer(src *Snapshot, who string, everything bool) (*Result, error) {
	p, f, err := e.FindPlayer(src, who)
	if err != nil {
		return nil, err
	}
	label := p.Name
	if label == "" {
		label = p.UUID
	}
	pre, w, done, err := e.begin(src, "player "+label)
	if err != nil {
		return nil, err
	}
	defer done()
	res := &Result{Before: pre.ID}
	used, err := e.Running(w)
	if err != nil {
		return nil, err
	}
	if !used {
		release, err := w.Hold()
		if err != nil {
			return nil, err
		}
		defer release()
	} else {
		res.Live = true
		c, err := e.Server()
		if err != nil {
			return nil, fmt.Errorf("the server is running, and without RCON there is no way to tell whether %s is online: %w", label, err)
		}
		defer c.Close()
		out, err := c.Run("list uuids")
		if err != nil {
			return nil, err
		}
		if strings.Contains(strings.ToLower(out), strings.ToLower(p.UUID)) {
			return nil, fmt.Errorf("%s is online; they have to leave the server first", label)
		}
		if !strings.Contains(out, "online") {
			return nil, fmt.Errorf("the server's list of players could not be read: %q", out)
		}
	}
	b, err := e.ReadFile(f)
	if err != nil {
		return nil, err
	}
	old, err := world.ParseDat(b)
	if err != nil {
		return nil, err
	}
	dir := "playerdata"
	if st, err := os.Stat(filepath.Join(w.Dir, "players", "data")); err == nil && st.IsDir() {
		dir = "players/data"
	}
	path := filepath.Join(w.Dir, filepath.FromSlash(dir), p.UUID+".dat")
	if !everything {
		cb, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("the player has no current data to put the inventory into: %w", err)
		}
		cur, err := world.ParseDat(cb)
		if err != nil {
			return nil, fmt.Errorf("the player's current data is damaged, so only a full restore is possible: %w", err)
		}
		if cur.Int("DataVersion") != old.Int("DataVersion") {
			return nil, errors.New("the snapshot is from another version of Minecraft, so only a full restore of the player is possible")
		}
		for _, k := range inventoryKeys {
			delete(cur, k)
			if v, ok := old[k]; ok {
				cur[k] = v
			}
		}
		raw, err := nbt.Encode(cur)
		if err != nil {
			return nil, err
		}
		var z bytes.Buffer
		g := gzip.NewWriter(&z)
		g.Write(raw)
		g.Close()
		b = z.Bytes()
	}
	return res, anvil.WriteFileAtomic(path, b, 0o644)
}

// Restore puts an area back, through the running server if there is one.
func (e *Engine) Restore(src *Snapshot, a Area) (*Result, error) {
	switch err := e.mustBeClosed(); {
	case errors.Is(err, world.ErrInUse) && e.Opt.RCON != "":
		return e.RestoreLive(src, a)
	case err != nil:
		return nil, err
	}
	return e.RestoreArea(src, a)
}

// Verify reads everything back and says which snapshots are affected by damage.
func (e *Engine) Verify(progress func(done, total int)) ([]string, error) {
	bad := e.Store.Verify(progress)
	all, err := e.List()
	if err != nil {
		return nil, err
	}
	var out []string
	hurt := map[Hash]int{}
	for _, s := range all {
		used, err := e.used([]*Snapshot{s})
		if err != nil {
			out = append(out, fmt.Sprintf("snapshot %s: %v", s.ID, err))
			continue
		}
		n := 0
		for h := range used {
			if _, broken := bad[h]; broken || !e.Store.Has(h) {
				n++
				hurt[h]++
			}
		}
		if n > 0 {
			out = append(out, fmt.Sprintf("snapshot %s: %d pieces of data are damaged", s.ID, n))
		}
	}
	for h, err := range bad {
		if hurt[h] == 0 {
			out = append(out, fmt.Sprintf("unused data: %v", err))
		}
	}
	return out, nil
}
