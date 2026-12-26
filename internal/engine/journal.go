package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/world"
)

// journal is what a restore into a running server has to undo when it is done.
// It is on disk before the server is told anything, so that the next run of
// chunkback can clean up if this one is killed.
type journal struct {
	path   string
	Time   time.Time `json:"time"`
	Area   Area      `json:"area"`
	From   string    `json:"from"`
	Before string    `json:"before"`
	Run    string    `json:"run"` // names the structure files
	Frozen bool      `json:"frozen"`
	Forced [][2]int  `json:"forced"`
}

func (e *Engine) journalPath() string { return filepath.Join(e.Store.Dir, "live.json") }

func (j *journal) save() error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return anvil.WriteFileAtomic(j.path, b, 0o644)
}

func forceload(dim, what string, c [2]int) string {
	return fmt.Sprintf("execute in %s run forceload %s %d %d", dim, what, c[0]*16, c[1]*16)
}

// cleanUp cleans up after a restore that was killed. The caller holds the
// repository lock, so that restore is not still running.
func (e *Engine) cleanUp() {
	b, err := os.ReadFile(e.journalPath())
	if os.IsNotExist(err) {
		return
	}
	var j journal
	if err == nil {
		err = json.Unmarshal(b, &j)
	}
	if err != nil {
		e.Opt.Logf("%s cannot be read, so chunkback cannot clean up after a restore that was cut off: %v", e.journalPath(), err)
		return
	}
	w, err := world.Open(e.Opt.World)
	if err != nil {
		return
	}
	(&placer{world: w.Dir, run: j.Run}).clean()
	what := fmt.Sprintf("The restore of %s %d, %d to %d, %d from snapshot %s was cut off on %s", j.Area.Dim, j.Area.X1, j.Area.Z1, j.Area.X2, j.Area.Z2, j.From, j.Time.Local().Format("2 Jan 2006 15:04"))
	var cmds []string
	if j.Frozen {
		cmds = append(cmds, "tick unfreeze")
	}
	for _, c := range j.Forced {
		cmds = append(cmds, forceload(j.Area.Dim, "remove", c))
	}
	if len(cmds) > 0 {
		c, err := e.Server()
		if err == nil {
			defer c.Close()
			for _, cmd := range cmds {
				if _, err = c.Run(cmd); err != nil {
					break
				}
			}
		}
		if err != nil {
			if !e.warned {
				e.warned = true
				e.Opt.Logf("%s. The game may still be frozen and chunks kept loaded; chunkback cleans up as soon as it reaches the server: %v", what, err)
			}
			return
		}
	}
	if err := os.Remove(e.journalPath()); err != nil {
		e.Opt.Logf("%v", err)
	}
	var did []string
	if j.Frozen {
		did = append(did, "the game runs again")
	}
	if len(j.Forced) > 0 {
		did = append(did, fmt.Sprintf("%d chunks are no longer kept loaded", len(j.Forced)))
	}
	did = append(did, "temporary files are gone")
	e.Opt.Logf("%s. Cleaned up: %s. The area may be half restored: restore it again, or go back with snapshot %s", what, strings.Join(did, ", "), j.Before)
}
