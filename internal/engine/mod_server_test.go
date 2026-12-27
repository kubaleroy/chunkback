//go:build server

package engine

import (
	"testing"
	"time"
)

// TestServerMod needs a Fabric server with the mod in testdata/mod, which adds
// a block with a state and data of its own, and a dimension.
func TestServerMod(t *testing.T) {
	s, e := setup(t)
	check := func() {
		t.Helper()
		for _, in := range []string{"overworld", "cbtest:odd"} {
			s.want("execute in "+in+" if block 20 100 20 cbtest:odd[axis=x]", "passed")
			s.want("execute in "+in+" run data get block 20 100 20 Note", "kept")
			s.want("execute in "+in+" if block 24 104 24 cbtest:odd[axis=z]", "passed")
		}
	}
	wreck := func() {
		for _, in := range []string{"overworld", "cbtest:odd"} {
			s.run("execute in " + in + " run fill 16 0 16 31 110 31 air")
		}
		time.Sleep(time.Second)
	}
	for _, in := range []string{"overworld", "cbtest:odd"} {
		s.run("execute in "+in+" run forceload add 0 0 47 47",
			"execute in "+in+` run fill 20 100 20 24 104 24 cbtest:odd[axis=x]{Note:"kept"}`,
			"execute in "+in+" run setblock 24 104 24 cbtest:odd[axis=z]")
	}
	check()
	good := snap(t, e)
	wreck()
	for _, live := range []bool{true, false} {
		if !live {
			wreck()
			s.stop()
		}
		for _, dim := range []string{"overworld", "cbtest:odd"} {
			a := Area{Dim: dim, X1: 16, Z1: 16, X2: 31, Z2: 31}
			res, err := e.Restore(good, a)
			if err != nil {
				t.Fatalf("%s, live %v: %v", dim, live, err)
			}
			t.Logf("%s: %+v", dim, *res)
			if n, sample := exact(t, e, good, snap(t, e), a); n > 0 {
				t.Errorf("%s, live %v: %d blocks differ: %v", dim, live, n, sample)
			}
			if b, err := e.Tile(good, withNS(dim), 0, 0, 0); err != nil || len(b) < 500 {
				t.Errorf("%s: a map tile of %d bytes: %v", dim, len(b), err)
			}
		}
		if !live {
			s.start()
		}
		check()
	}
}
