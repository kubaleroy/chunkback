//go:build unix

package engine

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// matchOwner gives a restored world the owner of the one it replaces.
func matchOwner(dir string, ref os.FileInfo) {
	st, ok := ref.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return
	}
	filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			_ = os.Lchown(p, int(st.Uid), int(st.Gid))
		}
		return nil
	})
}
