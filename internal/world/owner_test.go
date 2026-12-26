//go:build unix

package world

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/kubaleroy/chunkback/internal/anvil"
)

// What root creates in somebody else's world has to belong to them, or their
// server cannot open its own world any more.
func TestOwnerAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	w := &World{Dir: t.TempDir()}
	if err := os.Chown(w.Dir, 1234, 1235); err != nil {
		t.Fatal(err)
	}
	release, err := w.Hold()
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := anvil.MkdirAll(filepath.Join(w.Dir, "a", "b")); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"session.lock", "a", "a/b"} {
		st, err := os.Stat(filepath.Join(w.Dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if s := st.Sys().(*syscall.Stat_t); s.Uid != 1234 || s.Gid != 1235 {
			t.Errorf("%s belongs to %d:%d", n, s.Uid, s.Gid)
		}
	}
}
