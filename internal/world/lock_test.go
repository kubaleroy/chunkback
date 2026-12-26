package world

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The lock has to survive looking at it: on Unix, closing any descriptor of a
// file drops all locks the process has on it.
func TestHoldSurvivesInUse(t *testing.T) {
	if p := os.Getenv("CHUNKBACK_TEST_LOCK"); p != "" { // the other process
		if used, err := lockedByOther(p); err != nil || !used {
			t.Fatalf("not locked (%v)", err)
		}
		return
	}
	w := &World{Dir: t.TempDir()}
	release, err := w.Hold()
	if err != nil {
		t.Fatal(err)
	}
	other := func() error {
		c := exec.Command(os.Args[0], "-test.run", "^TestHoldSurvivesInUse$")
		c.Env = append(os.Environ(), "CHUNKBACK_TEST_LOCK="+filepath.Join(w.Dir, "session.lock"))
		return c.Run()
	}
	if other() != nil {
		t.Fatal("Hold did not lock the world")
	}
	if used, err := w.InUse(); err != nil || used {
		t.Fatalf("our own lock counts as a running server: %v, %v", used, err)
	}
	if other() != nil {
		t.Fatal("InUse dropped the lock")
	}
	release()
	if other() == nil {
		t.Fatal("the lock was not released")
	}
	if release, err = w.Hold(); err != nil {
		t.Fatal(err)
	}
	release()
}
