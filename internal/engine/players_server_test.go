//go:build server

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/world"
)

func (s *server) outfit(name string) {
	s.t.Helper()
	at := func(slot, item string) {
		s.t.Helper()
		s.run("item replace entity " + name + " " + slot + " with " + item)
	}
	at("hotbar.0", `diamond_sword[enchantments={sharpness:5,unbreaking:3},custom_name="Slayer",damage=12]`)
	at("hotbar.1", `diamond 64`)
	at("hotbar.2", `shulker_box[custom_name={text:"Loot",color:"gold"},container=[{slot:0,item:{id:"stone",count:64}},{slot:5,item:{id:"diamond_pickaxe",count:1,components:{enchantments:{efficiency:4}}}},{slot:26,item:{id:"bundle",count:1,components:{bundle_contents:[{id:"diamond",count:7}]}}}]]`)
	at("hotbar.3", `bundle[bundle_contents=[{id:"emerald",count:16},{id:"gold_ingot",count:8}]]`)
	at("hotbar.8", `enchanted_book[stored_enchantments={mending:1}]`)
	at("inventory.0", `cobblestone 64`)
	at("inventory.26", `ender_pearl[custom_name=["Far",{text:" away",color:"red"}]] 16`)
	at("armor.head", `diamond_helmet[enchantments={protection:4}]`)
	at("armor.chest", `elytra`)
	at("armor.legs", `iron_leggings`)
	at("armor.feet", `diamond_boots`)
	at("weapon.offhand", `shield`)
	at("enderchest.0", `netherite_ingot 12`)
	at("enderchest.26", `shulker_box[container=[{slot:13,item:{id:"nether_star",count:2}}]]`)
	s.run("xp set "+name+" 30 levels", "effect give "+name+" speed 100000 1")
}

// belongings are read from the file, because Paper cuts long answers short.
func (s *server) belongings(e *Engine, uuid string) map[string]string {
	s.t.Helper()
	s.run("save-all flush")
	b, err := os.ReadFile(playerFile(e, uuid))
	if err != nil {
		s.t.Fatal(err)
	}
	if b, err = world.Gunzip(b); err != nil {
		s.t.Fatal(err)
	}
	d, err := nbt.Decode(b)
	if err != nil {
		s.t.Fatal(err)
	}
	m := map[string]string{}
	for _, k := range []string{"Inventory", "equipment", "EnderItems", "XpLevel"} {
		m[k] = fmt.Sprintf("%#v", d.Root[k])
	}
	return m
}

func (s *server) same(what string, got, want map[string]string, keys ...string) {
	s.t.Helper()
	for _, k := range keys {
		if got[k] != want[k] {
			s.t.Errorf("%s: %s is\n%s\nwant\n%s", what, k, got[k], want[k])
		}
	}
}

func playerFile(e *Engine, uuid string) string {
	for _, d := range []string{"players/data", "playerdata"} {
		if _, err := os.Stat(filepath.Join(e.Opt.World, d)); err == nil {
			return filepath.Join(e.Opt.World, d, uuid+".dat")
		}
	}
	return ""
}

// records are the player files that a restore must leave alone.
func records(t *testing.T, e *Engine, uuid string) string {
	out := ""
	for _, p := range []string{"players/stats", "stats", "players/advancements", "advancements"} {
		if b, err := os.ReadFile(filepath.Join(e.Opt.World, p, uuid+".json")); err == nil {
			out += string(b)
		}
	}
	if len(out) < 100 {
		t.Error("no statistics and advancements found")
	}
	return out
}

func TestServerPlayers(t *testing.T) {
	s, e := setup(t)
	s.run("forceload add 0 0 40 40", "fill 0 199 0 40 199 40 stone", "gamerule keep_inventory false", "save-all flush")
	alice := s.join("Alice")
	s.run("tp Alice 8 200 8")
	s.outfit("Alice")
	want := s.belongings(e, alice.uuid)
	rich := snap(t, e)

	v, err := e.ViewPlayer(rich, "aLICE")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for where, l := range map[string][]Item{"": v.Items, "ender ": v.Ender} {
		for _, i := range l {
			got[where+i.Slot] = strings.TrimSpace(fmt.Sprint(i.Count, " ", strings.TrimPrefix(i.ID, "minecraft:"), " ", i.Name, " ", i.Enchants))
			for _, c := range i.Contents {
				got[where+i.Slot] += fmt.Sprintf(" {%s: %d %s %v}", c.Slot, c.Count, strings.TrimPrefix(c.ID, "minecraft:"), c.Enchants)
				for _, d := range c.Contents {
					got[where+i.Slot] += fmt.Sprintf(" {{%d %s}}", d.Count, strings.TrimPrefix(d.ID, "minecraft:"))
				}
			}
		}
	}
	see := map[string]string{
		"0":    "1 diamond_sword Slayer [sharpness 5 unbreaking 3]",
		"1":    "64 diamond  []",
		"2":    "1 shulker_box Loot [] {0: 64 stone []} {5: 1 diamond_pickaxe [efficiency 4]} {26: 1 bundle []} {{7 diamond}}",
		"3":    "1 bundle  [] {: 16 emerald []} {: 8 gold_ingot []}",
		"8":    "1 enchanted_book  [mending 1]",
		"9":    "64 cobblestone  []",
		"35":   "16 ender_pearl Far away []",
		"head": "1 diamond_helmet  [protection 4]", "chest": "1 elytra  []", "legs": "1 iron_leggings  []", "feet": "1 diamond_boots  []", "offhand": "1 shield  []",
		"ender 0": "12 netherite_ingot  []", "ender 26": "1 shulker_box  [] {13: 2 nether_star []}",
	}
	if !reflect.DeepEqual(got, see) {
		t.Errorf("view:\n got %q\nwant %q", got, see)
	}
	if v.Level != 30 || v.Health != 20 || v.Name != "Alice" || v.UUID != alice.uuid {
		t.Errorf("view: %+v", v)
	}

	refused := func(what, part string, src *Snapshot, everything bool) {
		t.Helper()
		if r, err := e.RestorePlayer(src, "Alice", everything); err == nil {
			t.Errorf("%s: not refused: %+v", what, *r)
		} else if !strings.Contains(err.Error(), part) {
			t.Errorf("%s: %v", what, err)
		} else {
			t.Logf("%s: %v", what, err)
		}
	}
	restore := func(src *Snapshot, everything bool) *Result {
		t.Helper()
		before := records(t, e, alice.uuid)
		r, err := e.RestorePlayer(src, "Alice", everything)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%+v", *r)
		if records(t, e, alice.uuid) != before {
			t.Error("advancements or statistics changed")
		}
		return r
	}

	// Online, alive and on the death screen.
	refused("online", "is online", rich, false)
	refused("online", "is online", rich, true)
	s.same("online", s.belongings(e, alice.uuid), want, "Inventory", "equipment", "EnderItems", "XpLevel")

	// Only the inventory, with the server running.
	s.run("clear Alice", "xp set Alice 2 levels", "item replace entity Alice enderchest.0 with dirt 3", "give Alice apple 5", "effect clear Alice", "tp Alice 30 200 30")
	poor := s.belongings(e, alice.uuid)
	s.leave(alice)
	res := restore(rich, false)
	if !res.Live {
		t.Error("not marked as live")
	}
	alice = s.join("Alice")
	now := s.belongings(e, alice.uuid)
	s.same("inventory", now, want, "Inventory", "equipment", "XpLevel")
	s.same("inventory", now, poor, "EnderItems")
	s.want("data get entity Alice Pos", "[30.5d")
	if strings.Contains(s.run("data get entity Alice active_effects"), "entity data") {
		t.Error("the effects came back too")
	}

	// Undo, then everything.
	s.leave(alice)
	pre, err := e.Find(res.Before)
	if err != nil {
		t.Fatal(err)
	}
	restore(pre, false)
	alice = s.join("Alice")
	s.same("undo", s.belongings(e, alice.uuid), poor, "Inventory", "equipment", "EnderItems", "XpLevel")
	s.leave(alice)
	restore(rich, true)
	alice = s.join("Alice")
	s.same("everything", s.belongings(e, alice.uuid), want, "Inventory", "equipment", "EnderItems", "XpLevel")
	s.want("data get entity Alice Pos", "[8.5d")
	s.want("data get entity Alice active_effects", "minecraft:speed")

	// Dead. Whatever is put into the file of a dead player is gone when they
	// press Respawn.
	s.run("kill Alice", "kill @e[type=item]", "kill @e[type=experience_orb]")
	refused("death screen", "is online", rich, false)
	s.leave(alice)
	refused("dead", "dead", rich, false)
	restore(rich, true)
	alice = s.join("Alice")
	alice.respawn()
	s.want("data get entity Alice Health", "20.0f")
	s.same("dead, everything", s.belongings(e, alice.uuid), want, "Inventory", "equipment", "EnderItems", "XpLevel")
	s.run("kill Alice", "kill @e[type=item]", "kill @e[type=experience_orb]")
	for i := 0; i < 20 && !strings.Contains(s.run("data get entity Alice Health"), "20.0f"); i++ {
		alice.respawn()
		time.Sleep(200 * time.Millisecond)
	}
	s.leave(alice)
	restore(rich, false)
	alice = s.join("Alice")
	s.same("after respawning", s.belongings(e, alice.uuid), want, "Inventory", "equipment", "XpLevel")

	// With the server stopped, by UUID.
	s.run("clear Alice")
	s.leave(alice)
	s.stop()
	if r, err := e.RestorePlayer(rich, alice.uuid, false); err != nil || r.Live {
		t.Fatal(r, err)
	}
	// And a player whose files are gone.
	bobless := rich
	s.start()
	alice = s.join("Alice")
	s.same("stopped", s.belongings(e, alice.uuid), want, "Inventory", "equipment", "EnderItems", "XpLevel")
	s.leave(alice)
	p := playerFile(e, alice.uuid)
	os.Remove(p)
	os.Remove(p + "_old")
	refused("no file", "no current data", bobless, false)
	restore(rich, true)
	alice = s.join("Alice")
	s.same("file was gone", s.belongings(e, alice.uuid), want, "Inventory", "equipment", "EnderItems", "XpLevel")
	if _, err := e.RestorePlayer(rich, "Bob", true); err == nil {
		t.Error("restored somebody who is not in the snapshot")
	}
	log, _ := os.ReadFile(filepath.Join(s.dir, "out.log"))
	for _, l := range strings.Split(string(log), "\n") {
		if strings.Contains(l, "Failed to load player") || strings.Contains(l, "Failed to save player") {
			t.Error(l)
		}
	}
}
