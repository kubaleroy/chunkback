package blocks

import (
	_ "embed"
	"strings"
	"sync"
)

// defaults.txt lists the block states of Minecraft 26.4.1 that a new block of
// each kind has, from the game's own report. Since 26.4 chunks leave them out.
//
//go:embed defaults.txt
var defaultsFile string

var defaults = sync.OnceValue(func() map[string]map[string]string {
	m := map[string]map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(defaultsFile), "\n") {
		f := strings.Fields(l)
		props := map[string]string{}
		for _, p := range strings.Split(f[0], ",") {
			k, v, _ := strings.Cut(p, "=")
			props[k] = v
		}
		for _, n := range f[1:] {
			m[n] = props
		}
	}
	return m
})

// Defaults returns the properties a block has unless its state says otherwise.
func Defaults(name string) map[string]string { return defaults()[short(name)] }
