// Package store is a content-addressed, append-only blob store.
//
// Blobs live in pack files. A pack is written to a temporary name, synced and
// renamed, so a crash leaves either a complete pack or none. Every blob is
// named by the hash of its content, and the hash is checked on every read.
package store

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/klauspost/compress/zstd"
)

// Hash names a blob: the first 16 bytes of the SHA-256 of its content.
type Hash [16]byte

func (h Hash) IsZero() bool                 { return h == Hash{} }
func (h Hash) String() string               { return hex.EncodeToString(h[:]) }
func (h Hash) MarshalText() ([]byte, error) { return []byte(h.String()), nil }
func (h *Hash) UnmarshalText(b []byte) error {
	if len(b) != 32 {
		return errors.New("bad hash")
	}
	_, err := hex.Decode(h[:], b)
	return err
}

func Sum(b []byte) (h Hash) {
	s := sha256.Sum256(b)
	copy(h[:], s[:])
	return h
}

const (
	packMagic  = "CBPACK1\n"
	idxMagic   = "CBINDEX1"
	recHead    = 1 + 16 + 16 + 4 + 4
	idxEntry   = 1 + 16 + 16 + 4 + 4 + 8
	kindFull   = 0
	kindDelta  = 1
	maxChain   = 24
	packTarget = 64 << 20
	maxBlob    = 1 << 30
)

type loc struct {
	pack  *pack
	off   int64
	comp  uint32
	raw   uint32
	base  Hash
	chain uint8
	kind  byte
}

type pack struct {
	name string
	size int64
	n    int
	mu   sync.Mutex
	f    *os.File
}

// Store is an open repository.
type Store struct {
	Dir string

	mu    sync.RWMutex
	index map[Hash]loc
	packs map[string]*pack

	enc *zstd.Encoder
	dec *zstd.Decoder

	cacheMu sync.Mutex
	cache   map[Hash][]byte
	order   []Hash
	cached  int
}

type repoInfo struct {
	Format  int       `json:"format"`
	Created time.Time `json:"created"`
}

// ErrNotRepo is returned when a directory is not a chunkback repository.
var ErrNotRepo = errors.New("not a chunkback repository")

// Init creates a repository in dir, which may exist if it is empty.
func Init(dir string) error {
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		if _, err := os.Stat(filepath.Join(dir, "chunkback.json")); err == nil {
			return nil
		}
		return fmt.Errorf("%s is not empty and is not a chunkback repository", dir)
	}
	for _, d := range []string{"packs", "snapshots", "cache"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	b, _ := json.Marshal(repoInfo{Format: 1, Created: time.Now().UTC()})
	return writeAtomic(filepath.Join(dir, "chunkback.json"), b)
}

// Open loads the index of a repository.
func Open(dir string) (*Store, error) {
	b, err := os.ReadFile(filepath.Join(dir, "chunkback.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s: %w", dir, ErrNotRepo)
		}
		return nil, err
	}
	var info repoInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, err
	}
	if info.Format != 1 {
		return nil, fmt.Errorf("%s uses repository format %d; this version of chunkback only knows 1", dir, info.Format)
	}
	s := &Store{Dir: dir, cache: map[Hash][]byte{}}
	if s.enc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithWindowSize(1<<20)); err != nil {
		return nil, err
	}
	if s.dec, err = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxBlob)); err != nil {
		return nil, err
	}
	return s, s.Reload()
}

// Reload picks up packs written or removed by another process.
func (s *Store) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reload()
}

func (s *Store) reload() error {
	ents, err := os.ReadDir(filepath.Join(s.Dir, "packs"))
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".pack") {
			names[e.Name()] = true
		}
	}
	same := len(names) == len(s.packs)
	for n := range s.packs {
		same = same && names[n]
	}
	if same && s.index != nil {
		return nil
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	index := map[Hash]loc{}
	packs := map[string]*pack{}
	for _, n := range sorted {
		p := s.packs[n]
		if p == nil {
			p = &pack{name: n}
		}
		if err := s.loadIndex(p, index); err != nil {
			return fmt.Errorf("pack %s: %w (run 'chunkback verify')", n, err)
		}
		packs[n] = p
	}
	for n, p := range s.packs {
		if packs[n] == nil {
			p.close()
		}
	}
	s.index, s.packs = index, packs
	return nil
}

func (p *pack) close() {
	p.mu.Lock()
	if p.f != nil {
		p.f.Close()
		p.f = nil
	}
	p.mu.Unlock()
}

func (s *Store) file(p *pack) (*os.File, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.f == nil {
		f, err := os.Open(filepath.Join(s.Dir, "packs", p.name))
		if err != nil {
			return nil, err
		}
		p.f = f
	}
	return p.f, nil
}

// Footer: entries, sha256 of the entries, u32 count, idxMagic.
const footTail = 32 + 4 + 8

func (s *Store) loadIndex(p *pack, into map[Hash]loc) error {
	f, err := os.Open(filepath.Join(s.Dir, "packs", p.name))
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	p.size = st.Size()
	if p.size < int64(len(packMagic)+footTail) {
		return errors.New("file is cut off")
	}
	tail := make([]byte, footTail)
	if _, err := f.ReadAt(tail, p.size-footTail); err != nil {
		return err
	}
	if string(tail[36:]) != idxMagic {
		return errors.New("index is missing")
	}
	n := int64(binary.BigEndian.Uint32(tail[32:]))
	start := p.size - footTail - n*idxEntry
	if start < int64(len(packMagic)) {
		return errors.New("index is damaged")
	}
	b := make([]byte, n*idxEntry)
	if _, err := f.ReadAt(b, start); err != nil {
		return err
	}
	if sum := sha256.Sum256(b); !bytes.Equal(sum[:], tail[:32]) {
		return errors.New("index is damaged")
	}
	p.n = int(n)
	for ; len(b) > 0; b = b[idxEntry:] {
		l := loc{pack: p, kind: b[0]}
		var h Hash
		copy(h[:], b[1:])
		copy(l.base[:], b[17:])
		l.raw = binary.BigEndian.Uint32(b[33:])
		l.comp = binary.BigEndian.Uint32(b[37:])
		l.off = int64(binary.BigEndian.Uint64(b[41:]))
		l.chain = uint8(l.off >> 56)
		l.off &= 1<<56 - 1
		if _, dup := into[h]; !dup || l.kind == kindFull {
			into[h] = l
		}
	}
	return nil
}

// Has reports whether a blob is stored.
func (s *Store) Has(h Hash) bool {
	s.mu.RLock()
	_, ok := s.index[h]
	s.mu.RUnlock()
	return ok
}

// DamagedError says that a stored blob can no longer be read correctly.
type DamagedError struct {
	Hash Hash
	Err  error
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("stored data %s is damaged: %v", e.Hash, e.Err)
}
func (e *DamagedError) Unwrap() error { return e.Err }

const cacheMax = 64 << 20

// Get returns the content of a blob. The result must not be modified.
func (s *Store) Get(h Hash) ([]byte, error) {
	s.cacheMu.Lock()
	b, ok := s.cache[h]
	s.cacheMu.Unlock()
	if ok {
		return b, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.get(h, 0)
	if err != nil {
		return nil, err
	}
	s.remember(h, b)
	return b, nil
}

func (s *Store) remember(h Hash, b []byte) {
	if len(b) > cacheMax/8 {
		return
	}
	s.cacheMu.Lock()
	if _, ok := s.cache[h]; !ok {
		s.cache[h] = b
		s.order = append(s.order, h)
		s.cached += len(b)
		for s.cached > cacheMax {
			s.cached -= len(s.cache[s.order[0]])
			delete(s.cache, s.order[0])
			s.order = s.order[1:]
		}
	}
	s.cacheMu.Unlock()
}

func (s *Store) get(h Hash, depth int) ([]byte, error) {
	l, ok := s.index[h]
	if !ok {
		return nil, &DamagedError{h, errors.New("it is missing")}
	}
	if depth > maxChain+1 {
		return nil, &DamagedError{h, errors.New("delta chain does not end")}
	}
	body, err := s.record(h, l)
	if err != nil {
		return nil, &DamagedError{h, err}
	}
	if l.kind == kindDelta {
		base, err := s.get(l.base, depth+1)
		if err != nil {
			return nil, err
		}
		if body, err = applyDelta(base, body, int(l.raw)); err != nil {
			return nil, &DamagedError{h, err}
		}
	}
	if Sum(body) != h {
		return nil, &DamagedError{h, errors.New("content does not match its checksum")}
	}
	return body, nil
}

func (s *Store) record(h Hash, l loc) ([]byte, error) {
	f, err := s.file(l.pack)
	if err != nil {
		return nil, err
	}
	b := make([]byte, recHead+int(l.comp))
	if _, err := f.ReadAt(b, l.off); err != nil {
		return nil, err
	}
	if !bytes.Equal(b[1:17], h[:]) {
		return nil, errors.New("record header does not match the index")
	}
	return s.dec.DecodeAll(b[recHead:], nil)
}

// Writer collects new blobs into packs. Nothing it wrote is visible to other
// processes, or kept after a crash, until Commit.
type Writer struct {
	s     *Store
	mu    sync.Mutex
	f     *os.File
	w     *bufio.Writer
	off   int64
	idx   []byte
	n     int
	added map[Hash]loc
	Bytes int64 // compressed bytes written
	New   int
	done  []*pack
}

func (s *Store) NewWriter() *Writer { return &Writer{s: s, added: map[Hash]loc{}} }

// Put stores a blob. base, when not zero, is an earlier version of the same
// data to store the difference from.
func (w *Writer) Put(b []byte, base Hash) (Hash, error) {
	h := Sum(b)
	if w.has(h) {
		return h, nil
	}
	if len(b) > maxBlob {
		return h, errors.New("blob is too large")
	}
	full := w.s.enc.EncodeAll(b, nil)
	l := loc{kind: kindFull, raw: uint32(len(b))}
	data := full
	if !base.IsZero() && base != h && len(full) > 200 {
		w.s.mu.RLock()
		bl, ok := w.s.index[base]
		w.s.mu.RUnlock()
		if ok && bl.chain < maxChain {
			if bb, err := w.s.Get(base); err == nil {
				if d := w.s.enc.EncodeAll(makeDelta(bb, b), nil); len(d) < len(full)*3/4 {
					data = d
					l.kind, l.base, l.chain = kindDelta, base, bl.chain+1
				}
			}
		}
	}
	l.comp = uint32(len(data))
	return h, w.append(h, l, data)
}

func (w *Writer) has(h Hash) bool {
	if w.s.Has(h) {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.added[h]
	return ok
}

func (w *Writer) append(h Hash, l loc, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.added[h]; ok {
		return nil
	}
	if w.f == nil {
		f, err := os.CreateTemp(filepath.Join(w.s.Dir, "packs"), "new-*.tmp")
		if err != nil {
			return err
		}
		w.f, w.w, w.off, w.idx, w.n = f, bufio.NewWriterSize(f, 1<<20), int64(len(packMagic)), nil, 0
		if _, err := w.w.WriteString(packMagic); err != nil {
			return err
		}
	}
	l.off = w.off
	head := make([]byte, 0, idxEntry)
	head = append(head, l.kind)
	head = append(head, h[:]...)
	head = append(head, l.base[:]...)
	head = binary.BigEndian.AppendUint32(head, l.raw)
	head = binary.BigEndian.AppendUint32(head, l.comp)
	if _, err := w.w.Write(head); err != nil {
		return err
	}
	if _, err := w.w.Write(data); err != nil {
		return err
	}
	w.idx = append(w.idx, binary.BigEndian.AppendUint64(head, uint64(l.off)|uint64(l.chain)<<56)...)
	w.n++
	w.off += int64(recHead + len(data))
	w.Bytes += int64(recHead + len(data))
	w.New++
	w.added[h] = l
	if w.off >= packTarget {
		return w.finish()
	}
	return nil
}

func (w *Writer) finish() error {
	if w.f == nil {
		return nil
	}
	f := w.f
	w.f = nil
	tail := append([]byte(nil), w.idx...)
	sum := sha256.Sum256(tail)
	tail = append(tail, sum[:]...)
	tail = binary.BigEndian.AppendUint32(tail, uint32(w.n))
	tail = append(tail, idxMagic...)
	_, err := w.w.Write(tail)
	if err == nil {
		err = w.w.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	var rnd [4]byte
	rand.Read(rnd[:])
	name := fmt.Sprintf("%s-%x.pack", time.Now().UTC().Format("20060102T150405.000000"), rnd)
	if err := os.Rename(f.Name(), filepath.Join(w.s.Dir, "packs", name)); err != nil {
		os.Remove(f.Name())
		return err
	}
	w.done = append(w.done, &pack{name: name})
	return nil
}

// Commit makes everything written so far durable and visible.
func (w *Writer) Commit() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.finish(); err != nil {
		return err
	}
	syncDir(filepath.Join(w.s.Dir, "packs"))
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	for _, p := range w.done {
		if err := w.s.loadIndex(p, w.s.index); err != nil {
			return err
		}
		w.s.packs[p.name] = p
	}
	w.done = nil
	w.added = map[Hash]loc{}
	return nil
}

// Abort drops everything not committed.
func (w *Writer) Abort() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		w.f.Close()
		os.Remove(w.f.Name())
		w.f = nil
	}
	for _, p := range w.done {
		os.Remove(filepath.Join(w.s.Dir, "packs", p.name))
	}
	w.done = nil
}

// Stats describes the size of the store.
type Stats struct {
	Blobs int   `json:"blobs"`
	Packs int   `json:"packs"`
	Bytes int64 `json:"bytes"`
}

func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Stats{Blobs: len(s.index), Packs: len(s.packs)}
	for _, p := range s.packs {
		st.Bytes += p.size
	}
	return st
}

// Lock takes the repository lock: shared for readers, exclusive for anything
// that adds or removes data. Waiting is bounded.
func (s *Store) Lock(exclusive bool, wait time.Duration) (func(), error) {
	l := flock.New(filepath.Join(s.Dir, "lock"))
	deadline := time.Now().Add(wait)
	for {
		var ok bool
		var err error
		if exclusive {
			ok, err = l.TryLock()
		} else {
			ok, err = l.TryRLock()
		}
		if err != nil {
			return nil, err
		}
		if ok {
			return func() { l.Close() }, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("another chunkback process is using this repository")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// GC removes blobs that are not in keep, rewriting packs that hold garbage and
// merging small ones. The caller holds the exclusive lock.
func (s *Store) GC(keep map[Hash]bool) (freed int64, err error) {
	s.clean()
	s.mu.RLock()
	// A delta needs its base, whether or not a snapshot still does.
	need := make(map[Hash]bool, len(keep))
	for h := range keep {
		for !h.IsZero() && !need[h] {
			l, ok := s.index[h]
			if !ok {
				s.mu.RUnlock()
				return 0, &DamagedError{h, errors.New("it is missing; nothing was removed")}
			}
			need[h] = true
			h = l.base
		}
	}
	type stat struct{ live, dead int64 }
	stats := map[*pack]*stat{}
	for _, p := range s.packs {
		stats[p] = &stat{}
	}
	for h, l := range s.index {
		if need[h] {
			stats[l.pack].live += int64(recHead+idxEntry) + int64(l.comp)
		}
	}
	rewrite := map[*pack]bool{}
	small := []*pack{}
	var before int64
	for p, st := range stats {
		before += p.size
		st.dead = p.size - st.live
		if st.dead > p.size/5 {
			rewrite[p] = true
		} else if p.size < packTarget/4 {
			small = append(small, p)
		}
	}
	if len(small) >= 16 {
		for _, p := range small {
			rewrite[p] = true
		}
	}
	type item struct {
		h Hash
		l loc
	}
	var move []item
	for h, l := range s.index {
		if need[h] && rewrite[l.pack] {
			move = append(move, item{h, l})
		}
	}
	s.mu.RUnlock()
	if len(rewrite) == 0 {
		return 0, nil
	}
	sort.Slice(move, func(i, j int) bool {
		a, b := move[i].l, move[j].l
		if a.pack != b.pack {
			return a.pack.name < b.pack.name
		}
		return a.off < b.off
	})
	w := s.NewWriter()
	defer w.Abort()
	for _, m := range move {
		f, err := s.file(m.l.pack)
		if err != nil {
			return 0, err
		}
		data := make([]byte, recHead+int(m.l.comp))
		if _, err := f.ReadAt(data, m.l.off); err != nil {
			return 0, err
		}
		// Check before copying: the old pack is about to be deleted.
		if _, err := s.record(m.h, m.l); err != nil {
			return 0, &DamagedError{m.h, err}
		}
		if err := w.append(m.h, m.l, data[recHead:]); err != nil {
			return 0, err
		}
	}
	w.mu.Lock()
	err = w.finish()
	w.done = nil // from here on the new packs stay
	w.mu.Unlock()
	if err != nil {
		return 0, err
	}
	syncDir(filepath.Join(s.Dir, "packs"))
	s.mu.Lock() // no reads while files go away
	for p := range rewrite {
		p.close()
		if e := os.Remove(filepath.Join(s.Dir, "packs", p.name)); err == nil {
			err = e
		}
	}
	if e := s.reload(); err == nil {
		err = e
	}
	s.mu.Unlock()
	s.cacheMu.Lock()
	s.cache, s.order, s.cached = map[Hash][]byte{}, nil, 0
	s.cacheMu.Unlock()
	if err != nil {
		return 0, err
	}
	return before - s.Stats().Bytes, nil
}

// clean removes temporary files left by a crash.
func (s *Store) clean() {
	m, _ := filepath.Glob(filepath.Join(s.Dir, "packs", "new-*.tmp"))
	for _, f := range m {
		os.Remove(f)
	}
}

// Verify reads back every blob and returns the damaged ones.
func (s *Store) Verify(progress func(done, total int)) map[Hash]error {
	s.mu.RLock()
	hs := make([]Hash, 0, len(s.index))
	for h := range s.index {
		hs = append(hs, h)
	}
	s.mu.RUnlock()
	bad := map[Hash]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	next := 0
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				i := next
				next++
				if progress != nil && i%1000 == 0 && i < len(hs) {
					progress(i, len(hs))
				}
				mu.Unlock()
				if i >= len(hs) {
					return
				}
				s.mu.RLock()
				_, err := s.get(hs[i], 0)
				s.mu.RUnlock()
				if err != nil {
					mu.Lock()
					bad[hs[i]] = err
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return bad
}

// Close releases open files.
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.packs {
		p.close()
	}
	s.dec.Close()
}

func writeAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, bytes.NewReader(b))
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	_ = os.Chmod(f.Name(), 0o644)
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // not supported on Windows, where rename is enough
		d.Close()
	}
}
