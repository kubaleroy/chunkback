package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
)

// writeRegion makes a region file with one chunk, 0 0, full of a block.
func putRegion(t *testing.T, dir string, version int, block string) {
	t.Helper()
	b, err := nbt.Encode(nbt.Compound{"DataVersion": int32(version), "xPos": int32(0), "zPos": int32(0), "Status": "minecraft:full",
		"sections": list(nbt.Compound{"Y": int8(4), "block_states": nbt.Compound{"palette": list(nbt.Compound{"Name": block})}})})
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "region"), 0o755)
	if err := anvil.Write(filepath.Join(dir, "region", "r.0.0.mca"), &[anvil.Slots]*anvil.Entry{0: {Raw: b, Time: 1}}); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestUpdatedLayout(t *testing.T) {
	e := testWorld(t, 4671)
	w := e.Opt.World
	putRegion(t, w, 4671, "minecraft:stone")
	putRegion(t, w+"_nether/DIM-1", 4671, "minecraft:netherrack")
	old := shot(t, e)

	// What the update does, except that the old nether is still lying around.
	os.RemoveAll(filepath.Join(w, "region"))
	levelDat(t, w, 5141)
	putRegion(t, w+"/dimensions/minecraft/overworld", 5141, "minecraft:stone")
	putRegion(t, w+"/dimensions/minecraft/the_nether", 5141, "minecraft:gold_block")
	up := shot(t, e)
	if up.NewChunk != 0 || up.Changed != 2 || up.Placed != 4096 || len(up.Problems) > 0 {
		t.Errorf("%+v", *up)
	}
	if sites, err := e.Compare(old, up); err != nil || len(sites) != 1 || sites[0].Dim != "minecraft:the_nether" {
		t.Errorf("%+v %v", sites, err)
	}

	restore := func() {
		t.Helper()
		if _, err := e.RestoreArea(old, Area{Dim: "nether"}); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(w + "/dimensions/minecraft/the_nether/region/r.0.0.mca")
	restore() // with the old folder still there
	if !exists(w + "/dimensions/minecraft/the_nether/region/r.0.0.mca") {
		t.Error("the leftover nether was taken for the real one")
	}
	os.RemoveAll(w + "/dimensions/minecraft/the_nether")
	os.Chown(w+"/dimensions/minecraft", 1234, 1234)
	os.RemoveAll(w + "_nether")
	restore()
	if st, _ := os.Stat(w + "/dimensions/minecraft/the_nether/region"); os.Geteuid() == 0 && !strings.Contains(fmt.Sprintf("%+v", st.Sys()), "Uid:1234") {
		t.Errorf("the new folder belongs to somebody else: %+v", st.Sys())
	}
	if !exists(w+"/dimensions/minecraft/the_nether/region/r.0.0.mca") || exists(w+"_nether") || exists(w+"/DIM-1") {
		t.Error("the nether was restored to where the game does not look")
	}

	os.RemoveAll(w + "_nether")
	if _, _, err := e.RestoreWorld(old, false); err != nil {
		t.Fatal(err)
	}
	if !exists(w+"/region/r.0.0.mca") || !exists(w+"_nether/DIM-1/region/r.0.0.mca") || exists(w+"/dimensions") {
		t.Error("the old world is not back as it was")
	}
	for _, err := range []error{
		func() error { _, _, err := e.RestoreWorld(up, false); return err }(),
		func() error { _, err := e.RestoreArea(up, Area{Dim: "nether"}); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "newer than this world") {
			t.Error("newer into older: ", err)
		}
	}
}

func TestFullKey(t *testing.T) {
	old := nbt.Compound{"Name": "minecraft:deepslate", "Properties": nbt.Compound{"axis": "y"}}
	if fullKey(old) != fullKey("minecraft:deepslate") {
		t.Error("the default was not filled in")
	}
	if fullKey(old) == fullKey(nbt.Compound{"id": "minecraft:deepslate", "properties": nbt.Compound{"axis": "x"}}) {
		t.Error("different states look the same")
	}
	if !isWaterlogged("minecraft:tube_coral") || isWaterlogged("minecraft:oak_fence") {
		t.Error("coral is under water unless it says otherwise, a fence is not")
	}
}
