// Package rcon talks to a Minecraft server's remote console.
package rcon

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

type Client struct {
	mu sync.Mutex
	c  net.Conn
	id int32
}

var ErrPassword = errors.New("the server refused the RCON password")

func Dial(addr, password string) (*Client, error) {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("RCON: %w", err)
	}
	r := &Client{c: c}
	if _, err := r.send(3, password); err != nil {
		c.Close()
		return nil, err
	}
	return r, nil
}

func (r *Client) Close() error { return r.c.Close() }

// Run executes a command and returns its output. Commands such as save-all can
// take long on a big world, hence the generous timeout.
func (r *Client) Run(cmd string) (string, error) { return r.send(2, cmd) }

func (r *Client) write(kind int32, body string) (int32, error) {
	r.id++
	b := binary.LittleEndian.AppendUint32(nil, uint32(10+len(body)))
	b = binary.LittleEndian.AppendUint32(b, uint32(r.id))
	b = binary.LittleEndian.AppendUint32(b, uint32(kind))
	b = append(append(b, body...), 0, 0)
	_, err := r.c.Write(b)
	return r.id, err
}

func (r *Client) read() (id, kind int32, body string, err error) {
	var n [4]byte
	if _, err = io.ReadFull(r.c, n[:]); err != nil {
		return
	}
	l := binary.LittleEndian.Uint32(n[:])
	if l < 10 || l > 1<<20 {
		err = errors.New("RCON: bad packet")
		return
	}
	b := make([]byte, l)
	if _, err = io.ReadFull(r.c, b); err != nil {
		return
	}
	return int32(binary.LittleEndian.Uint32(b)), int32(binary.LittleEndian.Uint32(b[4:])), string(b[8 : l-2]), nil
}

func (r *Client) send(kind int32, body string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(body) > 1400 {
		return "", errors.New("RCON: command is too long")
	}
	wait := 5 * time.Minute
	if kind == 3 { // logging in is instant, unless the server is paused or hangs
		wait = 15 * time.Second
	}
	r.c.SetDeadline(time.Now().Add(wait))
	id, err := r.write(kind, body)
	if err != nil {
		return "", err
	}
	if kind == 3 {
		for {
			got, k, _, err := r.read()
			if err != nil {
				return "", err
			}
			if got == -1 {
				return "", ErrPassword
			}
			if k == 2 && got == id {
				return "", nil
			}
		}
	}
	out := ""
	for {
		got, _, s, err := r.read()
		if err != nil {
			return "", err
		}
		if got != id {
			continue
		}
		out += s
		if len(s) < 4096 { // longer answers are split into pieces of 4096
			return out, nil
		}
		// An answer of exactly 4096 bytes has no terminator, so do not wait long.
		r.c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		var peek [1]byte
		if _, err := r.c.Read(peek[:]); err != nil {
			return out, nil
		}
		r.c.SetReadDeadline(time.Now().Add(5 * time.Second))
		rest := make([]byte, 3)
		if _, err := io.ReadFull(r.c, rest); err != nil {
			return out, nil
		}
		l := binary.LittleEndian.Uint32([]byte{peek[0], rest[0], rest[1], rest[2]})
		if l < 10 || l > 1<<20 {
			return out, nil
		}
		b := make([]byte, l)
		if _, err := io.ReadFull(r.c, b); err != nil {
			return out, nil
		}
		out += string(b[8 : l-2])
		if l-10 < 4096 {
			return out, nil
		}
	}
}
