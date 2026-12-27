//go:build server

// These tests run against a real Minecraft server:
//
//	go test -tags server ./internal/engine -run Server -server-jar server.jar -java /path/to/java
package engine

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/rcon"
	"github.com/kubaleroy/chunkback/internal/store"
)

var (
	serverJar = flag.String("server-jar", "", "vanilla server jar")
	javaBin   = flag.String("java", "java", "java to run it with")
	srvFiles  = flag.String("server-files", "", "folder copied into the server's folder first, with mods, libraries or a cache")
	portBase  = flag.Int("port", 25800, "first of two free ports")
)

type server struct {
	t   *testing.T
	dir string
	cmd *exec.Cmd
	in  io.WriteCloser
	c   *rcon.Client

	jar, java string
}

func (s *server) start(args ...string) {
	s.t.Helper()
	cmd := exec.Command(s.java, append([]string{"-Xmx1500M", "-jar", s.jar, "nogui"}, args...)...)
	cmd.Dir = s.dir
	log, _ := os.OpenFile(filepath.Join(s.dir, "out.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	cmd.Stdout, cmd.Stderr = log, log
	s.in, _ = cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.cmd = cmd
	for i := 0; ; i++ {
		c, err := rcon.Dial(fmt.Sprintf("127.0.0.1:%d", *portBase+1), "test")
		if err == nil {
			s.c = c
			return
		}
		if i > 900 {
			s.t.Fatal("the server did not start: ", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s *server) stop() {
	if s.cmd == nil {
		return
	}
	s.c.Close()
	io.WriteString(s.in, "stop\n")
	s.cmd.Wait()
	s.cmd = nil
}

func (s *server) run(cmds ...string) string {
	s.t.Helper()
	out := ""
	for _, c := range cmds {
		o, err := s.c.Run(c)
		if err != nil {
			s.t.Fatalf("%s: %v", c, err)
		}
		if unknownCommand(o) {
			s.t.Fatalf("%s: %s", c, o)
		}
		out = o
	}
	return out
}

func (s *server) want(cmd, part string) {
	s.t.Helper()
	if o := s.run(cmd); !strings.Contains(o, part) {
		s.t.Errorf("%s\n got %q\nwant %q", cmd, o, part)
	}
}

func setup(t *testing.T, props ...string) (*server, *Engine) {
	if *serverJar == "" {
		t.Skip("no -server-jar")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "eula.txt"), []byte("eula=true"), 0o644)
	os.WriteFile(filepath.Join(dir, "server.properties"), fmt.Appendf(nil,
		"online-mode=false\nenable-rcon=true\nrcon.password=test\nrcon.port=%d\nserver-port=%d\nlevel-seed=42\nwhite-list=false\nview-distance=5\npause-when-empty-seconds=0\nspawn-monsters=false\n%s\n", *portBase+1, *portBase, strings.Join(props, "\n")), 0o644)
	if *srvFiles != "" {
		if err := os.CopyFS(dir, os.DirFS(*srvFiles)); err != nil {
			t.Fatal(err)
		}
	}
	s := &server{t: t, dir: dir, jar: *serverJar, java: *javaBin}
	s.start()
	t.Cleanup(s.stop)
	s.run("save-all flush") // a new Paper world has no level.dat before its first save
	repo := filepath.Join(dir, "repo")
	if err := store.Init(repo); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	e := New(st, Options{World: filepath.Join(dir, "world"), RCON: fmt.Sprintf("127.0.0.1:%d", *portBase+1), RCONPassword: "test", Logf: t.Logf})
	return s, e
}

func snap(t *testing.T, e *Engine) *Snapshot {
	t.Helper()
	s, err := e.Snapshot(SnapshotOptions{Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Problems) > 0 {
		t.Fatal(s.Problems)
	}
	return s
}

// exact counts every block whose state or contents differ between snapshots.
func exact(t *testing.T, e *Engine, a, b *Snapshot, ar Area) (n int, sample []string) {
	t.Helper()
	ar.normalise()
	ta, _ := e.TreeOf(a)
	tb, _ := e.TreeOf(b)
	for cx := ar.X1 >> 4; cx <= ar.X2>>4; cx++ {
		for cz := ar.Z1 >> 4; cz <= ar.Z2>>4; cz++ {
			sa, _ := e.regionSlots(ta, ar.Dim, "region", cx>>5, cz>>5)
			sb, _ := e.regionSlots(tb, ar.Dim, "region", cx>>5, cz>>5)
			i := anvil.Slot(cx, cz)
			ca, err := e.chunk(sa.Chunk[i])
			if err != nil {
				t.Fatal(err)
			}
			cb, err := e.chunk(sb.Chunk[i])
			if err != nil {
				t.Fatal(err)
			}
			cs, _, _, _ := cells(cb, ca, ar)
			n += len(cs)
			for _, c := range cs {
				if len(sample) < 12 {
					have := "?"
					if s := cb.Section(c.pos[1] >> 4); s != nil {
						have = stateKey(s.At(c.pos[1]&15<<8 | c.pos[2]&15<<4 | c.pos[0]&15).Raw)
					}
					sample = append(sample, fmt.Sprintf("%v want %s have %s", c.pos, stateKey(c.raw), have))
				}
			}
		}
	}
	return
}

func build(s *server) {
	s.run(
		"forceload add 0 0 95 95", "gamerule random_tick_speed 0",
		"fill 16 150 16 48 150 48 stone_bricks",
		"fill 20 151 20 40 156 40 oak_planks hollow",
		"setblock 22 151 22 chest[facing=west]{Items:[{Slot:0b,id:\"minecraft:diamond\",count:5},{Slot:3b,id:\"minecraft:diamond_sword\",count:1,components:{\"minecraft:enchantments\":{\"minecraft:sharpness\":5}}}]}",
		"setblock 23 151 22 oak_sign{front_text:{messages:[\"Hello\",\"World\",\"\",\"\"]}}",
		"fill 24 151 24 30 151 30 water",
		"setblock 26 151 26 oak_fence[waterlogged=true]", "setblock 27 151 26 oak_stairs[facing=east,half=top]",
		"setblock 32 151 32 oak_door[half=lower]", "setblock 32 152 32 oak_door[half=upper]",
		"setblock 33 151 33 red_bed[part=foot,facing=south]", "setblock 33 151 34 red_bed[part=head,facing=south]",
		"setblock 34 152 34 stone", "setblock 34 153 34 torch", "setblock 35 152 34 wall_torch[facing=east]",
		"setblock 36 151 36 redstone_block", "setblock 37 151 36 redstone_lamp[lit=true]", "setblock 38 151 36 repeater[facing=west,delay=3]",
		"summon item_frame 21 153 30 {Facing:5b,Item:{id:\"minecraft:clock\",count:1}}",
		"summon armor_stand 30 151 38 {CustomName:\"Bob\"}",
		"place structure village_plains 64 ~ 64",
	)
	time.Sleep(2 * time.Second)
}

func (s *server) checkBuild() {
	s.t.Helper()
	s.want("data get block 22 151 22 Items[1].components", "sharpness")
	s.want("data get block 23 151 22 front_text.messages[1]", "World")
	s.want("execute if block 26 151 26 oak_fence[waterlogged=true]", "passed")
	s.want("execute if block 32 152 32 oak_door[half=upper]", "passed")
	s.want("execute if block 33 151 34 red_bed[part=head]", "passed")
	s.want("execute if block 34 153 34 torch", "passed")
	s.want("execute if entity @e[type=item_frame,x=20,y=152,z=29,dx=3,dy=3,dz=3]", "ount: 1")
	s.want("execute if entity @e[type=armor_stand,name=Bob]", "ount: 1")
}

var home = Area{Dim: "overworld", X1: 0, Z1: 0, X2: 95, Z2: 95}

func grief(s *server) {
	s.run("fill 18 151 18 44 157 44 air", "fill 18 151 18 30 155 30 lava", "fill 31 151 18 44 153 44 water",
		"kill @e[type=item_frame]", "kill @e[type=armor_stand]", "kill @e[type=item]",
		"fill 50 60 50 80 90 80 tnt replace grass_block", "fill 50 60 50 80 90 80 air replace oak_planks", "fill 50 60 50 80 90 80 gold_block replace cobblestone")
	time.Sleep(3 * time.Second)
}

func TestServerLive(t *testing.T) {
	s, e := setup(t)
	build(s)
	good := snap(t, e)
	s.checkBuild()
	grief(s)
	s.run("save-all flush")
	bad := snap(t, e)
	if n, _ := exact(t, e, good, bad, home); n < 3000 {
		t.Fatalf("griefing only changed %d blocks", n)
	}
	sites, err := e.Compare(good, bad)
	if err != nil || len(sites) == 0 {
		t.Fatal("changes not reported", err)
	}
	res, err := e.Restore(good, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", *res)
	if !res.Live || res.Differ > 0 || len(res.Notes) > 0 {
		t.Errorf("result: %+v", *res)
	}
	s.checkBuild()
	n, sample := exact(t, e, good, snap(t, e), home)
	t.Logf("%d blocks differ in some detail: %s", n, strings.Join(sample, "\n"))
	if n > 40 {
		t.Errorf("%d blocks differ", n)
	}
	if m, _ := filepath.Glob(filepath.Join(e.Opt.World, "generated", "*")); len(m) > 0 {
		t.Error("left files behind: ", m)
	}
	s.want("tick query", "running normally")
	s.want("forceload query 0 0", "is marked")
	// Undo brings the griefed state back.
	pre, _ := e.Find(res.Before)
	if _, err := e.Restore(pre, Area{Dim: "overworld", X1: 50, Z1: 50, X2: 80, Z2: 80, Y1: 60, Y2: 90}); err != nil {
		t.Fatal(err)
	}
	if n, sample := exact(t, e, pre, snap(t, e), Area{Dim: "overworld", X1: 50, Z1: 50, X2: 80, Z2: 80, Y1: 60, Y2: 90}); n > 10 {
		t.Errorf("undo left %d differences: %v", n, sample)
	}
	if _, err := e.Restore(good, Area{Dim: "nether", X1: 0, Z1: 0, X2: 5, Z2: 5}); err != nil {
		t.Log("nether, never visited: ", err)
	}
}

func TestServerStopped(t *testing.T) {
	s, e := setup(t)
	build(s)
	good := snap(t, e)
	grief(s)
	if _, err := e.RestoreArea(good, home); err == nil {
		t.Fatal("region files were rewritten under a running server")
	}
	s.stop()
	res, err := e.Restore(good, home)
	if err != nil {
		t.Fatal(err)
	}
	if res.Live || res.Chunks != 36 {
		t.Errorf("result: %+v", *res)
	}
	if n, sample := exact(t, e, good, snap(t, e), home); n != 0 {
		t.Errorf("%d blocks differ on disk: %v", n, sample)
	}

	// Break a chunk and a whole region header, as a crash or a bad disk would.
	m, _ := filepath.Glob(filepath.Join(e.Opt.World, "dimensions/minecraft/overworld/region/r.0.0.mca"))
	if m == nil {
		m, _ = filepath.Glob(filepath.Join(e.Opt.World, "region/r.0.0.mca"))
	}
	f, err := os.OpenFile(m[0], os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := anvil.Open(m[0])
	off := int64(r.Head.Loc(anvil.Slot(1, 1))>>8) * 4096
	r.Close()
	f.WriteAt(make([]byte, 600), off+100)
	f.Close()
	now := time.Now().Add(2 * time.Second)
	os.Chtimes(m[0], now, now)
	hurt, err := e.Snapshot(SnapshotOptions{Full: true})
	if err != nil || len(hurt.Problems) != 1 {
		t.Fatalf("damage not reported once: %v %v", hurt.Problems, err)
	}
	if n, _ := exact(t, e, good, hurt, home); n != 0 {
		t.Error("the damaged chunk replaced the good one in the snapshot")
	}
	_, res, err = e.Repair(false)
	if err != nil || res == nil || res.Chunks != 1 {
		t.Fatalf("repair: %+v %v", res, err)
	}
	if h, err := e.Snapshot(SnapshotOptions{Full: true}); err != nil || len(h.Problems) != 0 {
		t.Fatalf("still damaged after repair: %v %v", h.Problems, err)
	}
	s.start()
	s.run("forceload add 0 0 95 95")
	time.Sleep(3 * time.Second)
	s.checkBuild()

	// The whole world, into a folder and in place.
	s.run("fill 16 150 16 48 160 48 air")
	s.stop()
	out := filepath.Join(s.dir, "exported")
	if err := e.Export(good, out); err != nil {
		t.Fatal(err)
	}
	if _, aside, err := e.RestoreWorld(good, false); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(filepath.Join(aside, "level.dat")); err != nil {
		t.Error("the old world is gone")
	}
	s.start()
	time.Sleep(3 * time.Second)
	s.checkBuild()
	log, _ := os.ReadFile(filepath.Join(s.dir, "out.log"))
	for _, l := range strings.Split(string(log), "\n") {
		if strings.Contains(l, "ERROR") || strings.Contains(l, "Exception") {
			t.Log(l)
		}
	}
}

// The awkward cases, on a server that has gone to sleep because nobody is on it.
func TestServerEdges(t *testing.T) {
	s, e := setup(t, "pause-when-empty-seconds=1", "enable-command-block=true")
	s.run("forceload add 160 160 191 191", "forceload add -32 -32 -1 -1",
		"execute in the_nether run forceload add 0 0 15 15", "execute in the_end run forceload add 0 0 15 15")
	time.Sleep(3 * time.Second)
	s.run("fill 160 -64 160 191 -58 191 stone", "fill 160 -57 160 191 -50 191 air",
		// The area below ends between the halves of these, at x 175.
		"setblock 175 -57 165 red_bed[part=foot,facing=east]", "setblock 176 -57 165 red_bed[part=head,facing=east]",
		"setblock 175 -57 168 chest[type=right,facing=north]{Items:[{Slot:0b,id:\"minecraft:diamond\",count:3}]}",
		"setblock 176 -57 168 chest[type=left,facing=north]{Items:[{Slot:0b,id:\"minecraft:emerald\",count:4}]}",
		// And at y -57, between the halves of these.
		"setblock 170 -57 170 oak_door[half=lower]", "setblock 170 -56 170 oak_door[half=upper]",
		"setblock 172 -57 170 sunflower[half=lower]", "setblock 172 -56 170 sunflower[half=upper]",
		"setblock 165 -57 172 chest{LootTable:\"minecraft:chests/simple_dungeon\",LootTableSeed:123L}",
		"setblock 165 -57 174 command_block{Command:\"say hello\",auto:0b}",
		"setblock 165 -57 176 lectern[has_book=true]{Book:{id:\"minecraft:book\",count:1},Page:0}",
		"setblock 165 -57 178 white_bed[part=foot,facing=east]", "setblock 166 -57 178 white_bed[part=head,facing=east]",
		"setblock 168 -57 178 decorated_pot{sherds:[\"minecraft:brick\",\"minecraft:arms_up_pottery_sherd\",\"minecraft:brick\",\"minecraft:brick\"]}",
		"setblock 168 -57 180 oak_slab[type=bottom,waterlogged=true]", "setblock 168 -57 182 glowstone",
		// Dry blocks beside water, in one chunk and across a border.
		"setblock 175 -59 185 oak_stairs[waterlogged=false]", "setblock 176 -59 185 water",
		"setblock 170 -59 185 chest{Items:[{Slot:0b,id:\"minecraft:apple\",count:2}]}", "setblock 171 -59 185 water",
		"setblock 180 -59 185 oak_fence", "setblock 180 -58 185 water",
		"fill 160 -57 190 175 -54 190 stone",
		"summon painting 165 -55 189 {facing:2,variant:\"minecraft:wanderer\"}", "summon painting 170 -55 189 {facing:2,variant:\"minecraft:pool\"}",
		"summon item_frame 173 -55 189 {Facing:2b,Item:{id:\"minecraft:clock\",count:1}}",
		"setblock -1 -63 -1 gold_block", "setblock -16 319 -16 gold_block", "setblock -32 100 -32 gold_block",
		"execute in the_nether run fill 0 1 0 15 5 15 gold_block", "execute in the_end run setblock 3 0 3 gold_block",
		"execute in the_nether run setblock 4 255 4 gold_block")
	time.Sleep(2 * time.Second)
	good := snap(t, e)
	paintings := s.run("execute if entity @e[type=painting]")
	poi := func(x *Snapshot) string {
		tr, _ := e.TreeOf(x)
		sl, _ := e.regionSlots(tr, "minecraft:overworld", "poi", 0, 0)
		if sl == nil || sl.Chunk[anvil.Slot(10, 11)].IsZero() {
			return ""
		}
		b, _ := e.Store.Get(sl.Chunk[anvil.Slot(10, 11)])
		return fmt.Sprint(strings.Count(string(b), "minecraft:home"), strings.Count(string(b), "minecraft:librarian"))
	}
	if poi(good) != "1 1" {
		t.Errorf("points of interest before: %q", poi(good))
	}
	s.run("fill 160 -59 184 175 -59 186 tnt", "setblock 180 -59 185 tnt", "fill 160 -57 160 191 -50 191 water", "kill @e[type=painting]", "kill @e[type=item_frame]", "kill @e[type=item]",
		"fill -32 -64 -32 -1 -60 -1 air", "setblock -16 319 -16 air", "setblock -32 100 -32 air",
		"execute in the_nether run fill 0 1 0 15 5 15 lava", "execute in the_nether run setblock 4 255 4 air", "execute in the_end run setblock 3 0 3 air",
		"forceload remove all", "execute in the_nether run forceload remove all", "execute in the_end run forceload remove all")
	rule := "gamerule sendCommandFeedback false"
	if o, _ := s.c.Run(rule); unknownCommand(o) {
		rule = "gamerule send_command_feedback false"
		s.run(rule)
	}
	restore := func(a Area) *Result {
		t.Helper()
		r, err := e.Restore(good, a)
		if err != nil {
			t.Fatalf("%+v: %v", a, err)
		}
		if !r.Live || r.Differ > 0 {
			t.Errorf("%+v: %+v", a, *r)
		}
		return r
	}
	same := func(a Area) {
		t.Helper()
		if n, sample := exact(t, e, good, snap(t, e), a); n != 0 {
			t.Errorf("%+v: %d blocks differ: %v", a, n, sample)
		}
	}
	// Half of everything, then the other half. Nothing may drop or duplicate.
	half := Area{X1: 160, Z1: 160, X2: 175, Z2: 191, Y1: -64, Y2: -57}
	restore(half)
	if n, sample := exact(t, e, good, snap(t, e), half); n > 0 {
		t.Error("half: ", sample)
	}
	restore(Area{X1: 160, Z1: 160, X2: 191, Z2: 191})
	all := Area{X1: 160, Z1: 160, X2: 191, Z2: 191}
	s.run("forceload add 160 160 191 191")
	time.Sleep(2 * time.Second)
	s.want("data get block 175 -57 168 Items[0]", "diamond")
	s.want("data get block 176 -57 168 Items[0]", "emerald")
	s.want("execute if block 176 -57 165 red_bed[part=head]", "passed")
	s.want("data get block 165 -57 172 LootTable", "simple_dungeon")
	s.want("data get block 165 -57 174 Command", "say hello")
	s.want("data get block 165 -57 176 Book", "book")
	if o := s.run("execute if entity @e[type=item]"); !strings.Contains(o, "failed") {
		t.Error("items on the floor: ", o)
	}
	if o := s.run("execute if entity @e[type=painting]"); o != paintings {
		t.Errorf("paintings: %s, before %s", o, paintings)
	}
	s.want("data get entity @e[type=item_frame,limit=1] Item.id", "clock")
	after := snap(t, e)
	if p := poi(after); p != "1 1" {
		t.Errorf("points of interest afterwards: %q", p)
	}
	n, sample := exact(t, e, good, after, all)
	if n > 0 {
		t.Errorf("%d blocks differ: %v", n, sample)
	}
	s.run("forceload remove all")

	// Negative coordinates, the lowest and highest blocks, other dimensions, chunks nobody has loaded.
	for _, a := range []Area{{X1: -32, Z1: -32, X2: -1, Z2: -1}, {Dim: "nether", X2: 15, Z2: 15}, {Dim: "end", X2: 15, Z2: 15}} {
		restore(a)
		same(a)
		s.want("execute in "+strings.TrimPrefix(withDim(a), "minecraft:")+" run forceload query", "No force")
	}
	// Quickly one after the other: the server remembers structures by name.
	for i, b := range []string{"tnt", "dirt", "glass"} {
		at := Area{X1: 160 + i, Z1: 160, X2: 160 + i, Z2: 160, Y1: -60, Y2: -60}
		s.run("forceload add 160 160", fmt.Sprintf("setblock %d -60 160 %s", at.X1, b), "forceload remove all")
		restore(at)
		same(at)
	}
	// Two at once, and a scheduled snapshot.
	s.run("forceload add 160 160 191 191", "fill 160 -60 160 191 -60 191 tnt", "forceload remove all")
	errs := make(chan error, 3)
	go func() { _, err := e.Restore(good, Area{X1: 160, Z1: 160, X2: 175, Z2: 191}); errs <- err }()
	go func() { _, err := e.Restore(good, Area{X1: 176, Z1: 160, X2: 191, Z2: 191}); errs <- err }()
	go func() { _, err := e.Snapshot(SnapshotOptions{Reason: "schedule"}); errs <- err }()
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if n, sample := exact(t, e, good, snap(t, e), all); n > 0 {
		t.Errorf("two at once: %d blocks differ: %v", n, sample)
	}
	s.want("tick query", "running normally")
	if m, _ := filepath.Glob(filepath.Join(e.Opt.World, "generated", "*")); len(m) > 0 {
		t.Error("left files behind: ", m)
	}
	s.decorations(e)
	// Outside the world border.
	s.run("worldborder set 16", "forceload add 160 160", "setblock 161 -60 161 tnt", "forceload remove all")
	restore(Area{X1: 160, Z1: 160, X2: 165, Z2: 165})
	same(Area{X1: 160, Z1: 160, X2: 163, Z2: 163})
}

func withDim(a Area) string {
	a.normalise()
	return a.Dim
}

// Decorations that are still there, but not as they were.
func (s *server) decorations(e *Engine) {
	t := s.t
	t.Helper()
	long := strings.Repeat("x", 900)
	s.run("forceload add 160 160 207 191", "fill 160 -40 160 175 -40 175 stone",
		"summon item_frame 161 -39 161 {Facing:1b,Tags:[\"stolen\"],Item:{id:\"minecraft:diamond\",count:1,components:{\"minecraft:custom_data\":{a:\""+long+"\"}}}}",
		"data modify entity @e[tag=stolen,limit=1] Item.components.minecraft:custom_data.b set value \""+long+"\"",
		"summon item_frame 163 -39 161 {Facing:1b,Tags:[\"empty\"]}",
		"summon item_frame 165 -39 161 {Facing:1b,Tags:[\"same\"],Item:{id:\"minecraft:clock\",count:1}}",
		"summon armor_stand 161 -39 165 {Tags:[\"robbed\"],equipment:{head:{id:\"minecraft:diamond_helmet\",count:1}}}",
		"summon armor_stand 163 -39 165 {Tags:[\"moved\"],equipment:{head:{id:\"minecraft:gold_block\",count:1}}}",
		"summon armor_stand 165 -39 165 {Tags:[\"away\"],NoGravity:1b}",
		"summon text_display 167 -39 165 {Tags:[\"text\"],text:\"hello\"}",
		"summon item_display 169 -39 165 {Tags:[\"item\"],item:{id:\"minecraft:tnt\",count:1}}")
	time.Sleep(2 * time.Second)
	good := snap(t, e)
	uuid := s.run("data get entity @e[tag=same,limit=1] UUID")
	s.run("data remove entity @e[tag=stolen,limit=1] Item", "data modify entity @e[tag=empty,limit=1] Item set value {id:\"minecraft:dirt\",count:1}",
		"data remove entity @e[tag=robbed,limit=1] equipment", "tp @e[tag=moved] 170 -39 170", "tp @e[tag=away] 193 -39 165",
		"data modify entity @e[tag=text,limit=1] text set value \"bye\"", "data modify entity @e[tag=item,limit=1] item.id set value \"minecraft:dirt\"", "kill @e[type=item]")
	s.run("save-all flush", "forceload remove all")
	time.Sleep(3 * time.Second)
	res, err := e.Restore(good, Area{X1: 160, Z1: 160, X2: 175, Z2: 175, Y1: -40, Y2: -30})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", *res)
	if len(res.Notes) != 1 || !strings.HasPrefix(res.Notes[0], "1 item frames") {
		t.Errorf("the one that is away is not reported: %v", res.Notes)
	}
	s.run("forceload add 160 160 207 191")
	time.Sleep(2 * time.Second)
	for _, tag := range []string{"stolen", "empty", "same", "robbed", "moved", "away", "text", "item"} {
		s.want("execute if entity @e[tag="+tag+"]", "ount: 1")
	}
	for _, k := range []string{"a", "b"} {
		s.want("data get entity @e[tag=stolen,limit=1] Item.components.minecraft:custom_data."+k, long)
	}
	if o, _ := s.c.Run("data get entity @e[tag=empty,limit=1] Item"); strings.Contains(o, "dirt") {
		t.Error(o)
	}
	s.want("data get entity @e[tag=robbed,limit=1] equipment", "diamond_helmet")
	s.want("execute positioned 163 -39 165 if entity @e[tag=moved,distance=..1]", "ount: 1")
	s.want("data get entity @e[tag=text,limit=1] text", "hello")
	s.want("data get entity @e[tag=item,limit=1] item", "tnt")
	s.want("data get entity @e[tag=same,limit=1] UUID", uuid)
	if o := s.run("execute if entity @e[type=item]"); !strings.Contains(o, "failed") {
		t.Error("items on the floor: ", o)
	}
	s.run("forceload remove all")
}

// The process is killed in the middle of a restore, and the next one cleans up.
func TestServerKilled(t *testing.T) {
	area := Area{X2: 255, Z2: 255, Y1: 100, Y2: 110}
	if dir := os.Getenv("CHUNKBACK_TEST_KILL"); dir != "" { // the process that gets killed
		st, err := store.Open(filepath.Join(dir, "repo"))
		if err != nil {
			t.Fatal(err)
		}
		e := New(st, Options{World: filepath.Join(dir, "world"), RCON: fmt.Sprintf("127.0.0.1:%d", *portBase+1), RCONPassword: "test"})
		good, err := e.Find(os.Getenv("CHUNKBACK_TEST_SNAP"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.Restore(good, area)
		t.Fatal("not killed: ", err)
	}
	s, e := setup(t)
	s.run("forceload add 0 0 255 255", "forceload add 2000 2000")
	time.Sleep(3 * time.Second)
	good := snap(t, e)
	for x := 0; x < 256; x += 64 {
		for z := 0; z < 256; z += 64 {
			s.run(fmt.Sprintf("fill %d 100 %d %d 104 %d water", x, z, x+63, z+63))
		}
	}
	s.run("forceload remove 0 0 255 255", "forceload add 32 32")
	c := exec.Command(os.Args[0], "-test.run", "^TestServerKilled$", "-port", fmt.Sprint(*portBase))
	c.Env = append(os.Environ(), "CHUNKBACK_TEST_KILL="+s.dir, "CHUNKBACK_TEST_SNAP="+good.ID)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if m, _ := filepath.Glob(filepath.Join(e.Opt.World, "generated/chunkback/structure/*-20.nbt")); len(m) > 0 {
			break
		}
		if i > 1200 {
			t.Fatal("the restore did not get going")
		}
		time.Sleep(50 * time.Millisecond)
	}
	c.Process.Kill()
	c.Wait()
	s.want("tick query", "frozen")
	if o := s.run("forceload query"); !strings.Contains(o, "256") && !strings.Contains(o, "257") {
		t.Error("expected chunks to be kept loaded: ", o)
	}
	var logged []string
	e.Opt.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	snap(t, e)
	t.Log(logged)
	if len(logged) != 1 || !strings.Contains(logged[0], "0, 0 to 255, 255") {
		t.Error("not reported")
	}
	s.want("tick query", "running normally")
	s.want("forceload query", "2 force loaded chunks")
	if _, err := os.Stat(filepath.Join(e.Opt.World, "generated")); err == nil {
		t.Error("structure files are still there")
	}
	if _, err := os.Stat(e.journalPath()); err == nil {
		t.Error("the journal is still there")
	}
	if res, err := e.Restore(good, area); err != nil || res.Differ > 0 {
		t.Errorf("again: %+v %v", res, err)
	}
	if _, err := os.Stat(e.journalPath()); err == nil {
		t.Error("the journal is still there after a restore")
	}
}
