package world

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A second process has to see the lock, as a server would.
func seenElsewhere(t *testing.T, w *World) bool {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestLockHelper$")
	cmd.Env = append(os.Environ(), "LOCK_DIR="+w.Dir)
	err := cmd.Run()
	if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 42 {
		return true
	} else if err != nil {
		t.Fatal(err)
	}
	return false
}

func TestLockHelper(t *testing.T) {
	dir := os.Getenv("LOCK_DIR")
	if dir == "" {
		t.Skip("run by TestHold")
	}
	if used, err := (&World{Dir: dir}).InUse(); err != nil {
		t.Fatal(err)
	} else if used {
		os.Exit(42)
	}
}

func TestHold(t *testing.T) {
	w := &World{Dir: t.TempDir()}
	os.WriteFile(filepath.Join(w.Dir, "session.lock"), []byte("x"), 0o644)
	release, err := w.Hold()
	if err != nil {
		t.Fatal(err)
	}
	if !seenElsewhere(t, w) {
		t.Fatal("the lock does not work")
	}
	// The map asks this all the time, also while a restore runs.
	if used, err := w.InUse(); used || err != nil {
		t.Errorf("our own lock is reported as a server: %v %v", used, err)
	}
	if !seenElsewhere(t, w) {
		t.Error("asking whether the world is in use dropped the lock")
	}
	if _, err := w.Hold(); err == nil {
		t.Error("held twice")
	}
	if !seenElsewhere(t, w) {
		t.Error("the second Hold dropped the lock")
	}
	release()
	if seenElsewhere(t, w) {
		t.Error("still locked")
	}
}

func TestOldSessionLock(t *testing.T) {
	w := &World{Dir: t.TempDir()}
	p := filepath.Join(w.Dir, "session.lock")
	os.WriteFile(p, []byte{0, 0, 1, 0x6f, 0, 0x2a, 0xa0, 0xe2}, 0o644)
	if _, err := w.Hold(); err != ErrNoLock {
		t.Error("a 1.15 server may be running, and nobody is told: ", err)
	}
	os.WriteFile(p, append([]byte("☃"), 0, 0x2a, 0xa0, 0xe2, 1), 0o644) // upgraded: the old rest stays
	release, err := w.Hold()
	if err != nil {
		t.Fatal(err)
	}
	release()
}
