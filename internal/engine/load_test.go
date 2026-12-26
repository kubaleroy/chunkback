//go:build server

package engine

import (
	"flag"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/rcon"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/world"
)

var loadTime = flag.Duration("load-time", time.Minute, "how long to snapshot a busy server")

// TestServerLoad snapshots a server that changes and saves chunks all the time.
// Every command writes one number into 64 containers of a chunk, so a chunk in
// a snapshot must have 64 equal numbers, and not older ones than it should.
func TestServerLoad(t *testing.T) {
	s, live := setup(t)
	const side = 6
	s.run("forceload add 0 0 255 255", "gamerule random_tick_speed 300", "gamerule max_command_sequence_length 100000")
	s.run("fill 100 120 100 130 120 130 water", "fill 140 120 100 160 120 130 lava", "fill 100 90 160 160 90 220 redstone_block")
	for range 60 {
		s.run("summon villager 128 150 128", "summon chicken 60 150 200", "summon tnt 200 140 200 {fuse:200}")
	}
	st := s.dir + "/repo2"
	if err := store.Init(st); err != nil {
		t.Fatal(err)
	}
	blind := openEngine(t, st, live.Opt.World) // without RCON
	blind.Opt.Workers, live.Opt.Workers = 2, 2

	var mu sync.Mutex
	var written [side * side][]time.Time // written[c][n] is when number n was in place
	stop := make(chan bool)
	var wg sync.WaitGroup
	client := func() *rcon.Client {
		c, err := rcon.Dial(live.Opt.RCON, "test")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for k := range 2 {
		c := client()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer c.Close()
			r := rand.New(rand.NewSource(int64(k)))
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p := r.Intn(side*side/2)*2 + k // each its own chunks
				mu.Lock()
				n := len(written[p])
				mu.Unlock()
				x, z := p%side*16+4, p/side*16+4
				block := []string{"barrel", "hopper"}[n%2]
				if out, err := c.Run(fmt.Sprintf("fill %d 200 %d %d 200 %d %s{CustomName:\"%d\"}", x, z, x+7, z+7, block, n)); err != nil || unknownCommand(out) {
					t.Error(out, err)
					return
				}
				mu.Lock()
				written[p] = append(written[p], time.Now())
				mu.Unlock()
				if i%40 == 0 {
					c.Run("save-all")
				}
			}
		}()
	}
	type taken struct {
		e          *Engine
		s          *Snapshot
		start, end time.Time
	}
	var all []taken
	end := time.Now().Add(*loadTime)
	for i := 0; time.Now().Before(end); i++ {
		e := []*Engine{live, blind}[i%2]
		a := time.Now()
		sn, err := e.Snapshot(SnapshotOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range sn.Problems {
			if !strings.HasPrefix(p, "the clock") { // more than one snapshot a second
				t.Errorf("snapshot %d: %s", i, p)
			}
		}
		all = append(all, taken{e, sn, a, time.Now()})
		time.Sleep(time.Duration(i%7) * 100 * time.Millisecond)
	}
	close(stop)
	wg.Wait()

	before := map[*Engine]*[side * side]int{live: {}, blind: {}}
	checked, changed := 0, 0
	for i, k := range all {
		changed += k.s.Changed
		tr, err := k.e.TreeOf(k.s)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range tr.Regions {
			sl, err := k.e.slots(r.Tree)
			if err != nil {
				t.Fatal(err)
			}
			for j, h := range sl.Chunk {
				if h.IsZero() {
					continue
				}
				b, err := k.e.Store.Get(h)
				if err != nil {
					t.Fatal(err)
				}
				d, err := nbt.Decode(b)
				if err != nil {
					t.Fatal(err)
				}
				if x, z, ok := world.Position(d); ok && (x != r.X*32+j&31 || z != r.Z*32+j>>5) {
					t.Errorf("snapshot %d: wrong chunk in %s %d,%d slot %d", i, r.Kind, r.X, r.Z, j)
				}
				checked++
			}
		}
		sl, err := k.e.regionSlots(tr, "minecraft:overworld", "region", 0, 0)
		if err != nil || sl == nil {
			t.Fatal("no region", err)
		}
		for p := range side * side {
			h := sl.Chunk[anvil.Slot(p%side, p/side)]
			c, err := k.e.chunk(h)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int{}
			for _, be := range c.BlockEntities {
				if be.Int("y") == 200 {
					got[fmt.Sprint(nbt.Unwrap(be["CustomName"]))]++
				}
			}
			low, high := before[k.e][p], 0
			for n, at := range written[p] {
				if at.Before(k.start) && k.e == live {
					low = max(low, n) // save-all flush came after it
				}
				if n == 0 || written[p][n-1].Before(k.end) {
					high = n
				}
			}
			if len(got) == 0 {
				if low > 0 {
					t.Errorf("snapshot %d chunk %d is from before number %d", i, p, low)
				}
				continue
			}
			for name, cnt := range got {
				n := -1
				fmt.Sscanf(name, "%d", &n)
				if n < 0 {
					fmt.Sscanf(name, "\"%d\"", &n)
				}
				if len(got) != 1 || cnt != 64 || n < low || n > high {
					t.Errorf("snapshot %d chunk %d: %v, want 64 times %d to %d", i, p, got, low, high)
				}
				before[k.e][p] = n
			}
		}
	}
	t.Logf("%d snapshots, %d changed chunks, %d stored chunks checked", len(all), changed, checked)
	s.stop()
	want := worldContents(t, live.Opt.World)
	for _, e := range []*Engine{live, blind} {
		sn := take(t, e, SnapshotOptions{})
		if len(sn.Problems) > 0 && e == blind && !hasProblem(sn, "the clock") {
			t.Error(sn.Problems)
		}
		sameContents(t, contents(t, e, sn), want)
		if bad, err := e.Verify(nil); err != nil || len(bad) > 0 {
			t.Error(bad, err)
		}
	}
	m, _ := filepath.Glob(filepath.Join(live.Store.Dir, "snapshots", "*.json"))
	t.Logf("%d snapshots with RCON", len(m))
}
