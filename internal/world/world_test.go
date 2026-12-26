package world

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubaleroy/chunkback/internal/nbt"
)

func touch(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		p := filepath.Join(dir, n)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScan(t *testing.T) {
	base := t.TempDir()
	touch(t, base, "world/level.dat", "world/session.lock", "world/region/r.0.0.mca", "world/region/c.1.1.mcc", "world/region/notes.txt",
		"world/entities/r.0.0.mca", "world/poi/r.0.0.mca", "world/DIM1/region/r.-1.0.mca", "world/dimensions/twilight/forest/region/r.2.3.mca",
		"world/dimensions/pack/a/b/region/r.0.0.mca", "world/repo/chunkback.json", "world/repo/packs/x", "world/cache/skipped",
		"world/level.dat123.tmp", "world/data/.chunkback-1.tmp", "world_nether/DIM-1/region/r.0.0.mca", "world_the_end/readme")
	w, err := Open(filepath.Join(base, "world"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := w.Scan(func(rel string) bool { return rel == "cache" })
	if err != nil || len(f.Unread)+len(f.Renamed) > 0 {
		t.Fatal(err, f)
	}
	var got []string
	for _, r := range f.Regions {
		got = append(got, r.Dim()+" "+r.Kind+" "+r.Root)
	}
	for _, p := range f.Files {
		got = append(got, p.Rel)
	}
	slices.Sort(got)
	want := []string{"level.dat", "minecraft:overworld entities ", "minecraft:overworld poi ", "minecraft:overworld region ",
		"minecraft:the_end region ", "minecraft:the_nether region _nether", "pack:a/b region ", "region/notes.txt", "twilight:forest region "}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestOpenRefuses(t *testing.T) {
	base := t.TempDir()
	touch(t, base, "server/world/level.dat", "bedrock/level.dat", "bedrock/db/CURRENT")
	for dir, say := range map[string]string{"server": "did you mean", "bedrock": "Bedrock", "nothing": "not a Minecraft"} {
		if _, err := Open(filepath.Join(base, dir)); err == nil || !strings.Contains(err.Error(), say) {
			t.Errorf("%s: %v", dir, err)
		}
	}
}

// Asking whether the world is open must not drop the lock while it is held.
func TestHoldAndInUse(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir, "level.dat")
	w, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if used, err := w.InUse(); used || err != nil {
		t.Fatal(used, err)
	}
	release, err := w.Hold()
	if err != nil {
		t.Fatal(err)
	}
	if used, err := w.InUse(); used || err != nil {
		t.Error(used, err)
	}
	if !lockedFromOutside(t, dir) {
		t.Error("asking dropped the lock")
	}
	release()
	if lockedFromOutside(t, dir) {
		t.Error("still locked")
	}
}

func terrain(names []string, idx func(i int) int) *Chunk {
	s := &Section{Y: 4, Idx: make([]uint16, 4096)}
	for _, n := range names {
		s.Palette = append(s.Palette, State{Name: n})
	}
	for i := range s.Idx {
		s.Idx[i] = uint16(idx(i))
	}
	return &Chunk{Full: true, Sections: []*Section{s}}
}

func TestUnpack(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, n := range []int{2, 16, 17, 33, 100, 4096} {
		bits := 4
		for 1<<bits < n {
			bits++
		}
		want := make([]uint16, 4096)
		for i := range want {
			want[i] = uint16(r.Intn(n))
		}
		per := 64 / bits
		loose, tight := make([]int64, (4096+per-1)/per), make([]int64, 4096*bits/64)
		for i, v := range want {
			loose[i/per] |= int64(uint64(v) << (i % per * bits))
			p := i * bits
			tight[p/64] |= int64(uint64(v) << (p % 64))
			if p%64+bits > 64 {
				tight[p/64+1] |= int64(uint64(v) >> (64 - p%64))
			}
		}
		for name, d := range map[string][]int64{"loose": loose, "tight": tight} {
			if got, err := unpack(d, n); err != nil || !slices.Equal(got, want) {
				t.Errorf("%s, %d states: %v", name, n, err)
			}
		}
	}
	for _, n := range []int{3, 5000, 70000} {
		if _, err := unpack(make([]int64, 7), n); err == nil {
			t.Errorf("a palette of %d with 7 longs passed", n)
		}
	}
}

func TestSurface(t *testing.T) {
	c := terrain([]string{"minecraft:air", "minecraft:stone", "minecraft:water"}, func(i int) int {
		switch y := i >> 8; {
		case y < 5:
			return 1
		case y < 8 && i&15 == 0:
			return 2
		}
		return 0
	})
	s, err := DecodeSurface(SurfaceOf(c, false).Encode())
	if err != nil {
		t.Fatal(err)
	}
	if s.Water[0] != 3 || s.Water[1] != 0 || s.Y[1] != 68 || s.Names[s.Block[1]-1] != "minecraft:stone" {
		t.Errorf("%d %d %d %v", s.Water[0], s.Water[1], s.Y[1], s.Names)
	}
}

func TestStripAndRestamp(t *testing.T) {
	b, _ := nbt.Encode(nbt.Compound{"LastUpdate": int64(77), "InhabitedTime": int64(88), "x": int32(1)})
	was := bytes.Clone(b)
	d, _ := nbt.Decode(b)
	u, i := Strip(b, d)
	if u != 77 || i != 88 || bytes.Equal(b, was) {
		t.Error(u, i)
	}
	if got, err := Restamp(b, u, i); err != nil || !bytes.Equal(got, was) {
		t.Error("not the same again", err)
	}
}

func TestPosition(t *testing.T) {
	poi := nbt.Compound{"Sections": nbt.Compound{"4": nbt.Compound{"Records": nbt.List{Type: nbt.TagCompound, Items: []any{nbt.Compound{"pos": []int32{-1, 64, 33}}}}}}}
	for _, c := range []nbt.Compound{poi, {"xPos": int32(-1), "zPos": int32(2)}, {"Level": nbt.Compound{"xPos": int32(-1), "zPos": int32(2)}}, {"Position": []int32{-1, 2}}} {
		if x, z, ok := Position(&nbt.Doc{Root: c}); !ok || x != -1 || z != 2 {
			t.Errorf("%v: %d %d %v", c, x, z, ok)
		}
	}
	if _, _, ok := Position(&nbt.Doc{Root: nbt.Compound{"Sections": nbt.Compound{}}}); ok {
		t.Error("made up a position")
	}
}

func FuzzChunk(f *testing.F) {
	st := func(n string) any { return nbt.Compound{"Name": n} }
	b, _ := nbt.Encode(nbt.Compound{"xPos": int32(0), "zPos": int32(0), "Status": "full", "sections": nbt.List{Type: nbt.TagCompound, Items: []any{
		nbt.Compound{"Y": int8(0), "block_states": nbt.Compound{"palette": nbt.List{Type: nbt.TagCompound, Items: []any{st("stone"), st("minecraft:water")}}, "data": make([]int64, 256)}},
		nbt.Compound{"Y": int8(1), "block_states": nbt.Compound{"palette": nbt.List{Type: nbt.TagString, Items: []any{"minecraft:oak_log"}}}}}}})
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := nbt.Decode(b)
		if err != nil {
			return
		}
		Position(d)
		ParsePlayer(d.Root)
		c, err := ParseChunk(d)
		if err != nil {
			return
		}
		Compare(c, c)
		Compare(&Chunk{}, c)
		s := SurfaceOf(c, len(b)%2 == 0)
		if _, err := DecodeSurface(s.Encode()); err != nil {
			for _, n := range s.Names {
				if len(n) > 65500 {
					return
				}
			}
			t.Fatal(err)
		}
	})
}

func FuzzDecodeSurface(f *testing.F) {
	f.Add(terrainSurface())
	f.Fuzz(func(t *testing.T, b []byte) { DecodeSurface(b) })
}

func terrainSurface() []byte {
	return SurfaceOf(terrain([]string{"minecraft:air", "minecraft:stone"}, func(i int) int { return i & 1 }), true).Encode()
}
