//go:build server

package engine

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// protocol holds the packet ids that differ between versions. They come from
// the server's own report and version.json inside the jar:
//
//	java -DbundlerMainClass=net.minecraft.data.Main -jar server.jar --reports
type protocol struct {
	version int
	// sent by the server
	knownPacks                                            int
	batchEnd, playKick, playAlive, playPing, playPosition int
	// sent by the client
	batchAck, command, sendAlive, loaded, pong int
}

var protocols = map[string]protocol{
	"26.4.1":  {779, 15, 12, 33, 46, 63, 74, 11, 12, 28, 44, 45},
	"1.21.11": {774, 14, 11, 32, 43, 59, 70, 10, 11, 27, 43, 44},
}

// bot is a player that logs in, stands still and stays online.
type bot struct {
	name  string
	uuid  string
	p     protocol
	c     net.Conn
	r     *bufio.Reader
	wmu   sync.Mutex
	zip   int // packets from this size on are compressed; -1 is never
	ready chan struct{}
	done  chan struct{}
	err   error
}

func offlineUUID(name string) [16]byte {
	h := md5.Sum([]byte("OfflinePlayer:" + name))
	h[6], h[8] = h[6]&0x0f|0x30, h[8]&0x3f|0x80
	return h
}

func dashed(u [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[:4], u[4:6], u[6:8], u[8:10], u[10:])
}

// join logs a player in and returns once they are in the world.
func (s *server) join(name string) *bot {
	s.t.Helper()
	ver := ""
	for v := range protocols {
		if strings.Contains(s.jar, v) {
			ver = v
		}
	}
	if ver == "" {
		s.t.Skip("no packet ids for this server version")
	}
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", *portBase))
	if err != nil {
		s.t.Fatal(err)
	}
	b := &bot{name: name, uuid: dashed(offlineUUID(name)), p: protocols[ver], c: c, r: bufio.NewReader(c), zip: -1, ready: make(chan struct{}), done: make(chan struct{})}
	go func() {
		b.err = b.loop()
		c.Close()
		close(b.done)
	}()
	s.t.Cleanup(func() { c.Close() })
	select {
	case <-b.ready:
	case <-b.done:
		s.t.Fatalf("%s could not join: %v", name, b.err)
	case <-time.After(60 * time.Second):
		s.t.Fatalf("%s did not get in", name)
	}
	for i := 0; !strings.Contains(s.run("list"), name); i++ {
		if i > 40 {
			s.t.Fatalf("%s got in but is not online: %v", name, b.err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return b
}

// leave disconnects and waits until the server has noticed.
func (s *server) leave(b *bot) {
	s.t.Helper()
	b.c.Close()
	<-b.done
	for i := 0; strings.Contains(s.run("list"), b.name); i++ {
		if i > 100 {
			s.t.Fatal(b.name, " is still online")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (b *bot) respawn() { b.send(b.p.command, []byte{0}) }

func (b *bot) send(id int, body []byte) error {
	p := append(binary.AppendUvarint(nil, uint64(id)), body...)
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if b.zip >= 0 {
		if len(p) >= b.zip {
			var z bytes.Buffer
			w := zlib.NewWriter(&z)
			w.Write(p)
			w.Close()
			p = append(binary.AppendUvarint(nil, uint64(len(p))), z.Bytes()...)
		} else {
			p = append([]byte{0}, p...)
		}
	}
	_, err := b.c.Write(append(binary.AppendUvarint(nil, uint64(len(p))), p...))
	return err
}

func (b *bot) recv() (id int, body []byte, err error) {
	n, err := binary.ReadUvarint(b.r)
	if err != nil {
		return 0, nil, err
	}
	p := make([]byte, n)
	if _, err = io.ReadFull(b.r, p); err != nil {
		return 0, nil, err
	}
	if b.zip >= 0 {
		size, k := binary.Uvarint(p)
		p = p[k:]
		if size > 0 {
			z, err := zlib.NewReader(bytes.NewReader(p))
			if err != nil {
				return 0, nil, err
			}
			if p, err = io.ReadAll(z); err != nil {
				return 0, nil, err
			}
		}
	}
	v, k := binary.Uvarint(p)
	return int(v), p[k:], nil
}

func (b *bot) loop() error {
	str := func(b []byte, s string) []byte { return append(binary.AppendUvarint(b, uint64(len(s))), s...) }
	hi := str(binary.AppendUvarint(nil, uint64(b.p.version)), "localhost")
	b.send(0, append(hi, 0, 0, 2))
	u := offlineUUID(b.name)
	b.send(0, append(str(nil, b.name), u[:]...))
	zip := -1
login:
	for {
		id, p, err := b.recv()
		if err != nil {
			return err
		}
		switch id {
		case 0:
			return fmt.Errorf("refused: %s", p)
		case 1:
			return errors.New("the server wants encryption; is online-mode off?")
		case 2:
			b.send(3, nil)
			b.zip = zip // from 26.4 on compression starts only here
			break login
		case 3:
			n, _ := binary.Uvarint(p)
			if zip = int(n); b.p.version < 779 {
				b.zip = zip
			}
		}
	}
	for conf := true; conf; {
		id, p, err := b.recv()
		if err != nil {
			return err
		}
		switch id {
		case 2:
			return fmt.Errorf("kicked: %q", p)
		case 3:
			b.send(3, nil)
			conf = false
		case 4:
			b.send(4, p)
		case 5:
			b.send(5, p)
		case b.p.knownPacks:
			b.send(7, []byte{0}) // none, so that the server sends everything
		}
	}
	in := false
	for {
		id, p, err := b.recv()
		if err != nil {
			return err
		}
		switch id {
		case b.p.playKick:
			return fmt.Errorf("kicked: %q", p)
		case b.p.playAlive:
			b.send(b.p.sendAlive, p)
		case b.p.playPing:
			b.send(b.p.pong, p)
		case b.p.batchEnd:
			b.send(b.p.batchAck, []byte{0x41, 0, 0, 0}) // 8 chunks per tick
		case b.p.playPosition:
			_, k := binary.Uvarint(p)
			ack := p[:k:k]
			if b.p.version >= 779 && len(p) >= k+56 { // where we are and look, too
				ack = append(append(ack, p[k:k+24]...), p[k+48:k+56]...)
			}
			b.send(0, ack)
			if !in {
				in = true
				b.send(b.p.loaded, nil)
				close(b.ready)
			}
		}
	}
}
