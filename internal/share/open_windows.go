// Package share opens files without getting in the way of others. On Windows,
// a file opened the usual way cannot be deleted or renamed by anybody until it
// is closed: not the server's own level.dat, nor a pack that another chunkback
// process is cleaning up.
package share

import (
	"os"

	"golang.org/x/sys/windows"
)

func Open(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err == nil {
		var h windows.Handle
		h, err = windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			return os.NewFile(uintptr(h), path), nil
		}
	}
	return nil, &os.PathError{Op: "open", Path: path, Err: err}
}
