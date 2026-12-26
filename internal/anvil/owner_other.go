//go:build !unix

package anvil

import "os"

func copyOwner(string, os.FileInfo) {}
