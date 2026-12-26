//go:build unix

package anvil

import (
	"os"
	"syscall"
)

// copyOwner matters when chunkback runs as root next to a server that does
// not: a file owned by root would lock the server out of its own world.
func copyOwner(path string, ref os.FileInfo) {
	if st, ok := ref.Sys().(*syscall.Stat_t); ok {
		_ = os.Lchown(path, int(st.Uid), int(st.Gid))
	}
}
