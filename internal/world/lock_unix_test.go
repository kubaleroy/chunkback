//go:build unix

package world

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestHoldOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	w := &World{Dir: t.TempDir()}
	os.Chown(w.Dir, 1234, 1234)
	release, err := w.Hold()
	if err != nil {
		t.Fatal(err)
	}
	release()
	st, err := os.Stat(filepath.Join(w.Dir, "session.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if uid := st.Sys().(*syscall.Stat_t).Uid; uid != 1234 {
		t.Errorf("session.lock belongs to %d, so the server cannot open its world", uid)
	}
}
