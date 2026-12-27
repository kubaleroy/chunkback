//go:build server

package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestServerSplit builds the folders of Paper up to 1.21 by hand, with the
// Nether and the End next to the world, and lets the vanilla server check the
// result after putting them together again.
func TestServerSplit(t *testing.T) {
	s, e := setup(t)
	w := e.Opt.World
	s.run("save-all flush")
	if exists(filepath.Join(w, "dimensions/minecraft/overworld")) {
		t.Skip("this version keeps everything in one folder")
	}
	build(s)
	dims := map[string]string{"the_nether": "DIM-1", "the_end": "DIM1"}
	blocks := func(block string) {
		for d := range dims {
			s.run("execute in "+d+" run forceload add 0 0 15 15", "execute in "+d+" run fill 1 100 1 6 100 6 "+block, "execute in "+d+" run setblock 2 101 2 chest{Items:[{Slot:0b,id:\"minecraft:diamond\",count:9}]}")
		}
	}
	blocks("gold_block")
	alice := s.join("Alice")
	s.run("tp Alice 36 170 36")
	s.outfit("Alice")
	want := s.belongings(e, alice.uuid)
	s.leave(alice)
	time.Sleep(2 * time.Second)
	s.stop()

	split := func() {
		for d, f := range dims {
			os.MkdirAll(w+"_"+d, 0o755)
			b, _ := os.ReadFile(filepath.Join(w, "level.dat"))
			os.WriteFile(filepath.Join(w+"_"+d, "level.dat"), b, 0o644)
			if err := os.Rename(filepath.Join(w, f), filepath.Join(w+"_"+d, f)); err != nil {
				t.Fatal(err)
			}
		}
	}
	join := func() {
		for d, f := range dims {
			if err := os.Rename(filepath.Join(w+"_"+d, f), filepath.Join(w, f)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// w_the_nether is only a name for the test; Paper says w_nether.
	fix := func() { os.Rename(w+"_the_nether", w+"_nether") }
	unfix := func() { os.Rename(w+"_nether", w+"_the_nether") }
	split()
	fix()
	good := snap(t, e)
	if d, _ := e.Dims(good); len(d) != 3 {
		t.Fatal("dimensions: ", d)
	}

	harm := func() {
		unfix()
		join()
		s.start()
		grief(s)
		for d := range dims {
			s.run("execute in " + d + " run fill 0 100 0 8 104 8 air")
		}
		alice := s.join("Alice")
		s.run("clear Alice", "tp Alice 0 200 0")
		s.leave(alice)
		s.stop()
		split()
		fix()
	}
	check := func(what string) {
		t.Helper()
		unfix()
		join()
		s.start()
		s.run("forceload add 0 0 95 95")
		time.Sleep(3 * time.Second)
		s.checkBuild()
		for d := range dims {
			s.want("execute in "+d+" run data get block 2 101 2 Items", "diamond")
			s.want("execute in "+d+" if block 3 100 3 gold_block", "passed")
		}
		alice := s.join("Alice")
		s.same(what, s.belongings(e, alice.uuid), want, "Inventory", "equipment", "EnderItems", "XpLevel")
		s.leave(alice)
		s.stop()
		split()
		fix()
	}

	harm()
	for _, a := range []Area{home, {Dim: "nether", X2: 15, Z2: 15}, {Dim: "end", X2: 15, Z2: 15}} {
		if r, err := e.Restore(good, a); err != nil || r.Live {
			t.Fatal(a, r, err)
		}
	}
	if _, err := e.RestorePlayer(good, "Alice", true); err != nil {
		t.Fatal(err)
	}
	if !exists(w+"_nether/DIM-1/region") || exists(w+"/DIM-1") {
		t.Error("the nether went into the wrong folder")
	}
	check("areas")

	harm()
	_, aside, err := e.RestoreWorld(good, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"", "_nether", "_the_end"} {
		if !exists(aside+k) || !exists(w+k) {
			t.Error("missing after restoring the world: ", k)
		}
	}
	check("world")
}
