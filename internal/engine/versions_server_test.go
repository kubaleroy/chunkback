//go:build server

package engine

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// either runs the first of the commands that this version of the game knows.
func (s *server) either(cmds ...string) {
	s.t.Helper()
	out := ""
	for _, c := range cmds {
		o, err := s.c.Run(c)
		if err != nil {
			s.t.Fatalf("%s: %v", c, err)
		}
		if !unknownCommand(o) && !strings.Contains(o, "<--[HERE]") && !strings.Contains(o, "Incorrect argument") {
			return
		}
		out = o
	}
	s.t.Fatalf("%s: %s", cmds[0], out)
}

// buildAny is build for every version since 1.13.
func buildAny(s *server, version int) {
	s.t.Helper()
	text := func(t string) string { // texts were JSON in a string until 1.21.5
		if version >= 4325 {
			return `"` + t + `"`
		}
		return `'{"text":"` + t + `"}'`
	}
	one, enchanted := `Count:1b`, `tag:{Enchantments:[{id:"minecraft:sharpness",lvl:5s}]}`
	if version >= 3837 { // 1.20.5
		one, enchanted = `count:1`, `components:{"minecraft:enchantments":{"minecraft:sharpness":5}}`
		if version < 4325 {
			enchanted = `components:{"minecraft:enchantments":{levels:{"minecraft:sharpness":5}}}`
		}
	}
	sign := `{Text2:` + text("World") + `}`
	if version >= 3463 { // 1.20
		sign = `{front_text:{messages:[` + strings.Join([]string{text("Hello"), text("World"), text(""), text("")}, ",") + `]}}`
	}
	s.run("forceload add 0 0 95 95")
	s.either("gamerule random_tick_speed 0", "gamerule randomTickSpeed 0")
	s.run("fill 16 150 16 48 150 48 stone_bricks",
		"fill 20 151 20 40 156 40 oak_planks hollow",
		`setblock 22 151 22 chest[facing=west]{Items:[{Slot:0b,id:"minecraft:diamond",`+one+`},{Slot:3b,id:"minecraft:diamond_sword",`+one+`,`+enchanted+`}]}`,
		"fill 24 151 24 30 151 30 water",
		"setblock 26 151 26 oak_fence[waterlogged=true]", "setblock 27 151 26 oak_stairs[facing=east,half=top]",
		"setblock 32 151 32 oak_door[half=lower]", "setblock 32 152 32 oak_door[half=upper]",
		"setblock 33 151 33 red_bed[part=foot,facing=south]", "setblock 33 151 34 red_bed[part=head,facing=south]",
		"setblock 34 152 34 stone", "setblock 34 153 34 torch", "setblock 35 152 34 wall_torch[facing=east]",
		"setblock 36 151 36 redstone_block", "setblock 37 151 36 redstone_lamp[lit=true]", "setblock 38 151 36 repeater[facing=west,delay=3]",
		`summon item_frame 21 153 30 {Facing:5b,Item:{id:"minecraft:clock",`+one+`}}`,
		`summon armor_stand 30 151 38 {CustomName:`+text("Bob")+`}`)
	s.either("setblock 23 151 22 oak_sign"+sign, "setblock 23 151 22 sign"+sign)
	time.Sleep(2 * time.Second)
}

func (s *server) wantAny(part string, cmds ...string) {
	s.t.Helper()
	out := ""
	for _, c := range cmds {
		o := s.run(c)
		if strings.Contains(o, part) {
			return
		}
		out += o + "\n"
	}
	s.t.Errorf("%s\n got %q\nwant %q", cmds[0], out, part)
}

func (s *server) checkAny() {
	s.t.Helper()
	// Paper cuts long answers short, so ask for the small part.
	s.wantAny("sharpness", "data get block 22 151 22 Items[1].components", "data get block 22 151 22 Items[1].tag")
	s.wantAny("World", "data get block 23 151 22 front_text.messages[1]", "data get block 23 151 22 Text2")
	s.want("execute if block 26 151 26 oak_fence[waterlogged=true]", "passed")
	s.want("execute if block 32 152 32 oak_door[half=upper]", "passed")
	s.want("execute if block 33 151 34 red_bed[part=head]", "passed")
	s.want("execute if block 34 153 34 torch", "passed")
	s.want("execute if block 40 156 40 oak_planks", "passed")
	s.want("execute if entity @e[type=item_frame,x=20,y=152,z=29,dx=3,dy=3,dz=3]", "ount: 1")
	s.want("execute if entity @e[type=armor_stand,name=Bob]", "ount: 1")
}

var trouble = regexp.MustCompile(`(?i)exception|corrupt|couldn't load|failed to (load|read|parse)|wrong location|chunk.*error`)

// TestServerVersions is one walk through everything that can be done with a
// world, for any version since 1.13, and for servers with mods or plugins.
func TestServerVersions(t *testing.T) {
	s, e := setup(t)
	// Not the caves: in new terrain, water and lava flow there for minutes.
	above := home
	above.Height, above.Y1, above.Y2 = true, 65, 250
	info := snap(t, e).World
	t.Logf("%+v", info)
	buildAny(s, info.DataVersion)
	s.checkAny()
	// The nether is in a folder of its own, which on Paper was even outside the world.
	nether := Area{Dim: "the_nether", X1: 0, Z1: 0, X2: 15, Z2: 15, Height: true, Y1: 100, Y2: 110}
	s.run("execute in the_nether run forceload add 0 0 15 15", "execute in the_nether run fill 2 100 2 6 104 6 gold_block")
	gone := "execute in the_nether run fill 2 100 2 6 104 6 air"
	gold := func() { t.Helper(); s.want("execute in the_nether if block 6 104 6 gold_block", "passed") }
	gold()
	good := snap(t, e)
	dims, err := e.Dims(good)
	if err != nil || len(dims["minecraft:overworld"]) == 0 {
		t.Fatal("no overworld: ", dims, err)
	}
	if b, err := e.Tile(good, "minecraft:overworld", 0, 0, 0); err != nil || len(b) < 2000 {
		t.Errorf("a map tile of %d bytes: %v", len(b), err)
	}
	wreck := func() { // the rim keeps the lava in the area; what comes in from outside stays
		s.run("fill 16 151 16 48 157 16 glass", "fill 16 151 48 48 157 48 glass", "fill 16 151 16 16 157 48 glass", "fill 48 151 16 48 157 48 glass",
			"fill 18 151 18 44 157 44 air", "fill 18 151 18 30 155 30 lava", "fill 31 151 18 44 153 44 water",
			"kill @e[type=item_frame]", "kill @e[type=armor_stand]", "kill @e[type=item]", "fill 60 70 60 80 80 80 gold_block")
		time.Sleep(2 * time.Second)
	}
	wreck()
	bad := snap(t, e)
	sites, err := e.Compare(good, bad)
	placed, removed := 0, 0
	for _, x := range sites {
		placed += x.Placed["minecraft:gold_block"]
		removed += x.Removed["minecraft:oak_planks"]
	}
	if err != nil || placed != 21*21*11 || removed < 1000 {
		t.Errorf("%d gold blocks placed, %d planks removed: %v", placed, removed, err)
	}

	res, err := e.Restore(good, above)
	if info.DataVersion < 3105 { // no /place template before 1.19
		if err == nil || !strings.Contains(err.Error(), "1.19") {
			t.Error("live, before 1.19: ", err)
		}
	} else if err != nil {
		t.Error("live: ", err)
	} else {
		t.Logf("live: %+v", *res)
		if !res.Live || res.Differ > 0 || len(res.Notes) > 0 {
			t.Error("not everything is back")
		}
		s.checkAny()
		s.run(gone)
		if _, err := e.Restore(good, nether); err != nil {
			t.Error("live, nether: ", err)
		}
		gold()
		if n, sample := exact(t, e, good, snap(t, e), above); n > 40 {
			t.Errorf("live: %d blocks differ: %v", n, sample)
		}
		s.want("forceload query 0 0", "is marked")
		wreck()
	}

	s.run(gone)
	s.stop()
	res, err = e.Restore(good, home)
	if info.DataVersion >= 2566 {
		if err != nil {
			t.Fatal("stopped: ", err)
		}
		if n, sample := exact(t, e, good, snap(t, e), home); n != 0 {
			t.Errorf("stopped: %d blocks differ: %v", n, sample)
		}
		if _, err := e.Restore(good, Area{Dim: "the_nether", X1: 0, Z1: 0, X2: 15, Z2: 15}); err != nil {
			t.Error("stopped, nether: ", err)
		}
		s.start()
		s.run("forceload add 0 0 95 95")
		time.Sleep(2 * time.Second)
		s.checkAny()
		gold()
		s.run(gone)
		wreck()
		s.stop()
		if _, _, err := e.RestoreWorld(good, false); err != nil {
			t.Fatal("world: ", err)
		}
	} else {
		if err == nil {
			t.Error("rewrote a world without knowing whether a server uses it")
		}
		t.Log("stopped: ", err)
		w := e.Opt.World
		if err := os.Rename(w, w+"-old"); err != nil {
			t.Fatal(err)
		}
		if err := e.Export(good, w); err != nil {
			t.Fatal("export: ", err)
		}
	}
	s.start()
	time.Sleep(2 * time.Second)
	s.checkAny()
	gold()
	if bad := e.Store.Verify(nil); len(bad) > 0 {
		t.Error(bad)
	}
	log, _ := os.ReadFile(filepath.Join(s.dir, "out.log"))
	for _, l := range strings.Split(string(log), "\n") {
		if trouble.MatchString(l) {
			t.Log("server: ", l)
		}
	}
}
