package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/world"
)

// fakeChunk is a terrain chunk whose blocks depend on seed.
func fakeChunk(cx, cz, seed int, updated int64) []byte {
	r := rand.New(rand.NewSource(int64(cx*7919 + cz*104729 + seed)))
	data := make([]int64, 256)
	for i := range data {
		if r.Intn(4) == 0 {
			data[i] = int64(r.Uint64() & 0x1111111111111111)
		}
	}
	name := func(s string) any { return nbt.Compound{"Name": "minecraft:" + s} }
	b, err := nbt.Encode(nbt.Compound{
		"DataVersion": int32(4671), "xPos": int32(cx), "zPos": int32(cz), "Status": "minecraft:full",
		"LastUpdate": updated, "InhabitedTime": updated / 2,
		"sections": nbt.List{Type: nbt.TagCompound, Items: []any{nbt.Compound{"Y": int8(4), "block_states": nbt.Compound{
			"palette": nbt.List{Type: nbt.TagCompound, Items: []any{name("stone"), name("oak_planks")}}, "data": data}}}},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func fakeEntities(cx, cz, n int) []byte {
	b, _ := nbt.Encode(nbt.Compound{"DataVersion": int32(4671), "Position": []int32{int32(cx), int32(cz)}, "Entities": nbt.List{Type: nbt.TagCompound, Items: []any{nbt.Compound{"n": int32(n)}}}})
	return b
}

type chunks map[[2]int][]byte

func writeRegion(t testing.TB, path string, m chunks, at time.Time) {
	t.Helper()
	var es [anvil.Slots]*anvil.Entry
	for p, b := range m {
		es[anvil.Slot(p[0], p[1])] = &anvil.Entry{Raw: b, Time: uint32(at.Unix())}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := anvil.Write(path, &es); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func writeLevel(t testing.TB, dir string) {
	t.Helper()
	b, _ := nbt.Encode(nbt.Compound{"Data": nbt.Compound{"LevelName": "Test", "DataVersion": int32(4671), "Version": nbt.Compound{"Name": "1.21.11", "Id": int32(4671)}}})
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "level.dat"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

var past = time.Now().Add(-time.Hour)

func region(cx0, cz0, n, seed int) chunks {
	m := chunks{}
	for i := range n {
		x, z := cx0+i%32, cz0+i/32
		m[[2]int{x, z}] = fakeChunk(x, z, seed, 100)
	}
	return m
}

// fakeWorld makes a world with a few small regions and a repository beside it.
func fakeWorld(t testing.TB) (*Engine, string) {
	t.Helper()
	base := t.TempDir()
	w := filepath.Join(base, "world")
	writeLevel(t, w)
	writeRegion(t, filepath.Join(w, "region/r.0.0.mca"), region(0, 0, 40, 1), past)
	writeRegion(t, filepath.Join(w, "region/r.-1.0.mca"), region(-32, 0, 10, 1), past)
	writeRegion(t, filepath.Join(w, "DIM-1/region/r.0.0.mca"), region(0, 0, 10, 2), past)
	writeRegion(t, filepath.Join(w, "entities/r.0.0.mca"), chunks{{0, 0}: fakeEntities(0, 0, 1), {1, 0}: fakeEntities(1, 0, 1)}, past)
	repo := filepath.Join(base, "repo")
	if err := store.Init(repo); err != nil {
		t.Fatal(err)
	}
	return openEngine(t, repo, w), w
}

func openEngine(t testing.TB, repo, w string) *Engine {
	t.Helper()
	st, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return New(st, Options{World: w})
}

func take(t testing.TB, e *Engine, o SnapshotOptions) *Snapshot {
	t.Helper()
	s, err := e.Snapshot(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func clean(t testing.TB, e *Engine) *Snapshot {
	t.Helper()
	s := take(t, e, SnapshotOptions{})
	if len(s.Problems) > 0 {
		t.Fatalf("unexpected problems: %v", s.Problems)
	}
	return s
}

// contents is everything in a snapshot, read back through an export.
func contents(t testing.TB, e *Engine, s *Snapshot) map[string]string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "x")
	if err := e.Export(s, dir); err != nil {
		t.Fatalf("export %s: %v", s.ID, err)
	}
	return worldContents(t, dir)
}

func worldContents(t testing.TB, dir string) map[string]string {
	t.Helper()
	w, err := world.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	found, err := w.Scan(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found.Files {
		b, err := os.ReadFile(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Root+"|"+f.Rel] = string(b)
	}
	for _, r := range found.Regions {
		f, err := anvil.Open(r.Path)
		if err != nil {
			t.Fatal(err)
		}
		for i := range anvil.Slots {
			b, err := f.Chunk(i)
			if err != nil {
				t.Fatalf("%s slot %d: %v", r.Path, i, err)
			}
			if b != nil {
				out[fmt.Sprintf("%s|%s/%s/%d,%d", r.Root, r.Dir, r.Kind, r.X*32+i&31, r.Z*32+i>>5)] = string(b)
			}
		}
		f.Close()
	}
	return out
}

func equalWorlds(t testing.TB, got, want map[string]string) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	n := 0
	for k := range want {
		if got[k] != want[k] {
			if n++; n < 5 {
				t.Errorf("%s differs (%d bytes, want %d)", k, len(got[k]), len(want[k]))
			}
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s should not be there", k)
		}
	}
}

func hasProblem(s *Snapshot, part string) bool {
	return strings.Contains(strings.Join(s.Problems, "\n"), part)
}

func TestRoundTrip(t *testing.T) {
	e, w := fakeWorld(t)
	want := worldContents(t, w)
	s := clean(t, e)
	equalWorlds(t, contents(t, e, s), want)
}

// Whole region files that a crash or bad disk ruined must not make their
// chunks disappear from the snapshot, and repair has to know about them.
func TestRuinedRegionFiles(t *testing.T) {
	for name, ruin := range map[string]func(p string, b []byte) []byte{
		"empty":         func(p string, b []byte) []byte { return nil },
		"half a header": func(p string, b []byte) []byte { return b[:5000] },
		"zeroed header": func(p string, b []byte) []byte { clear(b[:8192]); return b },
		"zeroed locations": func(p string, b []byte) []byte {
			clear(b[:4096])
			return b
		},
		"all zero":  func(p string, b []byte) []byte { clear(b); return b },
		"truncated": func(p string, b []byte) []byte { return b[:8192+4096*3] },
		"garbage":   func(p string, b []byte) []byte { rand.New(rand.NewSource(1)).Read(b); return b },
	} {
		t.Run(name, func(t *testing.T) {
			e, w := fakeWorld(t)
			want := worldContents(t, w)
			clean(t, e)
			p := filepath.Join(w, "region/r.0.0.mca")
			b, _ := os.ReadFile(p)
			os.WriteFile(p, ruin(p, b), 0o644)
			start := time.Now()
			for range 2 { // the damage must still be known the second time
				s := take(t, e, SnapshotOptions{})
				if !hasProblem(s, "r.0.0.mca") {
					t.Errorf("not reported: %v", s.Problems)
				}
				equalWorlds(t, contents(t, e, s), want)
			}
			if d := time.Since(start); d > 8*time.Second {
				t.Errorf("took %v", d)
			}
			bad, res, err := e.Repair(false)
			if err != nil || res == nil || len(bad) == 0 {
				t.Fatalf("repair: %v %+v %v", bad, res, err)
			}
			equalWorlds(t, worldContents(t, w), want)
			if s := take(t, e, SnapshotOptions{}); len(s.Problems) > 0 {
				t.Errorf("after repair: %v", s.Problems)
			}
		})
	}
}

func TestDeletedRegionsAreMentioned(t *testing.T) {
	e, w := fakeWorld(t)
	clean(t, e)
	os.Remove(filepath.Join(w, "DIM-1/region/r.0.0.mca"))
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s == nil || !hasProblem(s, "the_nether") {
		t.Errorf("nothing said about the missing file: %+v", s)
	}
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s != nil {
		t.Errorf("said more than once: %v", s.Problems)
	}
}

func TestLinks(t *testing.T) {
	e, w := fakeWorld(t)
	want := worldContents(t, w)
	other := t.TempDir()
	move := func(from, to string) {
		if err := os.Rename(filepath.Join(w, from), filepath.Join(other, to)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(other, to), filepath.Join(w, from)); err != nil {
			t.Skip("no symbolic links here")
		}
	}
	move("DIM-1", "nether")
	move("region/r.0.0.mca", "r.0.0.mca")
	os.Symlink("..", filepath.Join(w, "DIM-1", "loop"))
	os.Symlink(w, filepath.Join(w, "self"))
	s := clean(t, e)
	equalWorlds(t, contents(t, e, s), want)
	os.Symlink("/nowhere", filepath.Join(w, "data"))
	if s := take(t, e, SnapshotOptions{}); !hasProblem(s, "data") {
		t.Error("a broken link was ignored")
	}
}

func TestSplitWorldBehindLinks(t *testing.T) {
	base, disk := t.TempDir(), t.TempDir()
	writeLevel(t, filepath.Join(disk, "main"))
	writeRegion(t, filepath.Join(disk, "main/region/r.0.0.mca"), region(0, 0, 3, 1), past)
	writeRegion(t, filepath.Join(disk, "hell/DIM-1/region/r.0.0.mca"), region(0, 0, 3, 2), past)
	writeRegion(t, filepath.Join(base, "world_the_end/DIM1/region/r.0.0.mca"), region(0, 0, 3, 3), past)
	if os.Symlink(filepath.Join(disk, "main"), filepath.Join(base, "world")) != nil {
		t.Skip("no symbolic links here")
	}
	os.Symlink(filepath.Join(disk, "hell"), filepath.Join(base, "world_nether"))
	store.Init(filepath.Join(base, "repo"))
	e := openEngine(t, filepath.Join(base, "repo"), filepath.Join(base, "world"))
	s := clean(t, e)
	if s.Chunks != 9 {
		t.Errorf("%d chunks, want 9", s.Chunks)
	}
	w, _ := world.Open(e.Opt.World)
	for k, dim := range map[string]string{"_nether": "DIM-1", "_the_end": "DIM1"} {
		if _, err := os.Stat(filepath.Join(w.RootDir(k), dim)); err != nil {
			t.Error(err)
		}
	}
}

func TestUnreadable(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("no way to make a file unreadable")
	}
	e, w := fakeWorld(t)
	os.WriteFile(filepath.Join(w, "scoreboard.dat"), []byte("x"), 0o644)
	want := worldContents(t, w)
	clean(t, e)
	for _, p := range []string{"DIM-1/region", "region/r.0.0.mca", "scoreboard.dat"} {
		p = filepath.Join(w, p)
		os.Chmod(p, 0)
		defer os.Chmod(p, 0o755)
	}
	s := take(t, e, SnapshotOptions{})
	for _, p := range []string{"DIM-1/region", "r.0.0.mca", "scoreboard.dat"} {
		if !hasProblem(s, p) {
			t.Errorf("%s not reported: %v", p, s.Problems)
		}
	}
	equalWorlds(t, contents(t, e, s), want)
}

func TestNamesOutsideASCII(t *testing.T) {
	e, w := fakeWorld(t)
	odd := "datapacks/a|b/x"
	if runtime.GOOS == "windows" {
		odd = "datapacks/a b/x" // | is not allowed there
	}
	for _, n := range []string{"datapacks/żółć 🏰/pack.mcmeta", odd, "r.0.0.mca", "region/r.00.0.mca", "region/r.0.0.mca.bak"} {
		os.MkdirAll(filepath.Dir(filepath.Join(w, n)), 0o755)
		if err := os.WriteFile(filepath.Join(w, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := worldContents(t, w)
	equalWorlds(t, contents(t, e, clean(t, e)), want)
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s != nil {
		t.Error("counted as a change")
	}
	if runtime.GOOS != "windows" && os.WriteFile(filepath.Join(w, "caf\xe9.txt"), []byte("latin"), 0o644) == nil {
		s := take(t, e, SnapshotOptions{})
		if !hasProblem(s, "caf") {
			t.Errorf("nothing said about a name that cannot be kept: %v", s.Problems)
		}
	}
}

func TestSkipUnchanged(t *testing.T) {
	e, w := fakeWorld(t)
	clean(t, e)
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s != nil {
		t.Error("an unchanged world made a snapshot")
	}
	// The last entity of a chunk is gone: the game removes the entry.
	writeRegion(t, filepath.Join(w, "entities/r.0.0.mca"), chunks{{1, 0}: fakeEntities(1, 0, 1)}, past)
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s == nil {
		t.Error("a removed chunk entry did not count as a change")
	}
	// Damage that stays must not make a new snapshot every time.
	f, _ := os.OpenFile(filepath.Join(w, "region/r.0.0.mca"), os.O_RDWR, 0)
	f.WriteAt(make([]byte, 100), 8192)
	f.Close()
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s == nil || len(s.Problems) != 1 {
		t.Errorf("damage not reported: %+v", s)
	}
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s != nil {
		t.Errorf("same damage reported again: %v", s.Problems)
	}
}

// Editors may rewrite a chunk where it is without touching its header entry.
func TestChangeInPlace(t *testing.T) {
	e, w := fakeWorld(t)
	clean(t, e)
	p := filepath.Join(w, "region/r.-1.0.mca")
	m := region(-32, 0, 10, 1)
	m[[2]int{-30, 0}] = fakeChunk(-30, 0, 99, 100)
	writeRegion(t, p, m, past)
	os.Chtimes(p, time.Now(), time.Now())
	want := worldContents(t, w)
	s := clean(t, e)
	if s.Changed != 1 {
		t.Errorf("%d changed chunks, want 1", s.Changed)
	}
	equalWorlds(t, contents(t, e, s), want)
}

// The game replaces level.dat and player files by renaming twice, so there is
// a moment in which they do not exist.
func TestFileMissingForAMoment(t *testing.T) {
	e, w := fakeWorld(t)
	id := "playerdata/00000000-0000-0000-0000-000000000001.dat"
	os.MkdirAll(filepath.Join(w, "playerdata"), 0o755)
	os.WriteFile(filepath.Join(w, id), []byte{10, 0, 0, 0}, 0o644)
	clean(t, e)
	stop := make(chan bool)
	defer func() { stop <- true }()
	go func() {
		for {
			for _, p := range []string{"level.dat", id} {
				p = filepath.Join(w, p)
				os.Rename(p, p+"_old")
				time.Sleep(3 * time.Millisecond)
				os.Rename(p+"_old", p)
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	for range 15 {
		s := take(t, e, SnapshotOptions{})
		tr, _ := e.TreeOf(s)
		have := map[string]bool{}
		for _, f := range tr.Files {
			have[f.Path] = true
		}
		if !have["level.dat"] || !have[id] {
			t.Fatalf("missing from the snapshot: %v", have)
		}
	}
}

func TestDamagedRepository(t *testing.T) {
	for name, ruin := range map[string]func(b []byte) []byte{
		"index":     func(b []byte) []byte { b[len(b)-300] ^= 4; return b },
		"tail":      func(b []byte) []byte { b[len(b)-3] ^= 4; return b },
		"cut":       func(b []byte) []byte { return b[:len(b)*2/3] },
		"cut short": func(b []byte) []byte { return b[:20] },
		"empty":     func(b []byte) []byte { return nil },
		"middle":    func(b []byte) []byte { clear(b[len(b)/3 : len(b)/2]); return b },
		"gone":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			e, w := fakeWorld(t)
			first := clean(t, e)
			want1 := contents(t, e, first)
			m1, _ := filepath.Glob(filepath.Join(e.Store.Dir, "packs/*.pack"))
			writeRegion(t, filepath.Join(w, "region/r.5.5.mca"), region(160, 160, 30, 1), past)
			second := clean(t, e)
			m2, _ := filepath.Glob(filepath.Join(e.Store.Dir, "packs/*.pack"))
			victim := m2[0]
			for _, p := range m2 {
				if p != m1[0] && size(p) > size(victim) || victim == m1[0] {
					victim = p
				}
			}
			if ruin == nil {
				os.Remove(victim)
			} else {
				b, _ := os.ReadFile(victim)
				os.WriteFile(victim, ruin(b), 0o644)
			}
			e = openEngine(t, e.Store.Dir, w)
			out, err := e.Verify(nil)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(out, "\n")
			if !strings.Contains(text, filepath.Base(victim)) && !strings.Contains(text, second.ID) {
				t.Errorf("verify: %q", text)
			}
			if strings.Contains(text, first.ID) {
				t.Errorf("the first snapshot is not affected: %q", text)
			}
			equalWorlds(t, contents(t, e, first), want1)
			// The next snapshot works and is complete, whatever was lost.
			want := worldContents(t, w)
			s := take(t, e, SnapshotOptions{})
			equalWorlds(t, contents(t, e, s), want)
			e = openEngine(t, e.Store.Dir, w)
			equalWorlds(t, contents(t, e, s), want)
			out, _ = e.Verify(nil)
			if strings.Contains(strings.Join(out, "\n"), s.ID) {
				t.Errorf("the new snapshot relies on damaged data: %v", out)
			}
		})
	}
}

func size(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return -1
	}
	return st.Size()
}

func TestDamagedSnapshotFile(t *testing.T) {
	e, w := fakeWorld(t)
	a := take(t, e, SnapshotOptions{Label: "one", Pinned: true})
	writeRegion(t, filepath.Join(w, "region/r.0.0.mca"), region(0, 0, 40, 5), past)
	b := clean(t, e)
	want := contents(t, e, a)
	p := filepath.Join(e.Store.Dir, "snapshots", a.ID+".json")
	good, _ := os.ReadFile(p)
	check := func(what string, bad []byte) {
		os.WriteFile(p, bad, 0o644)
		e = openEngine(t, e.Store.Dir, w)
		all, err := e.List()
		if err != nil {
			t.Fatalf("%s: one bad file hides every snapshot: %v", what, err)
		}
		for _, s := range all {
			if s.ID == a.ID && !s.Time.Equal(a.Time) {
				t.Errorf("%s: wrong time %v", what, s.Time)
			}
		}
		out, err := e.Verify(nil)
		if err != nil || !strings.Contains(strings.Join(out, "\n"), a.ID) {
			t.Fatalf("%s: not noticed: %v %v", what, out, err)
		}
		// Nothing the damaged snapshot needs may be cleaned up.
		if _, err := e.Remove(DefaultPolicy.Expired(all, time.Now().Add(1000*time.Hour))); err != nil {
			t.Logf("%s: %v", what, err)
		}
		os.WriteFile(p, good, 0o644)
		e = openEngine(t, e.Store.Dir, w)
		if out, _ := e.Verify(nil); len(out) > 0 {
			t.Fatalf("%s: data was lost: %v", what, out)
		}
	}
	for i := 0; i < len(good); i += 1 + len(good)/60 {
		c := bytes.Clone(good)
		c[i] ^= 1 << (i % 8)
		check(fmt.Sprintf("bit %d (%q)", i, good[i]), c)
	}
	check("empty", nil)
	check("cut", good[:len(good)*3/4])
	check("cut early", good[:30])
	a, err := e.Find(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	equalWorlds(t, contents(t, e, a), want)
	_ = b
}

func TestPrunePinsAndNewest(t *testing.T) {
	e, w := fakeWorld(t)
	old := clean(t, e)
	writeRegion(t, filepath.Join(w, "region/r.0.0.mca"), region(0, 0, 40, 5), past)
	mid := clean(t, e)
	last := clean(t, e)
	// Another process pins one between the decision and the removal.
	other := openEngine(t, e.Store.Dir, w)
	if err := other.SetPinned(old.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Remove([]*Snapshot{old, mid, last}); err != nil {
		t.Fatal(err)
	}
	all, _ := e.List()
	if len(all) != 2 || all[0].ID != old.ID || all[1].ID != last.ID {
		t.Fatalf("left: %v", all)
	}
	if out, err := e.Verify(nil); err != nil || len(out) > 0 {
		t.Fatal(out, err)
	}
	if err := other.SetPinned(mid.ID, true, nil); err == nil {
		t.Error("pinned a snapshot that is gone")
	}
	// A reader that opened the repository before the clean-up can go on.
	contents(t, other, last)
}

// Without a server to ask, an unchanged world is still an unchanged world.
func TestSkipUnchangedWithoutServer(t *testing.T) {
	e, w := fakeWorld(t)
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s == nil {
		t.Fatal("no first snapshot")
	}
	flushProblem := errors.New("no answer")
	e.ask = func(bool) string { return flushProblem.Error() }
	for range 2 {
		s, err := e.Snapshot(SnapshotOptions{SkipUnchanged: true})
		var sk *Skipped
		if s != nil || !errors.As(err, &sk) || !strings.Contains(err.Error(), "no answer") {
			t.Fatalf("%+v %v", s, err)
		}
	}
	writeRegion(t, filepath.Join(w, "region/r.0.0.mca"), region(0, 0, 40, 5), past.Add(time.Second))
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s == nil || !hasProblem(s, "no answer") {
		t.Fatalf("%+v", s)
	}
	if s, err := e.Snapshot(SnapshotOptions{SkipUnchanged: true}); s != nil || err == nil {
		t.Fatalf("%+v %v", s, err)
	}
	e.ask = func(bool) string { return "" }
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s != nil {
		t.Errorf("the server is back, but nothing changed: %+v", s)
	}
}

// A damaged pack stays where it is. Scheduled snapshots store what was lost
// again even if the world did not change, and cleaning up keeps its hands off.
func TestDamagedPackIsSetAside(t *testing.T) {
	e, w := fakeWorld(t)
	first := clean(t, e)
	want := contents(t, e, first)
	m, _ := filepath.Glob(filepath.Join(e.Store.Dir, "packs/*.pack"))
	b, _ := os.ReadFile(m[0])
	b = b[:len(b)/2]
	os.WriteFile(m[0], b, 0o644)
	e = openEngine(t, e.Store.Dir, w)
	if d := e.Store.Damaged(); len(d) != 1 || !strings.Contains(d[0], filepath.Base(m[0])) {
		t.Fatalf("damaged: %v", d)
	}
	if err := e.Export(first, filepath.Join(t.TempDir(), "x")); err == nil {
		t.Error("exported a snapshot with lost data")
	}
	if _, err := e.Remove(nil); err == nil {
		t.Error("cleaned up although a snapshot needs what was lost")
	}
	s := take(t, e, SnapshotOptions{SkipUnchanged: true})
	if s == nil {
		t.Fatal("nothing was stored again")
	}
	equalWorlds(t, contents(t, e, s), want)
	if s := take(t, e, SnapshotOptions{SkipUnchanged: true}); s != nil {
		t.Errorf("again: %+v", s)
	}
	out, _ := e.Verify(nil)
	if text := strings.Join(out, "\n"); !strings.Contains(text, filepath.Base(m[0])) || strings.Contains(text, s.ID) {
		t.Errorf("verify: %s", text)
	}
	e.Remove(nil)
	e.Remove([]*Snapshot{first})
	if now, err := os.ReadFile(m[0]); err != nil || !bytes.Equal(now, b) {
		t.Error("the damaged pack was touched", err)
	}
	e = openEngine(t, e.Store.Dir, w)
	equalWorlds(t, contents(t, e, s), want)
}

// One of several packs is cut: verify tells which regions are affected, and
// the others can be restored.
func TestRestoreBesideDamage(t *testing.T) {
	e, w := fakeWorld(t)
	clean(t, e)
	before, _ := filepath.Glob(filepath.Join(e.Store.Dir, "packs/*.pack"))
	writeRegion(t, filepath.Join(w, "region/r.5.5.mca"), region(160, 160, 30, 1), past)
	s := clean(t, e)
	after, _ := filepath.Glob(filepath.Join(e.Store.Dir, "packs/*.pack"))
	for _, p := range after {
		if !slices.Contains(before, p) {
			b, _ := os.ReadFile(p)
			b[100] ^= 1
			os.WriteFile(p, b, 0o644)
		}
	}
	e = openEngine(t, e.Store.Dir, w)
	out, err := e.Verify(nil)
	if text := strings.Join(out, "\n"); err != nil || !strings.Contains(text, "r.5.5.mca") || strings.Contains(text, "r.0.0.mca") || !strings.Contains(text, s.ID) {
		t.Errorf("verify: %s %v", text, err)
	}
	os.WriteFile(filepath.Join(w, "region/r.5.5.mca"), nil, 0o644) // so that it cannot be stored again
	if res, err := e.RestoreArea(s, Area{X1: 0, Z1: 0, X2: 15, Z2: 15}); err != nil || res.Chunks != 1 {
		t.Errorf("elsewhere: %+v %v", res, err)
	}
	if _, err := e.RestoreArea(s, Area{X1: 2560, Z1: 2560, X2: 3071, Z2: 3071}); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("restore of lost data: %v", err)
	}
}
