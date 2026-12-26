//go:build unix

package engine

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Run as root next to a server that is not, everything new in the world has to
// belong to the server's user.
func TestRestoreOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	f := newFake(t)
	f.put(r00, "full", "minecraft:stone", [2]int{1, 1})
	f.put("DIM-1/"+r00, "full", "minecraft:stone", [2]int{1, 1})
	good := f.snap()
	os.RemoveAll(f.path("DIM-1"))
	filepath.WalkDir(f.e.Opt.World, func(p string, _ fs.DirEntry, _ error) error { return os.Chown(p, 1234, 1234) })
	if _, err := f.e.RestoreArea(good, Area{Dim: "nether", X2: 31, Z2: 31}); err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(f.e.Opt.World, func(p string, d fs.DirEntry, _ error) error {
		st, err := os.Stat(p)
		if err != nil {
			t.Error(err)
		} else if uid := st.Sys().(*syscall.Stat_t).Uid; uid != 1234 {
			t.Errorf("%s belongs to %d", p, uid)
		}
		return nil
	})
}
