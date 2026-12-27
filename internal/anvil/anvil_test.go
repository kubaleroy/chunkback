package anvil

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pierrec/lz4/v4"
)

func TestParseName(t *testing.T) {
	for n, want := range map[string][2]int{"r.0.0.mca": {0, 0}, "r.-1.32.mca": {-1, 32}, "r.-58594.58593.mca": {-58594, 58593}} {
		if x, z, ok := ParseName(n); !ok || x != want[0] || z != want[1] {
			t.Errorf("%s: %d %d %v", n, x, z, ok)
		}
	}
	for _, n := range []string{"r.0.mca", "r.00.0.mca", "r.-0.0.mca", "r.+1.0.mca", "r.0.0.mcr", "r.0.0.mca.bak", "xr.0.0.mca", "r.99999999999999999999.0.mca", "r.4294967296.0.mca"} {
		if _, _, ok := ParseName(n); ok {
			t.Errorf("%s passed for a region file", n)
		}
	}
	if Slot(-1, -1) != 1023 || Slot(33, 2) != 65 {
		t.Error("Slot")
	}
}

func TestXXH32(t *testing.T) {
	for s, want := range map[string]uint32{"": 0x02cc5d05, "a": 0x550d7456, "abc": 0x32d153ff, "Nobody inspects the spammish repetition": 0xe2293b2f} {
		if got := xxh32([]byte(s), 0); got != want {
			t.Errorf("%q: %#x, want %#x", s, got, want)
		}
	}
}

// lz4Blocks writes what lz4-java's LZ4BlockOutputStream does.
func lz4Blocks(b []byte) []byte {
	var out []byte
	block := func(method byte, data, raw []byte) {
		out = append(out, "LZ4Block"...)
		out = append(out, method|6)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(data)))
		out = binary.LittleEndian.AppendUint32(out, uint32(len(raw)))
		sum := uint32(0)
		if len(raw) > 0 {
			sum = xxh32(raw, 0x9747b28c) & 0xfffffff
		}
		out = binary.LittleEndian.AppendUint32(out, sum)
		out = append(out, data...)
	}
	for len(b) > 0 {
		part := b[:min(len(b), 65536)]
		b = b[len(part):]
		dst := make([]byte, lz4.CompressBlockBound(len(part)))
		if n, _ := lz4.CompressBlock(part, dst, nil); n > 0 && n < len(part) {
			block(0x20, dst[:n], part)
		} else {
			block(0x10, part, part)
		}
	}
	block(0x10, nil, nil)
	return out
}

func content(n int) []byte {
	b := bytes.Repeat([]byte("stone dirt grass "), n/17+1)[:n]
	rand.New(rand.NewSource(1)).Read(b[:n/3])
	return b
}

func TestCompressionTypes(t *testing.T) {
	dir := t.TempDir()
	want := content(200_000)
	var gz bytes.Buffer
	g := gzip.NewWriter(&gz)
	g.Write(want)
	g.Close()
	var es [Slots]*Entry
	es[0] = &Entry{Raw: want, Time: 7}
	es[1] = &Entry{Packed: gz.Bytes(), Kind: 1}
	es[33] = &Entry{Packed: want, Kind: 3}
	es[1023] = &Entry{Packed: lz4Blocks(want), Kind: 4}
	es[5] = &Entry{Packed: []byte("?"), Kind: 127}
	p := filepath.Join(dir, "r.-1.2.mca")
	if err := Write(p, &es); err != nil {
		t.Fatal(err)
	}
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range Slots {
		b, err := f.Chunk(i)
		switch {
		case i == 5:
			if err == nil {
				t.Error("unknown compression passed")
			}
		case err != nil || es[i] == nil && b != nil || es[i] != nil && !bytes.Equal(b, want):
			t.Errorf("slot %d: %d bytes, %v", i, len(b), err)
		}
		pk, err := f.ReadPacked(i)
		if err != nil || (pk == nil) != (es[i] == nil) {
			t.Errorf("packed %d: %v", i, err)
		}
	}
	if m, err := f.Moved(0); m || err != nil {
		t.Error("moved", err)
	}
	es[0].Time = 8
	h, _ := os.OpenFile(p, os.O_WRONLY, 0)
	h.WriteAt([]byte{0, 0, 0, 8}, 4096)
	h.Close()
	if m, _ := f.Moved(0); !m {
		t.Error("a new time in the header was not noticed")
	}
}

func TestLZ4Damage(t *testing.T) {
	want := content(100_000)
	good := lz4Blocks(want)
	r := rand.New(rand.NewSource(2))
	for range 300 {
		b := bytes.Clone(good)
		i := r.Intn(len(b) - 21) // the block that ends the stream has no content
		b[i] ^= 1 << r.Intn(8)
		if out, err := Decompress(4, b); err == nil && !bytes.Equal(out, want) {
			t.Fatalf("damage at %d of %d went unnoticed", i, len(good))
		}
	}
}

func TestOversizedChunk(t *testing.T) {
	dir := t.TempDir()
	raw := make([]byte, 3<<20)
	rand.New(rand.NewSource(3)).Read(raw)
	var es [Slots]*Entry
	es[Slot(-31, 5)] = &Entry{Raw: raw, Time: 1}
	es[0] = &Entry{Raw: []byte("small")}
	p := filepath.Join(dir, "r.-1.0.mca")
	if err := Write(p, &es); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "c.-31.5.mcc")
	if _, err := os.Stat(ext); err != nil {
		t.Fatal(err)
	}
	f, _ := Open(p)
	defer f.Close()
	if b, err := f.Chunk(Slot(-31, 5)); err != nil || !bytes.Equal(b, raw) {
		t.Fatal(err)
	}
	pk, err := f.ReadPacked(Slot(-31, 5)) // stays outside when the file is rewritten
	if err != nil || pk.Kind != 0x82 || len(pk.Packed) != 0 {
		t.Fatalf("%+v %v", pk, err)
	}
	es[Slot(-31, 5)] = pk
	f.Close() // Windows cannot replace an open file
	if err := Write(p, &es); err != nil {
		t.Fatal(err)
	}
	g, _ := Open(p)
	defer g.Close()
	if b, err := g.Chunk(Slot(-31, 5)); err != nil || !bytes.Equal(b, raw) {
		t.Fatal(err)
	}
	os.Remove(ext)
	if b, err := g.Chunk(Slot(-31, 5)); err == nil {
		t.Errorf("read %d bytes of a chunk whose file is gone", len(b))
	}
}

func TestBrokenHeaders(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.0.0.mca")
	b := make([]byte, 5*4096)
	put := func(i int, sectorNo, n uint32) { binary.BigEndian.PutUint32(b[i*4:], sectorNo<<8|n) }
	put(0, 0, 1)        // the header itself
	put(1, 1, 1)        // the time table
	put(2, 2, 0)        // no size
	put(3, 400, 1)      // past the end
	put(4, 0xffffff, 9) // far past the end
	put(5, 3, 1)        // a length of zero
	put(6, 4, 200)      // longer than the file
	binary.BigEndian.PutUint32(b[4*4096:], 0xffffffff)
	os.WriteFile(p, b, 0o644)
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range 7 {
		if _, err := f.Chunk(i); err == nil {
			t.Errorf("slot %d was read", i)
		}
		if e, err := f.ReadPacked(i); err == nil {
			t.Errorf("slot %d was read packed: %+v", i, e)
		}
	}
	os.WriteFile(p, b[:100], 0o644)
	if _, err := Open(p); err == nil || !strings.Contains(err.Error(), "cut off") {
		t.Error(err)
	}
	os.WriteFile(p, nil, 0o644)
	if g, err := Open(p); err != nil {
		t.Error("the game makes empty files: ", err)
	} else {
		g.Close()
	}
}

func FuzzRegion(f *testing.F) {
	dir := f.TempDir()
	p := filepath.Join(dir, "r.0.0.mca")
	var es [Slots]*Entry
	es[0], es[1], es[2] = &Entry{Raw: []byte("zlib")}, &Entry{Packed: lz4Blocks(content(50)), Kind: 4}, &Entry{Packed: []byte("raw"), Kind: 3}
	Write(p, &es)
	b, _ := os.ReadFile(p)
	f.Add(uint32(2<<8|1), b[8192:])
	f.Add(uint32(3<<8|1), b[8192:])
	f.Add(uint32(4<<8|2), b[8192:])
	f.Fuzz(func(t *testing.T, loc uint32, body []byte) {
		var h Header
		binary.BigEndian.PutUint32(h[:], loc)
		if err := os.WriteFile(p, append(h[:], body...), 0o644); err != nil {
			t.Skip(err)
		}
		r, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		c, _ := r.Chunk(0)
		if len(c) > maxChunkRaw {
			t.Fatal("too large")
		}
		r.ReadPacked(0)
		r.Moved(0)
	})
}

func FuzzDecompress(f *testing.F) {
	var gz bytes.Buffer
	g := gzip.NewWriter(&gz)
	g.Write([]byte("hello"))
	g.Close()
	f.Add(byte(1), gz.Bytes())
	f.Add(byte(4), lz4Blocks(content(300)))
	f.Fuzz(func(t *testing.T, kind byte, b []byte) {
		if out, err := Decompress(kind, b); err == nil && kind == 4 && len(out) > 256*len(b)+64 {
			t.Fatalf("%d bytes became %d", len(b), len(out))
		}
	})
}
