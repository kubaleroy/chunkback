package engine

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/rcon"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/world"
)

const (
	annID  = "00000000-0000-3000-8000-00000000000a"
	bobID  = "00000000-0000-3000-8000-00000000000b"
	bob2ID = "00000000-0000-4000-8000-00000000000c"
)

func writeDat(t *testing.T, path string, c nbt.Compound) {
	t.Helper()
	b, err := nbt.Encode(c)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func levelDat(t *testing.T, dir string, version int) {
	t.Helper()
	writeDat(t, filepath.Join(dir, "level.dat"), nbt.Compound{"Data": nbt.Compound{
		"LevelName": "w", "DataVersion": int32(version), "Version": nbt.Compound{"Name": "v", "Id": int32(version)}}})
}

func list(items ...any) nbt.List {
	l := nbt.List{Type: nbt.TagCompound}
	l.Items = append(l.Items, items...)
	return l
}

func playerNBT(version int, health float32, items ...any) nbt.Compound {
	return nbt.Compound{"DataVersion": int32(version), "Health": health, "XpLevel": int32(len(items)), "Dimension": "minecraft:overworld",
		"Pos": nbt.List{Type: nbt.TagDouble, Items: []any{1.0, 2.0, 3.0}}, "Inventory": list(items...)}
}

func testWorld(t *testing.T, version int) *Engine {
	t.Helper()
	dir := t.TempDir()
	levelDat(t, filepath.Join(dir, "world"), version)
	repo := filepath.Join(dir, "repo")
	if err := store.Init(repo); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return New(st, Options{World: filepath.Join(dir, "world"), Logf: t.Logf})
}

func shot(t *testing.T, e *Engine) *Snapshot {
	t.Helper()
	s, err := e.Snapshot(SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFindPlayer(t *testing.T) {
	e := testWorld(t, 3465)
	data := filepath.Join(e.Opt.World, "playerdata")
	stone := nbt.Compound{"Slot": int8(0), "id": "minecraft:stone", "Count": int8(1)}
	for _, id := range []string{annID, bobID, bob2ID} {
		writeDat(t, filepath.Join(data, id+".dat"), playerNBT(3465, 20, stone))
	}
	cache := filepath.Join(filepath.Dir(e.Opt.World), "usercache.json")
	os.WriteFile(cache, []byte(`[{"name":"Ann","uuid":"`+annID+`"},{"name":"Bob","uuid":"`+bobID+`"},{"name":"bob","uuid":"`+bob2ID+`"}]`), 0o644)
	s := shot(t, e)
	if p, _, err := e.FindPlayer(s, "ann"); err != nil || p.UUID != annID {
		t.Error(p, err)
	}
	if p, _, err := e.FindPlayer(s, strings.ToUpper(bob2ID)); err != nil || p.UUID != bob2ID {
		t.Error(p, err)
	}
	if _, _, err := e.FindPlayer(s, "Bob"); err == nil || !strings.Contains(err.Error(), bobID) || !strings.Contains(err.Error(), bob2ID) {
		t.Error("two players of that name: ", err)
	}
	for _, who := range []string{"", "Carol"} {
		if _, err := e.RestorePlayer(s, who, true); err == nil {
			t.Errorf("found %q", who)
		}
	}
	// The server forgets names after a while.
	os.WriteFile(cache, []byte(`[]`), 0o644)
	if p, _, err := e.FindPlayer(shot(t, e), "Ann"); err != nil || p.UUID != annID {
		t.Error("name forgotten: ", err)
	}
}

func TestRestorePlayerFiles(t *testing.T) {
	e := testWorld(t, 5141)
	os.MkdirAll(filepath.Join(e.Opt.World, "dimensions/minecraft/overworld"), 0o755)
	data := filepath.Join(e.Opt.World, "players/data")
	file := filepath.Join(data, annID+".dat")
	stone := nbt.Compound{"Slot": int8(0), "id": "minecraft:stone", "count": int32(1)}
	writeDat(t, file, playerNBT(5141, 20, stone))
	s := shot(t, e)
	read := func() nbt.Compound {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		c, err := world.ParseDat(b)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	writeDat(t, file, playerNBT(5141, 7))
	os.Chmod(file, 0o600)
	if _, err := e.RestorePlayer(s, annID, false); err != nil {
		t.Fatal(err)
	}
	if c := read(); len(c.Items("Inventory")) != 1 || c.Int("XpLevel") != 1 || c["Health"] != float32(7) {
		t.Error(c)
	}
	if st, _ := os.Stat(file); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Error("permissions changed to ", st.Mode())
	}

	writeDat(t, file, playerNBT(5141, 0))
	if _, err := e.RestorePlayer(s, annID, false); err == nil || !strings.Contains(err.Error(), "dead") {
		t.Error("dead player: ", err)
	}
	writeDat(t, file, playerNBT(5000, 20))
	if _, err := e.RestorePlayer(s, annID, false); err == nil || !strings.Contains(err.Error(), "version") {
		t.Error("other version: ", err)
	}
	os.WriteFile(file, []byte("rubbish"), 0o644)
	if _, err := e.RestorePlayer(s, annID, false); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Error("damaged: ", err)
	}

	os.RemoveAll(filepath.Join(e.Opt.World, "players"))
	if _, err := e.RestorePlayer(s, annID, false); err == nil {
		t.Error("no file")
	}
	if _, err := e.RestorePlayer(s, annID, true); err != nil {
		t.Fatal(err)
	}
	if c := read(); len(c.Items("Inventory")) != 1 {
		t.Error(c)
	}
	m, _ := filepath.Glob(filepath.Join(data, "*"))
	if len(m) != 1 {
		t.Error("files left behind: ", m)
	}
}

func TestRestorePlayerMount(t *testing.T) {
	e := testWorld(t, 5141)
	file := filepath.Join(e.Opt.World, "playerdata", annID+".dat")
	on := func(id int32) nbt.Compound {
		c := playerNBT(5141, 20)
		if id != 0 {
			c["RootVehicle"] = nbt.Compound{"Entity": nbt.Compound{"id": "minecraft:donkey", "UUID": []int32{0, 0, 0, id}}}
		}
		return c
	}
	for _, x := range []struct {
		was, is int32
		notes   string
	}{{0, 0, ""}, {1, 1, ""}, {1, 0, "two of them"}, {0, 1, "gone now"}, {1, 2, "gone now"}} {
		writeDat(t, file, on(x.was))
		s := shot(t, e)
		writeDat(t, file, on(x.is))
		r, err := e.RestorePlayer(s, annID, true)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Join(r.Notes, " "); !strings.Contains(n, x.notes) || x.notes == "" && len(r.Notes) != 1 {
			t.Errorf("%+v: %s", x, n)
		}
	}
}

func TestOldItems(t *testing.T) {
	ench := func(id string, l int) nbt.Compound { return nbt.Compound{"id": id, "lvl": int16(l)} }
	i, ok := item(nbt.Compound{"Slot": int8(3), "id": "minecraft:diamond_sword", "Count": int8(1), "tag": nbt.Compound{
		"display": nbt.Compound{"Name": `{"text":"Big ","extra":[{"text":"\"One\"","color":"red"}]}`}, "Enchantments": list(ench("minecraft:sharpness", 5), ench("minecraft:looting", 2))}})
	if want := (Item{Slot: "3", ID: "minecraft:diamond_sword", Count: 1, Name: `Big "One"`, Enchants: []string{"looting 2", "sharpness 5"}}); !ok || !reflect.DeepEqual(i, want) {
		t.Errorf("%+v", i)
	}
	i, ok = item(nbt.Compound{"Slot": int8(4), "id": "minecraft:shulker_box", "Count": int8(1), "tag": nbt.Compound{
		"BlockEntityTag": nbt.Compound{"Items": list(nbt.Compound{"Slot": int8(9), "id": "minecraft:dirt", "Count": int8(12)})}}})
	if !ok || len(i.Contents) != 1 || i.Contents[0].Slot != "9" || i.Contents[0].Count != 12 {
		t.Errorf("%+v", i)
	}
	for _, x := range []any{nil, "x", nbt.Compound{}, nbt.Compound{"id": int16(5), "Damage": int16(1)},
		nbt.Compound{"id": "a", "tag": "b", "components": list()}, nbt.Compound{"id": "a", "tag": nbt.Compound{"display": "x", "Enchantments": "y", "Items": list(nbt.Compound{})}}} {
		item(x)
	}
	for in, want := range map[string]string{`"Bob"`: "Bob", `Bob`: "Bob", `{`: "{", `[1]`: "[1]", ``: "", `["a",{"text":"b"}]`: "ab", `{"translate":"item.x"}`: "item.x"} {
		if got := plainText(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

// console answers RCON commands from a table.
func console(t *testing.T, answers map[string]string) *rcon.Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		for {
			var n [4]byte
			if _, err := io.ReadFull(c, n[:]); err != nil {
				return
			}
			b := make([]byte, binary.LittleEndian.Uint32(n[:]))
			io.ReadFull(c, b)
			out := answers[string(b[8:len(b)-2])]
			r := binary.LittleEndian.AppendUint32(nil, uint32(10+len(out)))
			r = append(append(r, b[:4]...), 2, 0, 0, 0)
			c.Write(append(append(r, out...), 0, 0))
		}
	}()
	c, err := rcon.Dial(l.Addr().String(), "x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestIsOnline(t *testing.T) {
	vanilla := "There are 1 of a max of 20 players online: Ann (" + annID + ")"
	for _, x := range []struct {
		name    string
		answers map[string]string
		on, bad bool
	}{
		{"there", map[string]string{"list uuids": vanilla}, true, false},
		{"somebody else", map[string]string{"list uuids": strings.Replace(vanilla, annID, bobID, 1)}, false, false},
		{"empty", map[string]string{"list uuids": "There are 0 of a max of 20 players online: "}, false, false},
		{"plugin", map[string]string{"list uuids": "There are 1 out of maximum 20 players online.\ndefault: Ann", "minecraft:list uuids": vanilla}, true, false},
		{"plugin only", map[string]string{"list uuids": "There are 1 out of maximum 20 players online.\ndefault: Ann", "minecraft:list uuids": "Unknown command"}, false, true},
		{"silence", nil, false, true},
	} {
		on, err := isOnline(console(t, x.answers), annID)
		if on != x.on || (err != nil) != x.bad {
			t.Error(x.name, on, err)
		}
	}
}
