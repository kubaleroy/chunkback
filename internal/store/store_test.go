package store

import (
	"bytes"
	"errors"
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
