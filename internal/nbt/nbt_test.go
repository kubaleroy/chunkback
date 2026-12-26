package nbt

import (
	"bytes"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func sample() Compound {
	return Compound{
		"b": int8(-1), "s": int16(-300), "i": int32(1 << 30), "LastUpdate": int64(math.MinInt64), "f": float32(1.5), "d": -0.25,
		"ba": []byte{1, 2}, "str": "\xc0\x80 modified UTF-8 \xed\xa0\xbc", "ia": []int32{-1, 2}, "la": []int64{3, -4},
		"empty": List{Type: TagEnd}, "typed": List{Type: TagInt},
		"l":     List{Type: TagCompound, Items: []any{Compound{"": "wrapped"}, Compound{"LastUpdate": int64(7)}}},
		"Level": Compound{"InhabitedTime": int64(5), "deep": Compound{"LastUpdate": int64(6)}},
	}
}

func TestRoundTrip(t *testing.T) {
	c := sample()
	b, err := Encode(c)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Root, c) {
		t.Errorf("got %v", d.Root)
	}
	if len(d.Longs) != 2 {
		t.Errorf("longs: %v", d.Longs) // the nested ones are somebody else's
	}
	if got := Unwrap(d.Root.Items("l")[0]); got != "wrapped" {
		t.Errorf("unwrap: %v", got)
	}
	for i := range b {
		if _, err := Decode(b[:i]); err == nil {
			t.Errorf("no error when cut at %d of %d", i, len(b))
		}
	}
}

func TestEncodeRefuses(t *testing.T) {
	for _, c := range []Compound{
		{"x": 1}, {"x": List{Type: TagInt, Items: []any{int8(1)}}}, {strings.Repeat("a", 70000): int8(1)}, {"x": Compound{"y": nil}},
	} {
		if _, err := Encode(c); err == nil {
			t.Errorf("encoded %.80v", c)
		}
	}
}

func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// Lists that claim to be long, inside each other, must not add up.
func TestNonsenseLengths(t *testing.T) {
	b := []byte{TagCompound, 0, 0, TagList, 0, 0}
	for range 500 {
		b = append(b, TagList, 0, 1, 0, 0)
	}
	b = append(b, make([]byte, 1<<17)...)
	if n := allocated(func() { Decode(b) }); n > 100<<20 {
		t.Errorf("%d bytes made it allocate %d MB", len(b), n>>20)
	}
	deep := []byte{TagCompound, 0, 0}
	for range 5000 {
		deep = append(deep, TagCompound, 0, 0)
	}
	if _, err := Decode(deep); err == nil || !strings.Contains(err.Error(), "deep") {
		t.Errorf("nesting: %v", err)
	}
}

func FuzzDecode(f *testing.F) {
	b, _ := Encode(sample())
	f.Add(b)
	f.Add([]byte{TagCompound, 0, 0, TagList, 0, 0, TagCompound, 0, 0, 0, 3, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		var d *Doc
		var err error
		if n := allocated(func() { d, err = Decode(b) }); n > 1<<20+uint64(len(b))*600 {
			t.Fatalf("%d bytes made it allocate %d", len(b), n)
		}
		if err != nil {
			return
		}
		for n, o := range d.Longs {
			if o < 0 || o+8 > len(b) {
				t.Fatalf("offset of %s", n)
			}
		}
		out, err := Encode(d.Root)
		if err != nil {
			t.Fatal(err)
		}
		d2, err := Decode(out)
		if err != nil {
			t.Fatal(err)
		}
		if out2, _ := Encode(d2.Root); !bytes.Equal(out, out2) {
			t.Fatal("not stable")
		}
	})
}
