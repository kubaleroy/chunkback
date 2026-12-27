package engine

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/world"
)

// A small world without a game: one section of one block in every chunk.
type fake struct {
	t *testing.T
	e *Engine
}

func newFake(t *testing.T) *fake {
	t.Helper()
	dir := t.TempDir()
	f := &fake{t: t}
	w := filepath.Join(dir, "world")
	if err := os.MkdirAll(filepath.Join(w, "region"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := nbt.Encode(nbt.Compound{"Data": nbt.Compound{"LevelName": "fake", "DataVersion": int32(4671)}})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(w, "level.dat"), b, 0o644)
	repo := filepath.Join(dir, "repo")
	if err := store.Init(repo); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	f.e = New(st, Options{World: w, Workers: 2, Logf: t.Logf})
	return f
}

func (f *fake) path(rel string) string { return filepath.Join(f.e.Opt.World, filepath.FromSlash(rel)) }

func oneBlock(t *testing.T, x, z int, status, block string) []byte {
	t.Helper()
	b, err := nbt.Encode(nbt.Compound{
		"DataVersion": int32(4671), "xPos": int32(x), "zPos": int32(z), "Status": status, "LastUpdate": int64(7), "InhabitedTime": int64(0),
		"sections": nbt.List{Type: nbt.TagCompound, Items: []any{nbt.Compound{"Y": int8(4), "block_states": nbt.Compound{
			"palette": nbt.List{Type: nbt.TagCompound, Items: []any{nbt.Compound{"Name": block}}}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// put writes a region file in which every given chunk consists of one block.
func (f *fake) put(rel, status, block string, chunks ...[2]int) {
	f.t.Helper()
	rx, rz, _ := anvil.ParseName(filepath.Base(rel))
	var out [anvil.Slots]*anvil.Entry
	for _, c := range chunks {
		if c[0]>>5 != rx || c[1]>>5 != rz {
			f.t.Fatal("chunk is not in that region")
		}
		out[anvil.Slot(c[0], c[1])] = &anvil.Entry{Raw: oneBlock(f.t, c[0], c[1], status, block), Time: uint32(time.Now().Unix())}
	}
	os.MkdirAll(filepath.Dir(f.path(rel)), 0o755)
	if err := anvil.Write(f.path(rel), &out); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fake) snap() *Snapshot {
	f.t.Helper()
	s, err := f.e.Snapshot(SnapshotOptions{Reason: "test", Full: true})
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fake) block(rel string, cx, cz int) string {
	f.t.Helper()
	r, err := anvil.Open(f.path(rel))
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Close()
	b, err := r.Chunk(anvil.Slot(cx, cz))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, n := range []string{"stone", "tnt", "dirt"} {
		if strings.Contains(string(b), "minecraft:"+n) {
			return n
		}
	}
	return ""
}

const r00 = "region/r.0.0.mca"

func TestRestoreHugeArea(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	f.put(r00, "full", "minecraft:tnt", [2]int{1, 1})
	for _, a := range []Area{
		{X1: -30_000_000, Z1: -30_000_000, X2: 30_000_000, Z2: 30_000_000},
		{X1: -1 << 63, Z1: -1 << 63, X2: 1<<63 - 1, Z2: 1<<63 - 1},
	} {
		done := make(chan error, 1)
		go func() {
			res, err := f.e.RestoreArea(good, a)
			if err == nil && res.Chunks != 1 {
				err = errors.New("not restored")
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a big area takes for ever")
		}
		if b := f.block(r00, 1, 1); b != "stone" {
			t.Error("got ", b)
		}
	}
	// 2^32 by 2^32 chunks are 0 chunks after an overflow.
	f.e.Opt.RCON = "127.0.0.1:1"
	if _, err := f.e.RestoreLive(good, Area{X2: 1<<36 - 1, Z2: 1<<36 - 1}); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Error("the limit for a running server was bypassed: ", err)
	}
}

func TestHeightZeroIsNotEverything(t *testing.T) {
	a := Area{Height: true}
	if a.normalise(); a.Y1 != 0 || a.Y2 != 0 {
		t.Errorf("y 0 to 0 became %d to %d", a.Y1, a.Y2)
	}
	a = Area{}
	if a.normalise(); a.Y1 != -4096 || a.Y2 != 4096 {
		t.Errorf("no height became %d to %d", a.Y1, a.Y2)
	}
}

// A region file that cannot be opened is not damaged. Rebuilding it from the
// last snapshot would throw away what the snapshot could not read.
func TestUnreadableRegionIsNotReplaced(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1}, [2]int{9, 9})
	good := f.snap()
	os.Remove(f.path(r00))
	if err := os.Symlink("r.0.0.mca", f.path(r00)); err != nil { // fails to open, with any user
		t.Skip(err)
	}
	if _, _, err := f.e.rewrite(f.path(r00), nil, func(int) (bool, Hash, *Slots) { return false, Hash{}, nil }); err == nil {
		t.Error("replaced a file that could not be opened")
	}
	_ = good
}

// Chunks that the safety snapshot does not have, because they are excluded or
// behind a link, must not be overwritten: there would be no way back.
func TestRestoreNeedsSafetySnapshot(t *testing.T) {
	f := newFake(t)
	f.put("DIM-1/"+r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	f.put("DIM-1/"+r00, "full", "minecraft:tnt", [2]int{1, 1})
	f.e.Opt.Exclude = []string{"DIM-1"}
	if _, err := f.e.RestoreArea(good, Area{Dim: "nether", X1: 16, Z1: 16, X2: 20, Z2: 20}); err == nil {
		t.Error("restored over chunks that are in no snapshot")
	}
	if b := f.block("DIM-1/"+r00, 1, 1); b != "tnt" {
		t.Error("got ", b)
	}
}

func TestLinkedRegions(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	os.Rename(f.path("region"), f.path("../elsewhere"))
	if err := os.Symlink("../elsewhere", f.path("region")); err != nil {
		t.Skip(err)
	}
	if s := f.snap(); s.Chunks != 1 {
		t.Errorf("a snapshot of a linked region folder has %d chunks", s.Chunks)
	}
}

func TestRestoreWorldKeepsRepository(t *testing.T) {
	f := newFake(t)
	repo := f.path("backups")
	if err := store.Init(repo); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	f.e.Store = st
	good := f.snap()
	f.e.RestoreWorld(good, false)
	if _, err := os.Stat(filepath.Join(repo, "chunkback.json")); err != nil {
		t.Error("the repository went away with the old world: ", err)
	}
}

func TestRestoreWorld(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	os.MkdirAll(f.path("datapacks/mine"), 0o755)
	os.WriteFile(f.path("datapacks/mine/pack.mcmeta"), []byte("{}"), 0o644)
	good := f.snap()
	f.put(r00, "full", "minecraft:tnt", [2]int{1, 1})
	os.Remove(f.path("datapacks/mine/pack.mcmeta"))
	os.WriteFile(f.path("new.txt"), []byte("new"), 0o644)
	_, aside, err := f.e.RestoreWorld(good, false)
	if err != nil {
		t.Fatal(err)
	}
	if b := f.block(r00, 1, 1); b != "stone" {
		t.Error("got ", b)
	}
	if _, err := os.Stat(f.path("datapacks/mine/pack.mcmeta")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(aside, "new.txt")); err != nil {
		t.Error(err)
	}
}

// A repository can come from somebody else.
func TestSnapshotPathsStayInside(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	tree, err := f.e.TreeOf(good)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Tree){
		"root of a file":   func(t *Tree) { t.Files[0].Root = "/../evil" },
		"path of a file":   func(t *Tree) { t.Files[0].Path = "../evil" },
		"root of a region": func(t *Tree) { t.Regions[0].Root = "/../evil" },
		"dir of a region":  func(t *Tree) { t.Regions[0].Dir = "../evil" },
		"kind of a region": func(t *Tree) { t.Regions[0].Kind = "../evil" },
	} {
		b, _ := json.Marshal(tree)
		bad := &Tree{}
		json.Unmarshal(b, bad)
		change(bad)
		b, _ = json.Marshal(bad)
		w := f.e.Store.NewWriter()
		s := *good
		s.Tree, _ = w.Put(b, Hash{})
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := f.e.Export(&s, filepath.Join(t.TempDir(), "out")); err == nil {
			t.Error("exported outside the folder: ", name)
		}
	}
}

var saveAnswer = "Saving the game (this may take a moment!)Saved the game"

// console is a stand-in for a server's RCON. answer returns false to hang up.
func fakeConsole(t *testing.T, answer func(cmd string) (string, bool)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					var n [4]byte
					if _, err := io.ReadFull(c, n[:]); err != nil {
						return
					}
					b := make([]byte, binary.LittleEndian.Uint32(n[:]))
					if _, err := io.ReadFull(c, b); err != nil {
						return
					}
					kind, out, ok := uint32(2), "", true
					if b[4] == 2 {
						kind = 0
						if cmd := string(b[8 : len(b)-2]); strings.HasPrefix(cmd, "save-all") {
							out = saveAnswer
						} else if out, ok = answer(cmd); !ok {
							return
						}
					}
					r := binary.LittleEndian.AppendUint32(nil, uint32(10+len(out)))
					r = append(r, b[:4]...)
					r = binary.LittleEndian.AppendUint32(r, kind)
					r = append(append(r, out...), 0, 0)
					c.Write(r)
				}
			}()
		}
	}()
	return l.Addr().String()
}

func TestLiveCleansUpAfterLostConnection(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	f.put(r00, "full", "minecraft:water", [2]int{1, 1})
	var mu sync.Mutex
	frozen, forced := false, false
	f.e.Opt.RCON = fakeConsole(t, func(cmd string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case cmd == "tick query":
			return "The game is running normally", true
		case cmd == "tick freeze":
			frozen = true
			return "The game is frozen", true
		case cmd == "tick unfreeze":
			frozen = false
		case strings.Contains(cmd, "forceload query"):
			return "Chunk at [1, 1] in minecraft:overworld is not marked for force loading", true
		case strings.Contains(cmd, "forceload add"):
			forced = true
		case strings.Contains(cmd, "forceload remove"):
			forced = false
		case strings.Contains(cmd, "place template"):
			return "", false
		}
		return "ok", true
	})
	_, err := f.e.RestoreLive(good, Area{X1: 16, Z1: 16, X2: 31, Z2: 31})
	if err == nil || !strings.Contains(err.Error(), "stopped after 0 chunks") {
		t.Error("no error, or the wrong one: ", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if frozen {
		t.Error("the game is still frozen")
	}
	if forced {
		t.Error("the chunk is still forced")
	}
}

// Chunks at the edge of the explored world are saved half generated. Placing
// those would cut holes into what the game has generated since.
func TestLiveLeavesUnfinishedChunks(t *testing.T) {
	f := newFake(t)
	f.put(r00, "structure_starts", "minecraft:air", [2]int{1, 1})
	good := f.snap()
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	placed := false
	f.e.Opt.RCON = fakeConsole(t, func(cmd string) (string, bool) {
		placed = placed || strings.Contains(cmd, "place template")
		return "Loaded template", true
	})
	if _, err := f.e.RestoreLive(good, Area{X1: 16, Z1: 16, X2: 31, Z2: 31}); err == nil || !strings.Contains(err.Error(), "has no chunks") {
		t.Error(err)
	}
	if placed {
		t.Error("finished terrain was replaced by an unfinished chunk")
	}
}

func TestLiveUnknownDimension(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	f.e.Opt.RCON = fakeConsole(t, func(string) (string, bool) { return "ok", true })
	if res, err := f.e.RestoreLive(good, Area{Dim: "overwrold", X2: 31, Z2: 31}); err == nil || !strings.Contains(err.Error(), "has no chunks") {
		t.Errorf("a dimension that does not exist is fine: %+v, %v", res, err)
	}
}

// Before 1.21.5, a bed across a chunk border only goes in as one piece, and
// a container that goes away drops its contents unless it is given new ones.
func TestLiveOldServers(t *testing.T) {
	bed := func(x int) cell { return cell{pos: [3]int{x, 64, 5}, raw: "minecraft:red_bed"} }
	got := acrossBorders([]job{{x: 0, cs: []cell{bed(3), bed(15)}}, {x: 1, cs: []cell{bed(16), bed(17)}}})
	if len(got) != 1 || len(got[0].cs) != 2 || got[0].cs[0].pos[0] != 15 || got[0].cs[1].pos[0] != 16 {
		t.Errorf("%+v", got)
	}
	chunk := func(block string, be ...nbt.Compound) *world.Chunk {
		return &world.Chunk{BlockEntities: be, Sections: []*world.Section{{Y: 4, Palette: []world.State{{Name: block, Raw: block}}}}}
	}
	chest := nbt.Compound{"id": "minecraft:chest", "x": int32(1), "y": int32(64), "z": int32(1), "Items": "gold"}
	cs, _, _, _ := cells(chunk("minecraft:chest", chest), chunk("minecraft:stone"), Area{X2: 15, Z2: 15, Y1: 64, Y2: 64})
	for _, c := range cs {
		if want := c.pos == [3]int{1, 64, 1}; want != (c.be != nil) {
			t.Errorf("%v: %v", c.pos, c.be)
		}
	}
	if len(cs) != 256 {
		t.Error(len(cs))
	}
}

// Without a save, the safety snapshot lacks what was built since the last one.
func TestLiveStopsIfTheServerCannotSave(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	f.put(r00, "full", "minecraft:tnt", [2]int{1, 1})
	old := saveAnswer
	defer func() { saveAnswer = old }()
	saveAnswer = "Saving the game (this may take a moment!)Unable to save the game (is there enough disk space?)"
	var sent []string
	f.e.Opt.RCON = fakeConsole(t, func(cmd string) (string, bool) { sent = append(sent, cmd); return "Loaded template", true })
	if _, err := f.e.RestoreLive(good, Area{X1: 16, Z1: 16, X2: 31, Z2: 31}); err == nil || !strings.Contains(err.Error(), "nothing was restored") {
		t.Error("no error, or the wrong one: ", err)
	}
	if len(sent) > 0 {
		t.Error("changed the world anyway: ", sent)
	}
}

func TestCleanUpAfterCutOffRestore(t *testing.T) {
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	f.snap()
	left := f.path("generated/chunkback/structure/r1-1.nbt")
	os.MkdirAll(filepath.Dir(left), 0o755)
	os.WriteFile(left, nil, 0o644)
	os.WriteFile(filepath.Join(filepath.Dir(left), ".chunkback-1.tmp"), nil, 0o644)
	j := journal{path: f.e.journalPath(), Area: Area{Dim: "minecraft:the_end"}, Before: "20260101-000000", Run: "r1", Frozen: true, Forced: [][2]int{{1, -2}}}
	if err := j.save(); err != nil {
		t.Fatal(err)
	}
	var logged []string
	f.e.Opt.Logf = func(s string, a ...any) { logged = append(logged, fmt.Sprintf(s, a...)) }
	f.e.Opt.RCON = "127.0.0.1:1" // not running
	f.snap()
	f.snap()
	if _, err := os.Stat(j.path); err != nil || len(logged) != 1 {
		t.Error("gave up before the server was back: ", err, logged)
	}
	var sent []string
	f.e.Opt.RCON = fakeConsole(t, func(cmd string) (string, bool) { sent = append(sent, cmd); return "ok", true })
	f.snap()
	if got := strings.Join(sent, "; "); got != "tick unfreeze; execute in minecraft:the_end run forceload remove 16 -32" {
		t.Error("sent ", got)
	}
	if _, err := os.Stat(j.path); err == nil {
		t.Error("the journal is still there")
	}
	if _, err := os.Stat(f.path("generated")); err == nil {
		t.Error("the structure files are still there")
	}
	if len(logged) != 2 || !strings.Contains(logged[1], "20260101-000000") {
		t.Error(logged)
	}
	f.snap()
	if len(sent) != 2 {
		t.Error("cleaned up twice")
	}
}

func TestDecorations(t *testing.T) {
	f := newFake(t)
	chunk := func(es ...nbt.Compound) Hash {
		l := nbt.List{Type: nbt.TagCompound}
		for _, e := range es {
			l.Items = append(l.Items, e)
		}
		b, err := nbt.Encode(nbt.Compound{"DataVersion": int32(1), "Entities": l})
		if err != nil {
			t.Fatal(err)
		}
		w := f.e.Store.NewWriter()
		h, _ := w.Put(b, Hash{})
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
		return h
	}
	frame := func(id int32, x float64, item string) nbt.Compound {
		return nbt.Compound{"id": "minecraft:item_frame", "UUID": []int32{0, 0, 0, id}, "Item": item, "Air": int16(id),
			"Rotation": nbt.List{Type: nbt.TagFloat, Items: []any{float32(id*360 - 450), float32(0)}},
			"Pos":      nbt.List{Type: nbt.TagDouble, Items: []any{x, 64.0, 1.0}}}
	}
	want := chunk(frame(1, 1.5, "elytra"))
	for _, c := range []struct {
		name  string
		have  nbt.Compound
		kill  string // the one to replace
		out   int
		stuck int
	}{
		{"untouched", frame(1, 1.5, "elytra"), "", 0, 0},
		{"stolen", frame(1, 1.5, ""), "00000000-0000-0000-0000-000000000001", 1, 0},
		{"moved", frame(1, 3.5, "elytra"), "00000000-0000-0000-0000-000000000001", 1, 0},
		{"moved out of the area", frame(1, 9.5, "elytra"), "", 0, 1},
		{"gone", frame(2, 3.5, "elytra"), "", 1, 0},
		{"restored before", frame(2, 1.5, "elytra"), "", 0, 0},
		{"another one in its place", frame(2, 1.5, "dirt"), "00000000-0000-0000-0000-000000000002", 1, 0},
	} {
		h := chunk(c.have)
		l, err := f.e.entities(h)
		if err != nil {
			t.Fatal(err)
		}
		out, stuck, err := f.e.missingDecorations(want, h, Area{X2: 7, Z2: 15, Y2: 100}, map[string]entity{l[0].uuid(): l[0]})
		kill := ""
		if len(out) > 0 && out[0].old != nil {
			kill = out[0].old.uuid()
		}
		if err != nil || len(out) != c.out || stuck != c.stuck || kill != c.kill {
			t.Errorf("%s: %d to place, %d stuck, replaces %q, %v", c.name, len(out), stuck, kill, err)
		}
	}
}

// Paper adds the age to every entity, and turns come back as -450 degrees.
func TestSameFrameOnPaper(t *testing.T) {
	frame := func(age, turn float32, item string) entity {
		return entity{nbt: nbt.Compound{"id": "minecraft:item_frame", "Spigot.ticksLived": int32(age), "Paper.SpawnReason": item,
			"Rotation": nbt.List{Type: 5, Items: []any{turn, float32(0)}}, "Item": nbt.Compound{"id": item}}}
	}
	if !frame(45, 270, "clock").sameContents(frame(0, -450, "clock")) {
		t.Error("the same frame counts as changed")
	}
	if frame(45, 270, "clock").sameContents(frame(45, 270, "dirt")) {
		t.Error("another item is not noticed")
	}
}

// A region file without chunks is damaged, unless the game took them out.
func TestWiped(t *testing.T) {
	const at = 1_790_000_000
	prev := &Slots{}
	prev.Chunk[3], prev.Time[3] = Hash{1}, at
	for _, c := range []struct {
		name    string
		time    uint32
		written int64
		want    bool
	}{
		{"header lost", 0, at, true},
		{"taken out later", at + 9, at + 9, false},
		{"taken out in the second it was written", at, at, false},
		{"list damaged later", at, at + 60, true},
	} {
		p := filepath.Join(t.TempDir(), "r.0.0.mca")
		b := make([]byte, 3*4096)
		binary.BigEndian.PutUint32(b[4096+3*4:], c.time)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, time.Unix(c.written, 0), time.Unix(c.written, 0))
		f, err := anvil.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := wiped(f, prev); got != c.want {
			t.Errorf("%s: wiped is %v", c.name, got)
		}
		f.Close()
	}
}
