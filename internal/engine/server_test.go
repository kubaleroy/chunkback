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

func setup(t *testing.T) (*server, *Engine) {
	if *serverJar == "" {
		t.Skip("no -server-jar")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "eula.txt"), []byte("eula=true"), 0o644)
	os.WriteFile(filepath.Join(dir, "server.properties"), fmt.Appendf(nil,
		"online-mode=false\nenable-rcon=true\nrcon.password=test\nrcon.port=%d\nserver-port=%d\nlevel-seed=42\nwhite-list=false\nview-distance=5\npause-when-empty-seconds=0\nspawn-monsters=false\n", *portBase+1, *portBase), 0o644)
	s := &server{t: t, dir: dir, jar: *serverJar, java: *javaBin}
	s.start()
	t.Cleanup(s.stop)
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
	if !res.Live || res.Differ > 0 {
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
	if _, aside, err := e.RestoreWorld(good); err != nil {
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
