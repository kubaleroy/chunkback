package world

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// lockedFromOutside asks another process, because a process always gets the
// locks it holds itself.
func lockedFromOutside(t *testing.T, dir string) bool {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockProbe$")
	cmd.Env = append(os.Environ(), "PROBE="+filepath.Join(dir, "session.lock"))
	return cmd.Run() != nil
}

func TestLockProbe(t *testing.T) {
	p := os.Getenv("PROBE")
	if p == "" {
		t.Skip("only runs as a child of TestHoldAndInUse")
	}
	if used, err := lockedByOther(p); used || err != nil {
		t.Fatal(used, err)
	}
}
