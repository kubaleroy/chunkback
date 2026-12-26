//go:build unix

package engine

import (
	"flag"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubaleroy/chunkback/internal/store"
)

var kills = flag.Int("kills", 12, "how often to kill a process in TestKill")

// TestKillChild is the process that TestKill kills. It never stops by itself.
func TestKillChild(t *testing.T) {
	repo, w := os.Getenv("KILL_REPO"), os.Getenv("KILL_WORLD")
	if repo == "" {
		t.Skip("only runs as a child of TestKill")
	}
	st, err := store.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	e := New(st, Options{World: w})
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	for i := 0; ; i++ {
		if _, err := e.Snapshot(SnapshotOptions{Label: os.Getenv("KILL_LABEL"), Full: r.Intn(3) == 0}); err != nil {
			t.Fatal(err)
		}
		all, err := e.List()
		if err != nil {
			t.Fatal(err)
		}
		s := all[r.Intn(len(all))]
		if err := e.SetPinned(s.ID, r.Intn(3) == 0, nil); err != nil {
			t.Fatal(err)
		}
		if len(all) > 6 {
			var old []*Snapshot
			for _, s := range all {
				if r.Intn(2) == 0 {
					old = append(old, s)
				}
			}
			if _, err := e.Remove(old); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestKill(t *testing.T) {
	if os.Getenv("KILL_REPO") != "" {
		t.Skip()
	}
	e, w := fakeWorld(t)
	r := rand.New(rand.NewSource(5))
	states := map[string]map[string]string{}
	for round := range *kills {
		label := strconv.Itoa(round)
		writeRegion(t, filepath.Join(w, "region/r.0.0.mca"), region(0, 0, 40, r.Intn(5)), past.Add(time.Duration(round)*time.Second))
		for i := range 3 { // different places, so that packs hold garbage
			x := r.Intn(3)
			writeRegion(t, filepath.Join(w, fmt.Sprintf("region/r.%d.1.mca", x)), region(x*32, 32, 100, round*3+i), past.Add(time.Duration(round)*time.Second))
		}
		states[label] = worldContents(t, w)
		cmd := exec.Command(os.Args[0], "-test.run=^TestKillChild$")
		cmd.Env = append(os.Environ(), "KILL_REPO="+e.Store.Dir, "KILL_WORLD="+w, "KILL_LABEL="+label)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(30+r.Intn(500)) * time.Millisecond)
		cmd.Process.Kill()
		cmd.Wait()
		if strings.Contains(out.String(), "FAIL") {
			t.Fatalf("round %d: %s", round, out.String())
		}
		e = openEngine(t, e.Store.Dir, w)
		if bad, err := e.Verify(nil); err != nil || len(bad) > 0 {
			t.Fatalf("round %d: %v %v", round, bad, err)
		}
		all, err := e.List()
		if err != nil {
			t.Fatal(err)
		}
		if len(all) == 0 && round > 5 {
			t.Fatal("no snapshots left")
		}
		for _, s := range all {
			sameContents(t, contents(t, e, s), states[s.Label])
		}
		s := take(t, e, SnapshotOptions{Label: label})
		if len(s.Problems) > 0 {
			for _, p := range s.Problems {
				if !strings.Contains(p, goneText) && !strings.HasPrefix(p, "the clock") { // many snapshots a second
					t.Error(p)
				}
			}
		}
		if t.Failed() {
			t.Fatalf("round %d", round)
		}
		e.Store.Close()
	}
}
