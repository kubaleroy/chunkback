// Package blocks knows how blocks look on a map and which of them change
// without anyone building.
package blocks

import (
	_ "embed"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
)

// colors.txt holds the map colour of every block of Minecraft 26.4.1, as
// reported by the game itself, plus our own colours for a few blocks that the
// in-game map leaves out, such as glass and rails, and calmer greens.
//
//go:embed colors.txt
var colorFile string

type RGB [3]uint8

var table = sync.OnceValue(func() map[string]RGB {
	m := map[string]RGB{}
	for _, l := range strings.Split(strings.TrimSpace(colorFile), "\n") {
		name, hex, ok := strings.Cut(strings.TrimSpace(l), " ")
		v, err := strconv.ParseUint(hex, 16, 32)
		if ok && err == nil {
			m[name] = RGB{uint8(v >> 16), uint8(v >> 8), uint8(v)}
		}
	}
	return m
})

// Older names of blocks that have since been renamed.
var renamed = map[string]string{
	"grass": "short_grass", "grass_path": "dirt_path", "chain": "iron_chain", "sign": "oak_sign",
}

func short(name string) string { return strings.TrimPrefix(name, "minecraft:") }

// Color returns a block's map colour. ok is false for blocks that a map should
// look through, such as air and torches.
func Color(name string) (c RGB, ok bool) {
	n := short(name)
	if c, ok = table()[n]; ok {
		return c, true
	}
	if r := renamed[n]; r != "" {
		c, ok = table()[r]
		return c, ok
	}
	if !strings.Contains(n, ":") {
		return RGB{}, false // a vanilla block without a map colour
	}
	return modded(n), true
}

// modded guesses a colour for a block from a mod by borrowing the colour of
// the vanilla block whose name fits best: "mod:maple_planks" looks like planks.
func modded(name string) RGB {
	_, n, _ := strings.Cut(name, ":")
	if c, ok := table()[n]; ok {
		return c
	}
	for _, dye := range []string{"light_blue", "light_gray", "white", "orange", "magenta", "yellow", "lime", "pink", "gray", "cyan", "purple", "blue", "brown", "green", "red", "black"} {
		if strings.HasPrefix(n, dye+"_") || strings.HasSuffix(n, "_"+dye) {
			return table()[dye+"_wool"]
		}
	}
	for _, kv := range [][2]string{
		{"leaves", "oak_leaves"}, {"planks", "oak_planks"}, {"log", "oak_log"}, {"wood", "oak_wood"}, {"slab", "oak_planks"},
		{"grass", "grass_block"}, {"dirt", "dirt"}, {"soil", "dirt"}, {"mud", "mud"}, {"sand", "sand"}, {"gravel", "gravel"},
		{"deepslate", "deepslate"}, {"brick", "bricks"}, {"ore", "stone"}, {"stone", "stone"}, {"rock", "stone"},
		{"snow", "snow"}, {"ice", "ice"}, {"glass", "glass"}, {"water", "water"}, {"lava", "lava"}, {"copper", "copper_block"},
		{"iron", "iron_block"}, {"gold", "gold_block"}, {"flower", "grass_block"}, {"plant", "grass_block"},
	} {
		if strings.Contains(n, kv[0]) {
			return table()[kv[1]]
		}
	}
	h := fnv.New32a()
	h.Write([]byte(n))
	v := h.Sum32()
	return RGB{uint8(96 + v%64), uint8(96 + v>>8%64), uint8(96 + v>>16%64)}
}

func IsAir(name string) bool {
	switch name {
	case "", "minecraft:air", "minecraft:cave_air", "minecraft:void_air":
		return true
	}
	return false
}

func IsWater(name string) bool {
	switch name {
	case "minecraft:water", "minecraft:bubble_column", "minecraft:kelp", "minecraft:kelp_plant", "minecraft:seagrass", "minecraft:tall_seagrass":
		return true
	}
	return false
}

var naturalExact = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`water lava bubble_column snow ice frosted_ice powder_snow fire soul_fire
		vine cave_vines cave_vines_plant weeping_vines weeping_vines_plant twisting_vines twisting_vines_plant glow_lichen
		kelp kelp_plant seagrass tall_seagrass sea_pickle sugar_cane bamboo bamboo_sapling cactus cactus_flower
		short_grass grass tall_grass fern large_fern bush firefly_bush leaf_litter wildflowers pink_petals dead_bush short_dry_grass tall_dry_grass
		brown_mushroom red_mushroom nether_wart cocoa sweet_berry_bush chorus_plant chorus_flower
		wheat carrots potatoes beetroots melon_stem pumpkin_stem attached_melon_stem attached_pumpkin_stem torchflower_crop pitcher_crop
		small_amethyst_bud medium_amethyst_bud large_amethyst_bud amethyst_cluster pointed_dripstone
		sculk sculk_vein piston_head moving_piston big_dripleaf big_dripleaf_stem small_dripleaf hanging_moss pale_hanging_moss resin_clump
		frogspawn turtle_egg sniffer_egg`) {
		naturalExact[n] = true
	}
}

var flowers = strings.Fields("dandelion poppy blue_orchid allium azure_bluet tulip oxeye_daisy cornflower lily_of_the_valley")

// Natural reports whether a block commonly appears or disappears by itself:
// liquids, plants, leaves, snow. Changes among these are not building.
func Natural(name string) bool {
	if IsAir(name) {
		return true
	}
	n := short(name)
	if i := strings.IndexByte(n, ':'); i >= 0 {
		n = n[i+1:]
	}
	if naturalExact[n] || strings.HasSuffix(n, "_leaves") || strings.HasSuffix(n, "_sapling") && !strings.HasPrefix(n, "potted_") {
		return true
	}
	for _, f := range flowers {
		if n == f || f == "tulip" && strings.HasSuffix(n, "_tulip") && !strings.HasPrefix(n, "potted_") {
			return true
		}
	}
	return false
}

var soil = map[string]bool{
	"minecraft:dirt": true, "minecraft:grass_block": true, "minecraft:podzol": true, "minecraft:mycelium": true,
	"minecraft:dirt_path": true, "minecraft:farmland": true, "minecraft:rooted_dirt": true, "minecraft:coarse_dirt": true,
}

func base(name string) string {
	n := name
	for _, p := range []string{"exposed_", "weathered_", "oxidized_"} { // copper ages on its own
		if i := strings.Index(n, p); i >= 0 {
			n = n[:i] + n[i+len(p):]
			break
		}
	}
	if n == "minecraft:copper" { // exposed_copper is an aged copper_block
		n = "minecraft:copper_block"
	}
	return n
}

// Falls reports whether a block drops when nothing is under it. Anvils do too,
// but they only get into the air when somebody puts them there.
func Falls(name string) bool {
	switch name {
	case "minecraft:sand", "minecraft:red_sand", "minecraft:gravel", "minecraft:suspicious_sand", "minecraft:suspicious_gravel":
		return true
	}
	return strings.HasSuffix(name, "_concrete_powder")
}

// hardened reports whether a liquid turned to stone where lava and water met.
// Water itself only ever turns into stone, so cobblestone in it was put there.
func hardened(old, new string) bool {
	switch old {
	case "minecraft:lava":
		return new == "minecraft:stone" || new == "minecraft:cobblestone" || new == "minecraft:obsidian"
	case "minecraft:water":
		return new == "minecraft:stone"
	}
	return false
}

// Kind of difference between two blocks.
type Kind int

const (
	Same Kind = iota
	Placed
	Removed
	Replaced
)

// Compare classifies a block change from the point of view of a builder.
func Compare(old, new string) Kind {
	if old == new {
		return Same
	}
	a, b := Natural(old), Natural(new)
	switch {
	case hardened(old, new):
		return Same
	case a && b:
		return Same
	case a:
		return Placed
	case b:
		return Removed
	case soil[old] && soil[new], base(old) == base(new):
		return Same
	}
	return Replaced
}
