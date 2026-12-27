//go:build server

package engine

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/store"
)

var (
	oldJar  = flag.String("old-jar", "", "server jar from before 26.1, for the upgrade test")
	oldJava = flag.String("old-java", "java", "java to run it with")
)

func TestServerUpgrade(t *testing.T) {
	if *serverJar == "" || *oldJar == "" || *serverJar == *oldJar {
		t.Skip("needs two versions as -server-jar and -old-jar")
	}
	newJar, newJava := *serverJar, *javaBin
	*serverJar, *javaBin = *oldJar, *oldJava
	s, e := setup(t)
	*serverJar, *javaBin = newJar, newJava
	build(s)
	for _, d := range []string{"the_nether", "the_end"} {
		s.run("execute in "+d+" run forceload add 0 0 15 15", "execute in "+d+" run fill 1 100 1 6 100 6 gold_block", "execute in "+d+" run setblock 2 101 2 chest{Items:[{Slot:0b,id:\"minecraft:diamond\",count:9}]}")
	}
	alice := s.join("Alice")
	s.run("tp Alice 36 170 36", "gamemode creative Alice")
	s.outfit("Alice")
	want := s.belongings(e, alice.uuid)
	s.leave(alice)
	time.Sleep(2 * time.Second)
	s.stop()
	old := snap(t, e)
	back := filepath.Join(s.dir, "oldworld")
	if out, err := exec.Command("cp", "-a", e.Opt.World, back).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}

	s.jar, s.java = newJar, newJava
	s.start("--forceUpgrade")
	s.checkBuild()
	up := snap(t, e)
	t.Logf("upgraded: %d chunks, %d changed, %d new, %d placed, %d removed, %d bytes", up.Chunks, up.Changed, up.NewChunk, up.Placed, up.Removed, up.Bytes)
	da, _ := e.Dims(old)
	db, _ := e.Dims(up)
	for d, r := range da {
		if len(db[d]) != len(r) {
			t.Errorf("%s had %d regions and has %d", d, len(r), len(db[d]))
		}
		for _, k := range r {
			for _, x := range []*Snapshot{old, up} {
				if b, err := e.Tile(x, d, k.X, k.Z, 0); err != nil || len(b) < 500 {
					t.Errorf("tile %s %+v: %d bytes, %v", d, k, len(b), err)
				}
			}
		}
	}
	if up.NewChunk > up.Chunks/10 {
		t.Errorf("history was cut: %d of %d chunks are new", up.NewChunk, up.Chunks)
	}
	sites, err := e.Compare(old, up)
	if err != nil {
		t.Fatal(err)
	}
	for i, x := range sites {
		if i < 12 {
			t.Logf("%+v", x)
		}
		if p, r := x.Count(); p+r > 100 {
			t.Errorf("the upgrade counts as building: %+v", x)
		}
	}
	if n, sample := exact(t, e, old, up, home); n > 0 {
		t.Logf("%d blocks spelled differently: %s", n, strings.Join(sample, "\n"))
	}

	// Live, from before the upgrade.
	grief(s)
	res, err := e.Restore(old, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", *res)
	if res.Differ > 0 || res.Blocks > 60000 {
		t.Error("blocks differ, or too many were replaced")
	}
	s.checkBuild()
	if res, err := e.RestorePlayer(old, "Alice", false); err != nil {
		t.Log("inventory: ", err)
	} else {
		t.Log("inventory: ", *res)
	}
	alice = s.join("Alice")
	t.Log(s.belongings(e, alice.uuid), want)
	s.run("clear Alice", "tp Alice 0 200 0")
	s.leave(alice)
	if _, err := e.RestorePlayer(old, "Alice", false); err == nil {
		t.Error("mixed two versions of a player")
	}
	if _, err := e.RestorePlayer(old, "Alice", true); err != nil {
		t.Fatal(err)
	}
	alice = s.join("Alice")
	got := s.belongings(e, alice.uuid)
	s.want("data get entity Alice Pos", "[36.5d")
	for _, x := range []string{"Slayer", "sharpness", "nether_star", "ender_pearl", "mending"} {
		if !strings.Contains(got["Inventory"]+got["EnderItems"], x) {
			t.Errorf("%s is missing: %v", x, got)
		}
	}
	s.leave(alice)

	// Stopped. The nether is gone from the new world altogether.
	grief(s)
	s.stop()
	os.RemoveAll(filepath.Join(e.Opt.World, "dimensions/minecraft/the_nether"))
	for _, a := range []Area{home, {Dim: "the_nether", X2: 15, Z2: 15}, {Dim: "the_end", X2: 15, Z2: 15}} {
		res, err := e.Restore(old, a)
		if err != nil {
			t.Fatal(a, err)
		}
		t.Logf("%+v", *res)
	}
	checkAll := func() {
		t.Helper()
		s.run("forceload add 0 0 95 95", "execute in the_nether run forceload add 0 0 15 15", "execute in the_end run forceload add 0 0 15 15")
		time.Sleep(4 * time.Second)
		s.checkBuild()
		s.want("execute in the_nether run data get block 2 101 2 Items", "diamond")
		s.want("execute in the_end run data get block 2 101 2 Items", "diamond")
	}
	s.start()
	checkAll()
	s.stop()

	// The whole world, which the server then upgrades again.
	res, aside, err := e.RestoreWorld(old, false)
	if err != nil {
		t.Fatal(err)
	}
	s.start()
	checkAll()
	alice = s.join("Alice")
	s.want("data get entity Alice Inventory", "Slayer")
	s.leave(alice)
	s.stop()
	if _, _, err := e.RestoreWorld(up, true); err != nil {
		t.Error("back to the upgraded world: ", err)
	}
	_, _ = res, aside

	// The other way round there is nothing the older server could load.
	st, err := store.Open(e.Store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oe := New(st, Options{World: back, Logf: t.Logf})
	if _, err := oe.Restore(up, home); err == nil {
		t.Error("newer area restored into an older world")
	} else {
		t.Log(err)
	}
	if _, err := oe.RestorePlayer(up, "Alice", true); err == nil {
		t.Error("newer player restored into an older world")
	}
	if _, _, err := oe.RestoreWorld(up, false); err == nil {
		t.Error("newer world restored over an older one")
	}
	log, _ := os.ReadFile(filepath.Join(s.dir, "out.log"))
	for _, l := range strings.Split(string(log), "\n") {
		if strings.Contains(l, "/ERROR") && !strings.Contains(l, "ygg") {
			t.Log(l)
		}
	}
}
