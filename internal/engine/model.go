// Package engine takes snapshots of worlds, compares them and restores them.
package engine

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/world"
)

type Hash = store.Hash

// Region is one region file in a snapshot. Its chunks are in the blob Tree.
type Region struct {
	Root string `json:"r,omitempty"`
	Dir  string `json:"d,omitempty"`
	Kind string `json:"k"`
	X    int    `json:"x"`
	Z    int    `json:"z"`
	Tree Hash   `json:"t"`
	N    int    `json:"n"`
}

func (r Region) Dim() string { return world.DimID(r.Dir) }

func (r Region) key() string {
	return fmt.Sprintf("%s|%s|%s|%d|%d", r.Root, r.Dir, r.Kind, r.X, r.Z)
}

// dimKey is the same wherever a version of the game keeps the dimension.
func (r Region) dimKey() string { return fmt.Sprintf("%s|%s|%d|%d", r.Dim(), r.Kind, r.X, r.Z) }

// File is any other file in a snapshot, stored in one or more parts.
type File struct {
	Root  string `json:"r,omitempty"`
	Path  string `json:"p"`
	Size  int64  `json:"s"`
	MTime int64  `json:"m"`
	Parts []Hash `json:"h"`
}

// Tree lists everything in a snapshot.
type Tree struct {
	Regions []Region `json:"regions"`
	Files   []File   `json:"files"`
}

// Site is a group of neighbouring chunks in which somebody built something.
type Site struct {
	Dim     string         `json:"dim"`
	Min     [3]int         `json:"min"`
	Max     [3]int         `json:"max"`
	Chunks  int            `json:"chunks"`
	Placed  map[string]int `json:"placed,omitempty"`
	Removed map[string]int `json:"removed,omitempty"`
	Players []string       `json:"players,omitempty"` // seen close by, which is not proof
}

func (s *Site) Count() (placed, removed int) {
	for _, n := range s.Placed {
		placed += n
	}
	for _, n := range s.Removed {
		removed += n
	}
	return
}

// Snapshot is the state of a world at one moment.
type Snapshot struct {
	ID       string         `json:"id"`
	Time     time.Time      `json:"time"`
	Reason   string         `json:"reason"` // manual, schedule, before-restore
	Label    string         `json:"label,omitempty"`
	Pinned   bool           `json:"pinned,omitempty"`
	World    world.Info     `json:"world"`
	Tree     Hash           `json:"tree"`
	Sites    Hash           `json:"sites"`
	Players  []world.Player `json:"players,omitempty"`
	Chunks   int            `json:"chunks"`
	Changed  int            `json:"changed"`
	NewChunk int            `json:"newChunks"`
	Placed   int            `json:"placed"`
	Removed  int            `json:"removed"`
	Bytes    int64          `json:"bytes"` // added to the repository
	Millis   int64          `json:"ms"`
	Problems []string       `json:"problems,omitempty"`

	stale  bool   // the server did not save first
	damage string // what is wrong with the file this was read from
}

// Slots is the content of one region file: which chunks it has, where their
// data is, and the values that were taken out of the data.
type Slots struct {
	Chunk     [anvil.Slots]Hash
	Surface   [anvil.Slots]Hash
	Time      [anvil.Slots]uint32
	Updated   [anvil.Slots]int64
	Inhabited [anvil.Slots]int64
}

func (s *Slots) encode() ([]byte, int) {
	var present [anvil.Slots / 8]byte
	n := 0
	for i := range s.Chunk {
		if !s.Chunk[i].IsZero() {
			present[i/8] |= 1 << (i % 8)
			n++
		}
	}
	b := make([]byte, 0, len(present)+n*52)
	b = append(b, present[:]...)
	each := func(f func(i int)) {
		for i := range s.Chunk {
			if !s.Chunk[i].IsZero() {
				f(i)
			}
		}
	}
	each(func(i int) { b = append(b, s.Chunk[i][:]...) })
	each(func(i int) { b = append(b, s.Surface[i][:]...) })
	each(func(i int) { b = binary.BigEndian.AppendUint32(b, s.Time[i]) })
	each(func(i int) { b = binary.BigEndian.AppendUint64(b, uint64(s.Updated[i])) })
	each(func(i int) { b = binary.BigEndian.AppendUint64(b, uint64(s.Inhabited[i])) })
	return b, n
}

func decodeSlots(b []byte) (*Slots, error) {
	const p = anvil.Slots / 8
	if len(b) < p {
		return nil, errors.New("damaged region entry")
	}
	var idx []int
	for i := range anvil.Slots {
		if b[i/8]>>(i%8)&1 == 1 {
			idx = append(idx, i)
		}
	}
	b = b[p:]
	n := len(idx)
	if len(b) != n*52 {
		return nil, errors.New("damaged region entry")
	}
	s := &Slots{}
	for k, i := range idx {
		copy(s.Chunk[i][:], b[k*16:])
		copy(s.Surface[i][:], b[(n+k)*16:])
		s.Time[i] = binary.BigEndian.Uint32(b[n*32+k*4:])
		s.Updated[i] = int64(binary.BigEndian.Uint64(b[n*36+k*8:]))
		s.Inhabited[i] = int64(binary.BigEndian.Uint64(b[n*44+k*8:]))
	}
	return s, nil
}

// List returns all snapshots, oldest first.
func (e *Engine) List() ([]*Snapshot, error) {
	out, _, err := e.list()
	return out, err
}

// list also returns the snapshots whose files are too damaged to be used.
func (e *Engine) list() (out []*Snapshot, lost map[string]error, err error) {
	ents, err := os.ReadDir(filepath.Join(e.Store.Dir, "snapshots"))
	if err != nil {
		return nil, nil, err
	}
	lost = map[string]error{}
	for _, en := range ents {
		id, ok := strings.CutSuffix(en.Name(), ".json")
		if !ok || strings.HasPrefix(id, ".") {
			continue
		}
		s, err := e.load(id)
		if os.IsNotExist(err) {
			continue // removed meanwhile
		}
		if err != nil {
			lost[id] = err
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, lost, nil
}

func validID(id string) bool {
	if id == "" || len(id) > 40 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func (e *Engine) load(id string) (*Snapshot, error) {
	if !validID(id) {
		return nil, fmt.Errorf("%q is not a snapshot id", id)
	}
	e.metaMu.Lock()
	defer e.metaMu.Unlock()
	p := filepath.Join(e.Store.Dir, "snapshots", id+".json")
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if m, ok := e.meta[id]; ok && m.mtime.Equal(st.ModTime()) && m.size == st.Size() {
		return m.snap, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	s, err := decodeSnapshot(id, b)
	if err != nil {
		return nil, err
	}
	if s.damage != "" { // some of the hashes may be wrong
		if !e.Store.Has(s.Tree) {
			return nil, errors.New("the file is damaged")
		}
		if !e.Store.Has(s.Sites) {
			s.Sites = Hash{}
		}
	}
	e.meta[id] = cachedMeta{s, st.ModTime(), st.Size()}
	return s, nil
}

const sumMark = ",\n \"sum\": \""

// encodeSnapshot writes JSON whose last field is a checksum of all before it.
func encodeSnapshot(s *Snapshot) ([]byte, error) {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return nil, err
	}
	b = b[:len(b)-2]
	return append(b, sumMark+store.Sum(b).String()+"\"\n}"...), nil
}

var treeRe = regexp.MustCompile(`"tree": "([0-9a-f]{32})"`)

// decodeSnapshot reads what encodeSnapshot wrote. From a damaged file it gets
// what it can: the data of the snapshot is still there, and must not be thrown
// away because a label is unreadable.
func decodeSnapshot(id string, b []byte) (*Snapshot, error) {
	s := &Snapshot{}
	err := json.Unmarshal(b, s)
	if i := bytes.LastIndex(b, []byte(sumMark)); i < 0 {
		s.damage = "the checksum is missing"
	} else if string(b[i+len(sumMark):]) != store.Sum(b[:i]).String()+"\"\n}" {
		s.damage = "it does not match its checksum"
	}
	if err == nil && s.ID == id && (s.damage == "" || !bytes.Contains(b, []byte(`"sum"`))) {
		return s, nil
	}
	if s.damage == "" {
		s.damage = "it is not a snapshot"
	}
	if err != nil {
		m := treeRe.FindSubmatch(b)
		if m == nil {
			return nil, errors.New("the file is damaged")
		}
		s = &Snapshot{damage: "it cannot be read completely"}
		_ = s.Tree.UnmarshalText(m[1])
	}
	t, err := time.Parse(idFormat, id)
	if err != nil {
		return nil, errors.New("the file is damaged")
	}
	// Pinned, because it may have been.
	s.ID, s.Time, s.Pinned = id, t, true
	s.Problems = append(s.Problems, "the description of this snapshot is damaged")
	return s, nil
}

const idFormat = "20060102-150405"

func (e *Engine) save(s *Snapshot) error {
	b, err := encodeSnapshot(s)
	if err != nil {
		return err
	}
	return anvil.WriteFileAtomic(filepath.Join(e.Store.Dir, "snapshots", s.ID+".json"), b, 0o644)
}

// Find resolves an id, "latest", or a time: the last snapshot at or before it.
// Times can be absolute, like "2026-12-24 18:00", or ages, like "3h" or "2d".
func (e *Engine) Find(ref string) (*Snapshot, error) {
	if validID(ref) && len(ref) >= 15 && !strings.Contains(ref[:8], "-") {
		s, err := e.load(ref)
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("there is no snapshot %s", ref)
		}
		return s, err
	}
	all, err := e.List()
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, errors.New("there are no snapshots yet")
	}
	if ref == "" || ref == "latest" {
		return all[len(all)-1], nil
	}
	t, err := ParseTime(ref, time.Now())
	if err != nil {
		return nil, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].Time.After(t) {
			return all[i], nil
		}
	}
	return nil, fmt.Errorf("the oldest snapshot is from %s, after %s", all[0].Time.Local().Format("2006-01-02 15:04"), t.Local().Format("2006-01-02 15:04"))
}

// ParseTime reads an age such as 90m, 3h, 2d or 1w, or a local date and time.
func ParseTime(s string, now time.Time) (time.Time, error) {
	if d, err := ParseAge(s); err == nil {
		return now.Add(-d), nil
	}
	for _, f := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02", time.RFC3339} {
		if t, err := time.ParseInLocation(f, s, now.Location()); err == nil {
			if f == "2006-01-02" {
				t = t.AddDate(0, 0, 1).Add(-time.Second) // the end of that day
			}
			return t, nil
		}
	}
	if t, err := time.ParseInLocation("15:04", s, now.Location()); err == nil {
		t = time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if t.After(now) {
			t = t.AddDate(0, 0, -1)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a snapshot id, a time like \"2026-12-24 18:00\" or an age like 3h or 2d", s)
}

// ParseAge is time.ParseDuration with days and weeks.
func ParseAge(s string) (time.Duration, error) {
	unit := time.Duration(0)
	if strings.HasSuffix(s, "d") {
		unit = 24 * time.Hour
	} else if strings.HasSuffix(s, "w") {
		unit = 7 * 24 * time.Hour
	}
	if unit > 0 {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n < 0 || n > 36500 || fmt.Sprint(n) != s[:len(s)-1] {
			return 0, fmt.Errorf("bad age %q", s)
		}
		return time.Duration(n) * unit, nil
	}
	d, err := time.ParseDuration(s)
	if err == nil && d < 0 {
		err = fmt.Errorf("bad age %q", s)
	}
	return d, err
}

// TreeOf loads the file list of a snapshot.
func (e *Engine) TreeOf(s *Snapshot) (*Tree, error) {
	b, err := e.Store.Get(s.Tree)
	if err != nil {
		return nil, err
	}
	t := &Tree{}
	if err := json.Unmarshal(b, t); err != nil {
		return nil, err
	}
	ok := func(root, dir string) bool {
		return (root == "" || root == "_nether" || root == "_the_end") && (dir == "" || filepath.IsLocal(filepath.FromSlash(dir)))
	}
	for _, r := range t.Regions {
		if !ok(r.Root, r.Dir) || !slices.Contains(world.Kinds, r.Kind) {
			return nil, fmt.Errorf("unsafe path %q in the snapshot", r.Root+"/"+r.Dir+"/"+r.Kind)
		}
	}
	for _, f := range t.Files {
		if !ok(f.Root, f.Path) || f.Path == "" {
			return nil, fmt.Errorf("unsafe path %q in the snapshot", f.Root+"/"+f.Path)
		}
	}
	return t, nil
}

func (e *Engine) slots(h Hash) (*Slots, error) {
	e.slotMu.Lock()
	s, ok := e.slotCache[h]
	e.slotMu.Unlock()
	if ok {
		return s, nil
	}
	b, err := e.Store.Get(h)
	if err != nil {
		return nil, err
	}
	if s, err = decodeSlots(b); err != nil {
		return nil, err
	}
	e.slotMu.Lock()
	if len(e.slotCache) > 256 {
		clear(e.slotCache)
	}
	e.slotCache[h] = s
	e.slotMu.Unlock()
	return s, nil
}

// SitesOf returns what changed between a snapshot and the one before it.
func (e *Engine) SitesOf(s *Snapshot) ([]Site, error) {
	if s.Sites.IsZero() {
		return nil, nil
	}
	b, err := e.Store.Get(s.Sites)
	if err != nil {
		return nil, err
	}
	var out []Site
	err = json.Unmarshal(b, &out)
	return out, err
}

// ReadFile returns the content of a plain file in a snapshot.
func (e *Engine) ReadFile(f *File) ([]byte, error) {
	if len(f.Parts) == 1 {
		return e.Store.Get(f.Parts[0])
	}
	var b bytes.Buffer
	for _, h := range f.Parts {
		p, err := e.Store.Get(h)
		if err != nil {
			return nil, err
		}
		b.Write(p)
	}
	return b.Bytes(), nil
}
