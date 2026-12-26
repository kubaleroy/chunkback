package store

import (
	"bytes"
	"errors"
	"flag"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func FuzzDelta(f *testing.F) {
	f.Add([]byte("hello world, hello world"), []byte("hello brave world, hello world"))
	f.Add([]byte{}, []byte("x"))
	f.Fuzz(func(t *testing.T, a, b []byte) {
		got, err := applyDelta(a, makeDelta(a, b), len(b))
		if err != nil || !bytes.Equal(got, b) {
			t.Fatalf("round trip failed: %v", err)
		}
	})
}

func FuzzApplyDelta(f *testing.F) {
	f.Add([]byte("abc"), []byte{3, 0}, 1)
	f.Fuzz(func(t *testing.T, base, delta []byte, size int) {
		if size >= 0 && size < 1<<20 {
			applyDelta(base, delta, size) // must not panic
		}
	})
}

func edit(r *rand.Rand, b []byte) []byte {
	c := append([]byte(nil), b...)
	for range 1 + r.Intn(4) {
		i := r.Intn(len(c))
		switch r.Intn(3) {
		case 0:
			c[i]++
		case 1:
			ins := make([]byte, r.Intn(40))
			r.Read(ins)
			c = append(c[:i:i], append(ins, c[i:]...)...)
		case 2:
			c = append(c[:i:i], c[min(i+r.Intn(40), len(c)):]...)
		}
	}
	return c
}

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestHistorySurvivesGCAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	if err := Init(dir); err != nil {
		t.Fatal(err)
	}
	s := open(t, dir)
	r := rand.New(rand.NewSource(1))
	cur := make([]byte, 20000)
	r.Read(cur)
	var hs []Hash
	want := map[Hash][]byte{}
	var last Hash
	for range 120 {
		w := s.NewWriter()
		h, err := w.Put(cur, last)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
		hs, last = append(hs, h), h
		want[h] = cur
		cur = edit(r, cur)
	}
	if b := s.Stats().Bytes; b > 400_000 {
		t.Errorf("120 small edits of 20 kB took %d bytes", b)
	}
	keep := map[Hash]bool{}
	for i, h := range hs {
		if i%7 == 0 {
			keep[h] = true
		}
	}
	if _, err := s.GC(keep); err != nil {
		t.Fatal(err)
	}
	for _, st := range []*Store{s, open(t, dir)} {
		if st.Stats().Packs > 16 {
			t.Errorf("small packs were not merged: %d left", st.Stats().Packs)
		}
		for h := range keep {
			b, err := st.Get(h)
			if err != nil || !bytes.Equal(b, want[h]) {
				t.Fatalf("lost %s after GC: %v", h, err)
			}
		}
		if bad := st.Verify(nil); len(bad) > 0 {
			t.Fatalf("verify: %v", bad)
		}
	}
	if _, err := s.GC(map[Hash]bool{}); err != nil {
		t.Fatal(err)
	}
	if n := s.Stats().Blobs; n != 0 {
		t.Errorf("%d blobs left after removing everything", n)
	}
}

func TestDamageIsDetected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	Init(dir)
	s := open(t, dir)
	w := s.NewWriter()
	data := make([]byte, 5000)
	rand.New(rand.NewSource(2)).Read(data)
	h, _ := w.Put(data, Hash{})
	w.Commit()
	m, _ := filepath.Glob(filepath.Join(dir, "packs", "*.pack"))
	b, _ := os.ReadFile(m[0])
	b[2000] ^= 1
	os.WriteFile(m[0], b, 0o644)
	s2 := open(t, dir)
	_, err := s2.Get(h)
	var d *DamagedError
	if !errors.As(err, &d) {
		t.Fatalf("flipped bit was not noticed: %v", err)
	}
	if len(s2.Verify(nil)) != 1 {
		t.Error("verify missed the damage")
	}
	if _, err := s2.GC(map[Hash]bool{h: true, {1}: true}); err == nil {
		t.Error("GC went ahead with missing data")
	}
	if _, err := os.Stat(m[0]); err != nil {
		t.Error("GC removed a pack although it failed")
	}
}

func TestAbortLeavesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	Init(dir)
	s := open(t, dir)
	w := s.NewWriter()
	w.Put([]byte("something"), Hash{})
	w.Abort()
	ents, _ := os.ReadDir(filepath.Join(dir, "packs"))
	if len(ents) != 0 {
		t.Errorf("left behind: %v", ents)
	}
}

var everyBit = flag.Bool("every-bit", false, "try every bit instead of every eleventh")

func TestInitAfterCrash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	for _, d := range []string{"packs", "cache"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, ".tmp-123"), []byte("{"), 0o644)
	if err := Init(dir); err != nil {
		t.Fatal(err)
	}
	open(t, dir)
	dir = filepath.Join(t.TempDir(), "r")
	os.MkdirAll(filepath.Join(dir, "packs"), 0o755)
	os.WriteFile(filepath.Join(dir, "packs", "x.pack"), []byte("data"), 0o644)
	if Init(dir) == nil {
		t.Error("took over a folder with something in it")
	}
}

// A flipped bit in a pack is noticed wherever it is. The one exception is the
// zstd frame header, where a few bits do not matter; what is read back then
// still has the right checksum.
func TestVerifyNoticesEveryBit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	Init(dir)
	s := open(t, dir)
	w := s.NewWriter()
	r := rand.New(rand.NewSource(3))
	text := bytes.Repeat([]byte("some text that packs well "), 40)
	r.Read(text[:300])
	h, _ := w.Put(text, Hash{})
	w.Commit()
	w = s.NewWriter()
	w.Put(edit(r, text), h)
	w.Put([]byte("short"), Hash{})
	w.Commit()
	if s.Verify(nil); len(s.Damaged()) > 0 {
		t.Fatal(s.Damaged())
	}
	m, _ := filepath.Glob(filepath.Join(dir, "packs", "*.pack"))
	for _, p := range m {
		good, _ := os.ReadFile(p)
		starts := map[int]bool{}
		for _, l := range s.index {
			if filepath.Join(dir, "packs", l.pack.name) == p {
				starts[int(l.off)+recHead] = true
			}
		}
		step := 1
		if !*everyBit {
			step = 11
		}
		for i := 0; i < len(good)*8; i += step {
			bad := bytes.Clone(good)
			bad[i/8] ^= 1 << (i % 8)
			os.WriteFile(p, bad, 0o644)
			s, err := Open(dir)
			if err != nil {
				t.Fatalf("byte %d of %d: cannot open: %v", i/8, len(good), err)
			}
			if n := len(s.Verify(nil)) + len(s.Damaged()); n == 0 && !starts[i/8-4] && !starts[i/8-5] {
				t.Errorf("bit %d of byte %d of %d was not noticed", i%8, i/8, len(good))
			}
			s.Close()
		}
		os.WriteFile(p, good, 0o644)
	}
}

func TestDamagedDataIsReplaced(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	Init(dir)
	s := open(t, dir)
	data := make([]byte, 5000)
	rand.New(rand.NewSource(2)).Read(data)
	w := s.NewWriter()
	h, _ := w.Put(data, Hash{})
	w.Commit()
	m, _ := filepath.Glob(filepath.Join(dir, "packs", "*.pack"))
	b, _ := os.ReadFile(m[0])
	b[2000] ^= 1
	os.WriteFile(m[0], b, 0o644)
	open(t, dir).Verify(nil)
	s = open(t, dir) // another process still knows
	w = s.NewWriter()
	w.Put(data, Hash{})
	w.Commit()
	for _, s := range []*Store{s, open(t, dir)} {
		if got, err := s.Get(h); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("not replaced: %v", err)
		}
		if bad := s.Verify(nil); len(bad) > 0 {
			t.Error(bad)
		}
	}
}

// A reader in another process keeps working when packs are replaced.
func TestReaderDuringGC(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	Init(dir)
	s, reader := open(t, dir), open(t, dir)
	keep := map[Hash]bool{}
	r := rand.New(rand.NewSource(4))
	for i := range 40 {
		w := s.NewWriter()
		b := make([]byte, 3000)
		r.Read(b)
		h, _ := w.Put(b, Hash{})
		w.Commit()
		if i%2 == 0 {
			keep[h] = true
		}
		if i == 20 {
			reader.Reload()
		}
	}
	if freed, err := s.GC(keep); err != nil || freed <= 0 {
		t.Fatal(freed, err)
	}
	for h := range keep {
		if _, err := reader.Get(h); err != nil {
			t.Fatal(err)
		}
	}
}

// A blob nobody needed any more, whose base was cleaned up, does not count as
// stored when it is needed again.
func TestSameDataAfterGC(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	Init(dir)
	s := open(t, dir)
	r := rand.New(rand.NewSource(6))
	a, filler := make([]byte, 5000), make([]byte, 100000)
	r.Read(a)
	r.Read(filler)
	put := func(b []byte, base Hash) Hash {
		w := s.NewWriter()
		h, err := w.Put(b, base)
		if err == nil {
			err = w.Commit()
		}
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	ha := put(a, Hash{})
	b := edit(r, a)
	w := s.NewWriter()
	hb, _ := w.Put(b, ha)
	hf, _ := w.Put(filler, Hash{})
	w.Commit()
	if _, err := s.GC(map[Hash]bool{hf: true}); err != nil {
		t.Fatal(err)
	}
	if bad := s.Verify(nil); len(bad) > 0 {
		t.Errorf("a clean-up left damage: %v", bad)
	}
	put(b, Hash{})
	if got, err := s.Get(hb); err != nil || !bytes.Equal(got, b) {
		t.Errorf("lost: %v", err)
	}
}
