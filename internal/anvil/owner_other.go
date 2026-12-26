//go:build !unix

package anvil

import "os"

func CopyOwner(string, os.FileInfo) {}
