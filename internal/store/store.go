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
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/klauspost/compress/zstd"

	"github.com/kubaleroy/chunkback/internal/share"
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
	mu   sync.Mutex
	f    *os.File
	bad  string // what is wrong with the file itself, not with one blob
}

// Store is an open repository.
type Store struct {
	Dir string

	mu    sync.RWMutex
	index map[Hash]loc
	packs map[string]*pack

	badMu sync.Mutex
	bad   map[Hash]bool // known to be damaged; written again when seen again

	openMu sync.Mutex
	open   []*pack // oldest first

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
		if unfinished(dir, ents) {
			return create(dir)
		}
		return fmt.Errorf("%s is not empty and is not a chunkback repository", dir)
	}
	return create(dir)
}

var folders = []string{"packs", "snapshots", "cache"}

// unfinished reports whether dir is what a crash during Init leaves behind.
func unfinished(dir string, ents []os.DirEntry) bool {
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		if !slices.Contains(folders, e.Name()) {
			return false
		}
		if in, err := os.ReadDir(filepath.Join(dir, e.Name())); err != nil || len(in) > 0 {
			return false
		}
	}
	return true
}

func create(dir string) error {
	for _, d := range folders {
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
	s := &Store{Dir: dir, cache: map[Hash][]byte{}, bad: map[Hash]bool{}}
	s.loadDamaged()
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
	_, err := s.reload()
	return err
}

func (s *Store) reload() (changed bool, err error) {
	for try := 0; ; try++ {
		changed, err = s.reloadOnce()
		if !os.IsNotExist(err) || try == 10 {
			return changed, err
		}
		time.Sleep(10 * time.Millisecond) // another process is cleaning up
	}
}

func (s *Store) reloadOnce() (changed bool, err error) {
	ents, err := os.ReadDir(filepath.Join(s.Dir, "packs"))
	if err != nil {
		return false, err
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
		return false, nil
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
		if err := s.loadPack(p, index); err != nil {
			return false, fmt.Errorf("pack %s: %w", n, err)
		}
		packs[n] = p
	}
	dropOrphans(index)
	for n, p := range s.packs {
		if packs[n] == nil {
			p.close()
		}
	}
	s.index, s.packs = index, packs
	return true, nil
}

// dropOrphans forgets deltas without a base. They are garbage that was not
// worth rewriting a pack for, and must not pass for stored data.
func dropOrphans(index map[Hash]loc) {
	whole := make(map[Hash]bool, len(index)) // known to end in a full blob, or not
	var chain []Hash
	for h := range index {
		chain = chain[:0]
		ok := false
		for {
			l, there := index[h]
			if known, seen := whole[h]; seen || !there {
				ok = known
				break
			}
			chain = append(chain, h)
			if l.kind == kindFull {
				ok = true
				break
			}
			whole[h] = false // a circle would end here
			h = l.base
		}
		for _, c := range chain {
			whole[c] = ok
		}
	}
	for h, ok := range whole {
		if !ok {
			delete(index, h)
		}
	}
}

func (p *pack) close() {
	p.mu.Lock()
	if p.f != nil {
		p.f.Close()
		p.f = nil
	}
	p.mu.Unlock()
}

const maxOpen = 64

// readAt reads from a pack, opening it if needed.
func (s *Store) readAt(p *pack, b []byte, off int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.f == nil {
		f, err := share.Open(filepath.Join(s.Dir, "packs", p.name))
		if err != nil {
			return err
		}
		p.f = f
		s.openMu.Lock()
		s.open = append(s.open, p)
		if len(s.open) > maxOpen {
			if old := s.open[0]; old != p && old.mu.TryLock() {
				if old.f != nil {
					old.f.Close()
					old.f = nil
				}
				old.mu.Unlock()
				s.open = s.open[1:]
			}
		}
		s.openMu.Unlock()
	}
	_, err := p.f.ReadAt(b, off)
	return err
}

// loadPack adds a pack to the index. If the pack's own index is damaged, the
// records that can still be found in it are used.
func (s *Store) loadPack(p *pack, into map[Hash]loc) error {
	found := map[Hash]loc{}
	err := s.loadIndex(p, found)
	var pe *os.PathError
	if errors.As(err, &pe) {
		return err // it could not be read at all; that may be temporary
	}
	if err != nil {
		p.bad = err.Error()
		clear(found)
		if err := s.scan(p, found); err != nil {
			return err
		}
		p.bad += fmt.Sprintf("; %d pieces of data in it were found and can still be used", len(found))
	}
	for h, l := range found {
		if _, dup := into[h]; !dup || l.kind == kindFull {
			into[h] = l
		}
	}
	return nil
}

// scan rebuilds the index of a pack from its records, as far as they go.
func (s *Store) scan(p *pack, into map[Hash]loc) error {
	f, err := share.Open(filepath.Join(s.Dir, "packs", p.name))
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	if _, err := r.Discard(len(packMagic)); err != nil {
		return nil
	}
	head := make([]byte, recHead)
	for off := int64(len(packMagic)); ; {
		if _, err := io.ReadFull(r, head); err != nil {
			return nil
		}
		h, l := parseHead(head)
		l.pack, l.off = p, off
		if l.kind > kindDelta || l.raw > maxBlob || off+recHead+int64(l.comp) > p.size {
			return nil // the index starts here, or something unreadable
		}
		data := make([]byte, l.comp)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil
		}
		if l.kind == kindDelta {
			l.chain = 1 // the real length is not known here
			if b, ok := into[l.base]; ok {
				l.chain = min(b.chain+1, maxChain)
			}
		}
		if _, err := s.dec.DecodeAll(data, nil); err == nil {
			into[h] = l
		}
		off += recHead + int64(l.comp)
	}
}

func parseHead(b []byte) (h Hash, l loc) {
	l.kind = b[0]
	copy(h[:], b[1:])
	copy(l.base[:], b[17:])
	l.raw = binary.BigEndian.Uint32(b[33:])
	l.comp = binary.BigEndian.Uint32(b[37:])
	return h, l
}

func (l loc) appendHead(b []byte, h Hash) []byte {
	b = append(b, l.kind)
	b = append(b, h[:]...)
	b = append(b, l.base[:]...)
	b = binary.BigEndian.AppendUint32(b, l.raw)
	return binary.BigEndian.AppendUint32(b, l.comp)
}

// Footer: entries, sha256 of the entries, u32 count, idxMagic.
const footTail = 32 + 4 + 8

func (s *Store) loadIndex(p *pack, into map[Hash]loc) error {
	f, err := share.Open(filepath.Join(s.Dir, "packs", p.name))
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	p.size, p.bad = st.Size(), ""
	if p.size < int64(len(packMagic)+footTail) {
		return errors.New("file is cut off")
	}
	magic := make([]byte, len(packMagic))
	if _, err := f.ReadAt(magic, 0); err != nil {
		return err
	}
	if string(magic) != packMagic {
		p.bad = "its first bytes are damaged"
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
	for ; len(b) > 0; b = b[idxEntry:] {
		h, l := parseHead(b)
		l.pack = p
		l.off = int64(binary.BigEndian.Uint64(b[41:]))
		l.chain = uint8(l.off >> 56)
		l.off &= 1<<56 - 1
		into[h] = l
	}
	return nil
}

func (s *Store) damagedPath() string { return filepath.Join(s.Dir, "cache", "damaged") }

func (s *Store) loadDamaged() {
	b, _ := os.ReadFile(s.damagedPath())
	for _, l := range strings.Fields(string(b)) {
		var h Hash
		if h.UnmarshalText([]byte(l)) == nil {
			s.bad[h] = true
		}
	}
}

// saveDamaged tells other processes, now and later, what not to rely on.
func (s *Store) saveDamaged() {
	s.badMu.Lock()
	defer s.badMu.Unlock()
	if len(s.bad) == 0 {
		os.Remove(s.damagedPath())
		return
	}
	var b strings.Builder
	for h := range s.bad {
		b.WriteString(h.String() + "\n")
	}
	_ = writeAtomic(s.damagedPath(), []byte(b.String()))
}

// Unneeded lists the damaged packs that hold nothing keep needs.
func (s *Store) Unneeded(keep map[Hash]bool) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	needed := map[*pack]bool{}
	for h := range keep {
		for l, ok := s.index[h]; ok; l, ok = s.index[l.base] {
			needed[l.pack] = true
			if l.kind == kindFull {
				break
			}
		}
	}
	var out []string
	for _, p := range s.packs {
		if p.bad != "" && !needed[p] {
			out = append(out, "packs/"+p.name)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Store) isBad(h Hash) bool {
	s.badMu.Lock()
	defer s.badMu.Unlock()
	return s.bad[h]
}

// Damaged lists pack files that are damaged as a whole.
func (s *Store) Damaged() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, p := range s.packs {
		if p.bad != "" {
			out = append(out, fmt.Sprintf("packs/%s: %s", p.name, p.bad))
		}
	}
	sort.Strings(out)
	return out
}

// Has reports whether a blob is stored and not known to be damaged.
func (s *Store) Has(h Hash) bool {
	s.mu.RLock()
	_, ok := s.index[h]
	s.mu.RUnlock()
	return ok && !s.isBad(h)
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
	b, err := s.get(h, 0, nil)
	s.mu.RUnlock()
	if err != nil { // perhaps another process added or replaced packs
		s.mu.Lock()
		changed, _ := s.reload()
		s.mu.Unlock()
		if changed {
			s.mu.RLock()
			b, err = s.get(h, 0, nil)
			s.mu.RUnlock()
		}
	}
	if err != nil {
		s.badMu.Lock()
		s.bad[h] = true
		s.badMu.Unlock()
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

// get reads a blob from disk. bases, if set, keeps deltas' bases at hand.
func (s *Store) get(h Hash, depth int, bases *recent) ([]byte, error) {
	if depth > 0 && bases != nil {
		if b := bases.get(h); b != nil {
			return b, nil
		}
	}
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
		base, err := s.get(l.base, depth+1, bases)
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
	if bases != nil {
		bases.put(h, body)
	}
	return body, nil
}

func (s *Store) record(h Hash, l loc) ([]byte, error) {
	if l.off+recHead+int64(l.comp) > l.pack.size {
		return nil, errors.New("it lies past the end of its pack")
	}
	b := make([]byte, recHead+int(l.comp))
	if err := s.readAt(l.pack, b, l.off); err != nil {
		return nil, err
	}
	if !bytes.Equal(b[:recHead], l.appendHead(nil, h)) {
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
	if !base.IsZero() && base != h && len(full) > 200 && !w.s.isBad(h) { // a replacement stands alone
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
	head := l.appendHead(make([]byte, 0, idxEntry), h)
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
	name := fmt.Sprintf("%s-%x.pack", w.s.nextStamp(), rnd)
	if err := os.Rename(f.Name(), filepath.Join(w.s.Dir, "packs", name)); err != nil {
		os.Remove(f.Name())
		return err
	}
	w.done = append(w.done, &pack{name: name})
	return nil
}

const stamp = "20060102T150405.000000"

// nextStamp is the time, or a bit after the newest pack if the clock went
// back: of two copies of a blob, the one in the last pack counts.
func (s *Store) nextStamp() string {
	now := time.Now().UTC().Truncate(time.Microsecond)
	ents, _ := os.ReadDir(filepath.Join(s.Dir, "packs"))
	for _, e := range ents {
		if n := e.Name(); strings.HasSuffix(n, ".pack") && len(n) > len(stamp) {
			if t, err := time.Parse(stamp, n[:len(stamp)]); err == nil && !t.Before(now) {
				now = t.Add(time.Microsecond)
			}
		}
	}
	return now.Format(stamp)
}

// Commit makes everything written so far durable and visible.
func (w *Writer) Commit() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.finish(); err != nil {
		return err
	}
	SyncDir(filepath.Join(w.s.Dir, "packs"))
	if err := w.show(); err != nil {
		return err
	}
	w.s.badMu.Lock()
	healed := false
	for h := range w.added {
		healed = healed || w.s.bad[h]
		delete(w.s.bad, h)
	}
	w.s.badMu.Unlock()
	if healed {
		w.s.saveDamaged()
	}
	w.added = map[Hash]loc{}
	return nil
}

func (w *Writer) show() error {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	for _, p := range w.done {
		if err := w.s.loadPack(p, w.s.index); err != nil {
			return err
		}
		if p.bad != "" {
			return fmt.Errorf("pack %s did not reach the disk intact: %s", p.name, p.bad)
		}
		if old := w.s.packs[p.name]; old != nil {
			old.close()
		}
		w.s.packs[p.name] = p
	}
	w.done = nil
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
	if len(w.done) > 0 {
		w.done = nil
		_ = w.s.Reload() // a reader may have come across them already
	}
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
			if !exclusive && errors.Is(err, syscall.EROFS) {
				return func() {}, nil // nobody can write here
			}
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
	s.Clean()
	s.mu.RLock()
	// A delta needs its base, whether or not a snapshot still does.
	need := make(map[Hash]bool, len(keep))
	for h := range keep {
		for !h.IsZero() && !need[h] {
			l, ok := s.index[h]
			if !ok {
				s.mu.RUnlock()
				return 0, &DamagedError{h, errors.New("it is missing; nothing was cleaned up")}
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
		if p.bad != "" { // somebody may still want to rescue what is in it
			continue
		}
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
	defer func() {
		s.mu.Lock()
		if _, e := s.reload(); err == nil {
			err = e
		}
		s.mu.Unlock()
		s.cacheMu.Lock()
		s.cache, s.order, s.cached = map[Hash][]byte{}, nil, 0
		s.cacheMu.Unlock()
		freed = before - s.Stats().Bytes
	}()
	remove := func(ps []*pack) error {
		s.mu.Lock() // no reads while files go away
		defer s.mu.Unlock()
		for _, p := range ps {
			p.close()
			if err := os.Remove(filepath.Join(s.Dir, "packs", p.name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	}
	// Packs with nothing left in them go first, because the disk may be full.
	var empty []*pack
	for p := range rewrite {
		if stats[p].live == 0 {
			empty = append(empty, p)
		}
	}
	if err := remove(empty); err != nil {
		return 0, err
	}
	gone := map[*pack]bool{}
	rewriteAll := func(tight bool) error {
		w := s.NewWriter()
		defer w.Abort()
		var moved []*pack
		flushed := int64(0)
		flush := func() error {
			w.mu.Lock()
			err := w.finish()
			w.mu.Unlock()
			if err != nil {
				return err
			}
			SyncDir(filepath.Join(s.Dir, "packs"))
			if err := w.show(); err != nil { // from here on the new packs stay
				return err
			}
			for _, p := range moved {
				gone[p] = true
			}
			flushed = w.Bytes
			err = remove(moved)
			moved = nil
			return err
		}
		for i := 0; i < len(move); {
			p, intact := move[i].l.pack, true
			for ; i < len(move) && move[i].l.pack == p; i++ {
				if gone[p] {
					continue
				}
				m := move[i]
				// Check before copying: the old pack is about to be deleted.
				if _, err := s.record(m.h, m.l); err != nil {
					intact = false // leave this pack as it is
					continue
				}
				data := make([]byte, m.l.comp)
				if err := s.readAt(p, data, m.l.off+recHead); err != nil {
					return err
				}
				if err := w.append(m.h, m.l, data); err != nil {
					return err
				}
			}
			if intact && !gone[p] {
				moved = append(moved, p)
			}
			if tight || w.Bytes-flushed >= packTarget {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return flush()
	}
	if err := rewriteAll(false); err != nil {
		// With a full disk, one pack at a time may still work. Those with the
		// least to copy go first.
		sort.SliceStable(move, func(i, j int) bool {
			a, b := move[i].l.pack, move[j].l.pack
			if stats[a].live != stats[b].live {
				return stats[a].live < stats[b].live
			}
			return a.name < b.name
		})
		return 0, rewriteAll(true)
	}
	return 0, nil
}

// Clean removes temporary files left by a crash. The caller holds the
// exclusive lock.
func (s *Store) Clean() {
	for _, g := range []string{"packs/new-*.tmp", "snapshots/.chunkback-*.tmp", "cache/.tmp-*", "cache/state-*.tmp"} {
		m, _ := filepath.Glob(filepath.Join(s.Dir, g))
		for _, f := range m {
			os.Remove(f)
		}
	}
}

// Verify reads back every blob and returns the damaged ones.
func (s *Store) Verify(progress func(done, total int)) map[Hash]error {
	s.mu.RLock()
	hs := make([]Hash, 0, len(s.index))
	for h := range s.index {
		hs = append(hs, h)
	}
	sort.Slice(hs, func(i, j int) bool { // the order on disk
		a, b := s.index[hs[i]], s.index[hs[j]]
		if a.pack != b.pack {
			return a.pack.name < b.pack.name
		}
		return a.off < b.off
	})
	s.mu.RUnlock()
	bases := &recent{m: map[Hash][]byte{}}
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
				_, err := s.get(hs[i], 0, bases)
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
	s.badMu.Lock()
	s.bad = map[Hash]bool{}
	for h := range bad {
		s.bad[h] = true
	}
	s.badMu.Unlock()
	s.saveDamaged()
	return bad
}

// recent keeps the last blobs that were read and found intact.
type recent struct {
	mu    sync.Mutex
	m     map[Hash][]byte
	order []Hash
	size  int
}

func (r *recent) get(h Hash) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.m[h]
}

func (r *recent) put(h Hash, b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m[h] != nil {
		return
	}
	r.m[h] = b
	r.order = append(r.order, h)
	for r.size += len(b); r.size > cacheMax && len(r.order) > 1; r.order = r.order[1:] {
		r.size -= len(r.m[r.order[0]])
		delete(r.m, r.order[0])
	}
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
	SyncDir(filepath.Dir(path))
	return nil
}

// SyncDir makes renames and removals in a folder durable.
func SyncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // not supported on Windows, where rename is enough
		d.Close()
	}
}
