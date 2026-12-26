//go:build !unix

package engine

import "os"

func matchOwner(string, os.FileInfo) {}
