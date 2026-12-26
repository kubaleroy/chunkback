package engine

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubaleroy/chunkback/internal/world"
)

// File locks do not reach across machines, nor always across containers. A
// server that answers on RCON is running even if its lock cannot be seen.
func TestRunningWithoutLock(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"level.dat", "session.lock"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			b := make([]byte, 14+len("secret"))
			io.ReadFull(c, b)
			c.Write(append(append([]byte{10, 0, 0, 0}, b[4:8]...), 2, 0, 0, 0, 0, 0)) // logged in
			c.Close()
		}
	}()
	e := New(nil, Options{World: dir, RCON: l.Addr().String(), RCONPassword: "secret"})
	if err := e.mustBeClosed(); !errors.Is(err, world.ErrInUse) {
		t.Errorf("with a server answering: %v", err)
	}
	l.Close()
	if err := e.mustBeClosed(); err != nil {
		t.Errorf("with no server: %v", err)
	}
}
