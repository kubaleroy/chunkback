// Package anvil reads and writes Minecraft region files (.mca).
package anvil

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/pierrec/lz4/v4"

	"github.com/kubaleroy/chunkback/internal/share"
)

const (
	sector      = 4096
	Slots       = 1024
	maxChunkRaw = 256 << 20
)

var nameRe = regexp.MustCompile(`^r\.(-?\d+)\.(-?\d+)\.mca$`)

// ParseName returns the region coordinates in a file name such as r.-1.3.mca.
func ParseName(name string) (x, z int, ok bool) {
	m := nameRe.FindStringSubmatch(name)
	if m == nil {
		return 0, 0, false
	}
	x, e1 := strconv.Atoi(m[1])
	z, e2 := strconv.Atoi(m[2])
	const far = 1 << 26 // where chunk coordinates stop fitting an int32
	return x, z, e1 == nil && e2 == nil && name == FileName(x, z) && x >= -far && x < far && z >= -far && z < far
}

func FileName(x, z int) string { return fmt.Sprintf("r.%d.%d.mca", x, z) }

// Slot is the header index of a chunk; it accepts absolute chunk coordinates.
func Slot(cx, cz int) int { return (cx & 31) | (cz&31)<<5 }

// Header is the raw 8 KiB location and timestamp table.
type Header [2 * sector]byte

func (h *Header) Loc(i int) uint32  { return binary.BigEndian.Uint32(h[i*4:]) }
func (h *Header) Time(i int) uint32 { return binary.BigEndian.Uint32(h[sector+i*4:]) }

// File is an open region file.
type File struct {
	f    *os.File
	path string
	x, z int
	size int64
	mod  time.Time
	Head Header
}

// Open reads the header. A file shorter than a header is an empty region,
// which the game itself produces when it creates one.
func Open(path string) (*File, error) {
	x, z, ok := ParseName(filepath.Base(path))
	if !ok {
		return nil, fmt.Errorf("%s: not a region file name", path)
	}
	f, err := share.Open(path)
	if err != nil {
		return nil, err
	}
	r := &File{f: f, path: path, x: x, z: z}
	if err := r.Reload(); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

// Reload reads the header again, for files a running server is writing to.
func (r *File) Reload() error {
	st, err := r.f.Stat()
	if err != nil {
		return err
	}
	r.size, r.mod = st.Size(), st.ModTime()
	r.Head = Header{}
	if r.size == 0 {
		return nil
	}
	if r.size < int64(len(r.Head)) {
		return fmt.Errorf("%s: header is cut off (%d bytes)", filepath.Base(r.path), r.size)
	}
	_, err = r.f.ReadAt(r.Head[:], 0)
	return err
}

func (r *File) Close() error { return r.f.Close() }

// Size and ModTime are from when the header was last read.
func (r *File) Size() int64        { return r.size }
func (r *File) ModTime() time.Time { return r.mod }

// Moved reports whether the header entry of a slot is no longer the one that
// was read. The game writes a chunk to a free place and then changes the entry,
// so if it has not moved, what was read before was the whole chunk.
func (r *File) Moved(i int) (bool, error) {
	var b [4]byte
	for _, off := range []int{i * 4, sector + i*4} {
		if _, err := r.f.ReadAt(b[:], int64(off)); err != nil {
			return true, err
		}
		if !bytes.Equal(b[:], r.Head[off:off+4]) {
			return true, nil
		}
	}
	return false, nil
}

// Chunk returns the decompressed data of a slot, or nil if it is empty.
func (r *File) Chunk(i int) ([]byte, error) {
	loc := r.Head.Loc(i)
	if loc == 0 {
		return nil, nil
	}
	off, n := int64(loc>>8)*sector, int64(loc&0xff)*sector
	if off < 2*sector || n == 0 {
		return nil, fmt.Errorf("chunk entry points at the header")
	}
	if off+5 > r.size {
		return nil, errors.New("chunk lies past the end of the file")
	}
	if off+n > r.size {
		n = r.size - off // the last sector may be unpadded
	}
	buf := make([]byte, n)
	if _, err := r.f.ReadAt(buf, off); err != nil {
		return nil, err
	}
	length := int64(binary.BigEndian.Uint32(buf))
	comp := buf[4]
	if comp&0x80 != 0 { // stored in its own .mcc file because it is over 1 MiB
		cx, cz := r.x*32+(i&31), r.z*32+(i>>5)
		p := filepath.Join(filepath.Dir(r.path), fmt.Sprintf("c.%d.%d.mcc", cx, cz))
		if st, err := os.Stat(p); err != nil {
			return nil, err
		} else if st.Size() > maxChunkRaw {
			return nil, errors.New("chunk is unreasonably large")
		}
		ext, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		return Decompress(comp&0x7f, ext)
	}
	if length < 1 || length+4 > n {
		return nil, fmt.Errorf("chunk length %d does not fit its %d bytes", length, n)
	}
	return Decompress(comp, buf[5:4+length])
}

// Decompress undoes one of the game's chunk compression types.
func Decompress(kind byte, b []byte) ([]byte, error) {
	var rd io.Reader
	switch kind {
	case 1:
		g, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		rd = g
	case 2:
		z, err := zlib.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		rd = z
	case 3:
		return append([]byte(nil), b...), nil
	case 4:
		return lz4Java(b)
	default:
		return nil, fmt.Errorf("unknown chunk compression %d", kind)
	}
	var out bytes.Buffer
	out.Grow(len(b) * 5)
	n, err := io.Copy(&out, io.LimitReader(rd, maxChunkRaw+1))
	if err != nil {
		return nil, err
	}
	if n > maxChunkRaw {
		return nil, errors.New("chunk is unreasonably large")
	}
	return out.Bytes(), nil
}

// lz4Java reads the block stream format of the lz4-java library, which is what
// region-file-compression=lz4 writes. It is not the standard LZ4 frame format.
func lz4Java(b []byte) ([]byte, error) {
	const seed = 0x9747b28c
	magic := []byte("LZ4Block")
	var out []byte
	for len(b) > 0 {
		if len(b) < 21 || !bytes.Equal(b[:8], magic) {
			return nil, errors.New("bad lz4 block header")
		}
		method := b[8] & 0xf0
		clen := int(binary.LittleEndian.Uint32(b[9:]))
		olen := int(binary.LittleEndian.Uint32(b[13:]))
		sum := binary.LittleEndian.Uint32(b[17:])
		b = b[21:]
		if olen == 0 {
			break
		}
		if clen < 0 || clen > len(b) || olen < 0 || olen > 32<<20 || len(out)+olen > maxChunkRaw {
			return nil, errors.New("bad lz4 block length")
		}
		switch method {
		case 0x10:
			if clen != olen {
				return nil, errors.New("bad lz4 raw block")
			}
			out = append(out, b[:clen]...)
		case 0x20:
			dst := make([]byte, olen)
			n, err := lz4.UncompressBlock(b[:clen], dst)
			if err != nil {
				return nil, err
			}
			if n != olen {
				return nil, errors.New("short lz4 block")
			}
			out = append(out, dst...)
		default:
			return nil, errors.New("unknown lz4 block type")
		}
		if xxh32(out[len(out)-olen:], seed)&0xfffffff != sum {
			return nil, errors.New("lz4 block does not match its checksum")
		}
		b = b[clen:]
	}
	return out, nil
}

func xxh32(b []byte, seed uint32) uint32 {
	const p1, p2, p3, p4, p5 uint32 = 2654435761, 2246822519, 3266489917, 668265263, 374761393
	h, n := seed+p5, uint32(len(b))
	if len(b) >= 16 {
		v := [4]uint32{seed + p1 + p2, seed + p2, seed, seed - p1}
		for ; len(b) >= 16; b = b[16:] {
			for i := range v {
				v[i] = bits.RotateLeft32(v[i]+binary.LittleEndian.Uint32(b[i*4:])*p2, 13) * p1
			}
		}
		h = bits.RotateLeft32(v[0], 1) + bits.RotateLeft32(v[1], 7) + bits.RotateLeft32(v[2], 12) + bits.RotateLeft32(v[3], 18)
	}
	h += n
	for ; len(b) >= 4; b = b[4:] {
		h = bits.RotateLeft32(h+binary.LittleEndian.Uint32(b)*p3, 17) * p4
	}
	for _, c := range b {
		h = bits.RotateLeft32(h+uint32(c)*p5, 11) * p1
	}
	h = (h ^ h>>15) * p2
	h = (h ^ h>>13) * p3
	return h ^ h>>16
}

// Entry is one chunk to be written. Either Raw (decompressed NBT) is set, or
// Packed holds the still compressed payload with its compression type.
type Entry struct {
	Raw    []byte
	Packed []byte
	Kind   byte
	Time   uint32
}

// ReadPacked returns a chunk without decompressing it, so that rewriting a
// region leaves chunks nobody asked to change exactly as they were.
func (r *File) ReadPacked(i int) (*Entry, error) {
	loc := r.Head.Loc(i)
	if loc == 0 {
		return nil, nil
	}
	off, n := int64(loc>>8)*sector, int64(loc&0xff)*sector
	if off < 2*sector || n == 0 || off+5 > r.size {
		return nil, errors.New("chunk entry points outside the file")
	}
	if off+n > r.size {
		n = r.size - off
	}
	buf := make([]byte, n)
	if _, err := r.f.ReadAt(buf, off); err != nil {
		return nil, err
	}
	length := int64(binary.BigEndian.Uint32(buf))
	if length < 1 || length+4 > n {
		return nil, errors.New("chunk length does not fit")
	}
	return &Entry{Packed: buf[5 : 4+length], Kind: buf[4], Time: r.Head.Time(i)}, nil
}

// Write creates a region file at path, replacing an existing one only once the
// new file is complete and on disk.
func Write(path string, chunks *[Slots]*Entry) error {
	rx, rz, ok := ParseName(filepath.Base(path))
	if !ok {
		return fmt.Errorf("%s: not a region file name", path)
	}
	var head Header
	var body bytes.Buffer
	next := 2
	for i, e := range chunks {
		if e == nil {
			continue
		}
		data, kind := e.Packed, e.Kind
		if data == nil {
			var z bytes.Buffer
			w := zlib.NewWriter(&z)
			w.Write(e.Raw)
			w.Close()
			data, kind = z.Bytes(), 2
			if 5+len(data) > 255*sector {
				ext := filepath.Join(filepath.Dir(path), fmt.Sprintf("c.%d.%d.mcc", rx*32+(i&31), rz*32+(i>>5)))
				if err := WriteFileAtomic(ext, data, 0o644); err != nil {
					return err
				}
				data, kind = nil, 0x82
			}
		}
		n := (5 + len(data) + sector - 1) / sector
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(data)+1))
		hdr[4] = kind
		body.Write(hdr[:])
		body.Write(data)
		body.Write(make([]byte, n*sector-5-len(data)))
		binary.BigEndian.PutUint32(head[i*4:], uint32(next)<<8|uint32(n))
		binary.BigEndian.PutUint32(head[sector+i*4:], e.Time)
		next += n
	}
	return WriteFileAtomic(path, append(head[:], body.Bytes()...), 0o644)
}

// MkdirAll makes a folder. Like its files, it belongs to the owner of the
// folder it is in.
func MkdirAll(dir string) error {
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := MkdirAll(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if st, e2 := os.Stat(dir); e2 == nil && st.IsDir() {
			return nil // somebody else was faster
		}
		return err
	}
	OwnLikeParent(dir)
	return nil
}

// OwnLikeParent gives a new file or folder the owner of the folder it is in.
func OwnLikeParent(path string) {
	if st, err := os.Stat(filepath.Dir(path)); err == nil {
		copyOwner(path, st)
	}
}

// WriteFileAtomic writes to a temporary file, syncs it and renames it. When it
// replaces a file, the new one keeps the old one's permissions and owner.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	old, statErr := os.Stat(path)
	if statErr == nil {
		mode = old.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".chunkback-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	ref := old
	if statErr != nil {
		ref, _ = os.Stat(filepath.Dir(path))
	}
	if ref != nil {
		copyOwner(tmp, ref)
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync() // so that the new name survives a power cut; not supported on Windows
		d.Close()
	}
	return nil
}
