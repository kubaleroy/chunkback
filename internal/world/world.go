// Package world understands how Minecraft lays out a world on disk.
package world

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/nbt"
)

// Root is a folder that belongs to the world. Key is "" for the world itself,
// or "_nether" and "_the_end" for the separate folders of Bukkit and Paper.
type Root struct {
	Key string
	Dir string
}

// World is a world on disk.
type World struct {
	Dir   string
	Roots []Root
}

// Open checks that dir holds a Java Edition world.
func Open(dir string) (*World, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	link := dir
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if err := statLevel(dir); err != nil {
		if _, err2 := os.Stat(filepath.Join(dir, "world", "level.dat")); err2 == nil {
			return nil, fmt.Errorf("%s has no level.dat; did you mean %s?", dir, filepath.Join(dir, "world"))
		}
		return nil, fmt.Errorf("%s is not a Minecraft Java world: %w", dir, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "db", "CURRENT")); err == nil {
		return nil, fmt.Errorf("%s is a Bedrock Edition world, which chunkback does not support", dir)
	}
	w := &World{Dir: dir, Roots: []Root{{"", dir}}}
	for key, dim := range map[string]string{"_nether": "DIM-1", "_the_end": "DIM1"} {
		// Left over from before an update moved the dimension into the world.
		if _, err := os.Stat(filepath.Join(dir, "dimensions", "minecraft", "the"+strings.TrimPrefix(key, "_the"), "region")); err == nil {
			continue
		}
		for _, d := range []string{link + key, dir + key} { // next to the link, or to what it points to
			if st, err := os.Stat(filepath.Join(d, dim)); err == nil && st.IsDir() {
				if r, err := filepath.EvalSymlinks(d); err == nil {
					d = r
				}
				w.Roots = append(w.Roots, Root{key, d})
				break
			}
		}
	}
	sort.Slice(w.Roots, func(i, j int) bool { return w.Roots[i].Key < w.Roots[j].Key })
	return w, nil
}

// statLevel looks for level.dat. The game replaces it by renaming twice, so it
// may be missing for a moment.
func statLevel(dir string) error {
	for try := 0; ; try++ {
		_, err := os.Stat(filepath.Join(dir, "level.dat"))
		if err == nil || try == 20 {
			return err
		}
		if _, err2 := os.Stat(filepath.Join(dir, "level.dat_old")); err2 != nil {
			_, err = os.Stat(filepath.Join(dir, "level.dat")) // back between the two looks?
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// RootDir returns the folder for a root key.
func (w *World) RootDir(key string) string {
	for _, r := range w.Roots {
		if r.Key == key {
			return r.Dir
		}
	}
	return w.Dir + key
}

// DimID names the dimension stored in a folder relative to its root.
func DimID(rel string) string {
	switch rel {
	case "":
		return "minecraft:overworld"
	case "DIM-1":
		return "minecraft:the_nether"
	case "DIM1":
		return "minecraft:the_end"
	}
	if p, ok := strings.CutPrefix(rel, "dimensions/"); ok {
		if ns, name, ok := strings.Cut(p, "/"); ok {
			return ns + ":" + name
		}
	}
	return rel
}

// Kinds of region folders.
var Kinds = []string{"region", "entities", "poi"}

// RegionFile is a region file found in the world.
type RegionFile struct {
	Root, Dir, Kind string // Dir is the dimension folder, slash separated
	X, Z            int
	Path            string
}

func (r RegionFile) Dim() string { return DimID(r.Dir) }

// PlainFile is any other file.
type PlainFile struct {
	Root, Rel, Path string
}

// Unread is a file or folder that could not be looked at.
type Unread struct {
	Root, Rel string
	Err       error
}

// Found is what a world consists of.
type Found struct {
	Regions []RegionFile
	Files   []PlainFile
	Unread  []Unread
	Links   []string // symbolic links that were followed
	Renamed []string // names that are not valid text and are kept in another form
}

// Scan lists the files of the world, following symbolic links. skip decides on
// paths relative to a root.
func (w *World) Scan(skip func(rel string) bool) (*Found, error) {
	f := &Found{}
	for _, r := range w.Roots {
		real, err := filepath.EvalSymlinks(r.Dir)
		if err == nil {
			err = f.walk(r, r.Dir, "", []string{real}, skip)
		}
		if err != nil {
			return nil, err
		}
	}
	return f, nil
}

// walk lists a folder. up has the real paths of the folders that links were
// followed to on the way here, and of the root.
func (f *Found) walk(r Root, top, prefix string, up []string, skip func(rel string) bool) error {
	return filepath.WalkDir(top, func(p string, d os.DirEntry, err error) error {
		rel, _ := filepath.Rel(top, p)
		rel = path.Join(prefix, filepath.ToSlash(rel))
		if rel == "." {
			return err // the root itself has to be readable
		}
		if !utf8.ValidString(rel) {
			rel = strings.ToValidUTF8(rel, "\uFFFD")
			if len(f.Renamed) < 20 {
				f.Renamed = append(f.Renamed, rel)
			}
		}
		if p == top && err == nil {
			return nil // a link that was followed, checked before
		}
		if err != nil {
			if !os.IsNotExist(err) { // else deleted while we were looking
				f.Unread = append(f.Unread, Unread{r.Key, rel, err})
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if skip != nil && skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dir, regular := d.IsDir(), d.Type().IsRegular()
		link := d.Type()&os.ModeSymlink != 0
		if link {
			st, err := os.Stat(p)
			if err != nil {
				f.Unread = append(f.Unread, Unread{r.Key, rel, err})
				return nil
			}
			dir, regular = st.IsDir(), st.Mode().IsRegular()
		}
		if dir {
			if _, err := os.Stat(filepath.Join(p, "chunkback.json")); err == nil { // our own repository
				if link {
					return nil
				}
				return filepath.SkipDir
			}
			if link {
				return f.follow(r, p, rel, up, skip)
			}
			return nil
		}
		name := path.Base(rel)
		if !regular || name == "session.lock" || strings.HasPrefix(name, ".chunkback-") || strings.HasSuffix(name, ".tmp") {
			return nil
		}
		in := path.Dir(rel)
		kind := path.Base(in)
		if kind == "region" || kind == "entities" || kind == "poi" {
			if x, z, ok := anvil.ParseName(name); ok {
				dim := path.Dir(in)
				if dim == "." {
					dim = ""
				}
				f.Regions = append(f.Regions, RegionFile{r.Key, dim, kind, x, z, p})
				return nil
			}
			if strings.HasSuffix(name, ".mcc") {
				return nil // read through its region file
			}
		}
		f.Files = append(f.Files, PlainFile{r.Key, rel, p})
		return nil
	})
}

func (f *Found) follow(r Root, p, rel string, up []string, skip func(rel string) bool) error {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		f.Unread = append(f.Unread, Unread{r.Key, rel, err})
		return nil
	}
	here, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		here = filepath.Dir(p)
	}
	for _, u := range append([]string{here}, up...) {
		if u == real || strings.HasPrefix(u, strings.TrimSuffix(real, string(filepath.Separator))+string(filepath.Separator)) {
			return nil // it leads back to where we came from
		}
	}
	f.Links = append(f.Links, p)
	return f.walk(r, real, rel, append(up[:len(up):len(up)], real), skip)
}

// Info is what level.dat says about the world.
type Info struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	DataVersion int    `json:"dataVersion"`
}

// Gunzip decompresses data if it is gzipped and returns it unchanged if not.
func Gunzip(b []byte) ([]byte, error) {
	if len(b) < 2 || b[0] != 0x1f || b[1] != 0x8b {
		return b, nil
	}
	g, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(g, 256<<20))
}

// ParseDat reads a .dat file.
func ParseDat(b []byte) (nbt.Compound, error) {
	b, err := Gunzip(b)
	if err != nil {
		return nil, err
	}
	d, err := nbt.Decode(b)
	if err != nil {
		return nil, err
	}
	return d.Root, nil
}

// ParseLevel reads level.dat.
func ParseLevel(b []byte) (Info, error) {
	c, err := ParseDat(b)
	if err != nil {
		return Info{}, err
	}
	d := c.Sub("Data", "data")
	if d == nil {
		d = c
	}
	i := Info{Name: d.Str("LevelName", "level_name"), DataVersion: d.Int("DataVersion")}
	if i.DataVersion == 0 {
		i.DataVersion = c.Int("DataVersion")
	}
	if v := d.Sub("Version", "version"); v != nil {
		i.Version = v.Str("Name", "name")
		if i.DataVersion == 0 {
			i.DataVersion = v.Int("Id", "id")
		}
	}
	return i, nil
}

// Player is where a player was when their file was last saved.
type Player struct {
	UUID string  `json:"uuid"`
	Name string  `json:"name,omitempty"`
	Dim  string  `json:"dim"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Z    float64 `json:"z"`
	Seen int64   `json:"seen"` // when the file was last written, Unix seconds
}

// PlayerUUID returns the UUID if rel is the path of a player's data file,
// which moved from playerdata/ to players/data/ in 26.1.
func PlayerUUID(rel string) (string, bool) {
	dir, file := path.Split(rel)
	if dir != "playerdata/" && dir != "players/data/" {
		return "", false
	}
	id, ok := strings.CutSuffix(file, ".dat")
	return id, ok && len(id) == 36
}

// ParsePlayer reads the position out of a player's data.
func ParsePlayer(c nbt.Compound) (p Player, ok bool) {
	pos := c.Items("Pos", "pos")
	if len(pos) != 3 {
		return p, false
	}
	x, a := nbt.Unwrap(pos[0]).(float64)
	y, b := nbt.Unwrap(pos[1]).(float64)
	z, d := nbt.Unwrap(pos[2]).(float64)
	if !a || !b || !d {
		return p, false
	}
	p.X, p.Y, p.Z = x, y, z
	if p.Dim = c.Str("Dimension", "dimension"); p.Dim == "" {
		p.Dim = map[int]string{0: "minecraft:overworld", -1: "minecraft:the_nether", 1: "minecraft:the_end"}[c.Int("Dimension")]
	}
	if bk := c.Sub("bukkit"); bk != nil {
		p.Name = bk.Str("lastKnownName")
	}
	return p, true
}

// Names reads the server's usercache.json, which sits next to the world.
func (w *World) Names() map[string]string {
	out := map[string]string{}
	var list []struct{ Name, UUID string }
	for _, dir := range []string{filepath.Dir(w.Dir), w.Dir} {
		if b, err := os.ReadFile(filepath.Join(dir, "usercache.json")); err == nil && json.Unmarshal(b, &list) == nil {
			for _, e := range list {
				out[strings.ToLower(e.UUID)] = e.Name
			}
			break
		}
	}
	return out
}

// held are the session locks this process has. Closing any descriptor of a file
// drops all of the process's POSIX locks on it, so a held one is never opened again.
var (
	heldMu sync.Mutex
	held   = map[string]bool{}
)

// InUse reports whether a running game or server has the world open.
func (w *World) InUse() (bool, error) {
	heldMu.Lock()
	defer heldMu.Unlock()
	return w.inUse()
}

func (w *World) inUse() (bool, error) {
	p := filepath.Join(w.Dir, "session.lock")
	if _, err := os.Stat(p); os.IsNotExist(err) || held[p] {
		return false, nil
	}
	if used, err := lockedByOther(p); used || err != nil {
		return used, err
	}
	// From 1.16 on, the file has a snowman in it and is locked. Before that it
	// has a time stamp, and nothing shows whether the server still runs.
	if b, err := os.ReadFile(p); err != nil {
		return false, err
	} else if len(b) == 8 && string(b[:3]) != "☃" {
		return false, ErrNoLock
	}
	return false, nil
}

// Hold takes the world's session lock, so that no server can start on it while
// it is being changed. It fails if one is running.
func (w *World) Hold() (release func(), err error) {
	heldMu.Lock()
	defer heldMu.Unlock()
	p := filepath.Join(w.Dir, "session.lock")
	if held[p] {
		return nil, errors.New("chunkback is already changing this world")
	}
	used, err := w.inUse()
	if err != nil {
		return nil, err
	}
	if used {
		return nil, ErrInUse
	}
	_, had := os.Stat(p)
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if had != nil {
		anvil.OwnLikeParent(p)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, ErrInUse
	}
	held[p] = true
	return func() {
		heldMu.Lock()
		defer heldMu.Unlock()
		if held[p] {
			f.Close()
			delete(held, p)
		}
	}, nil
}

// ErrNoLock is returned for worlds last opened by a version that does not lock them.
var ErrNoLock = errors.New("servers before Minecraft 1.16 do not lock their world, so chunkback cannot tell whether one is running and does not change it. Use chunkback export instead")

var ErrInUse = errors.New("the world is open in a running server or game")

// Restamp puts back the two counters that were taken out of a chunk by Strip.
func Restamp(b []byte, lastUpdate, inhabited int64) ([]byte, error) {
	d, err := nbt.Decode(b)
	if err != nil {
		return nil, err
	}
	b = append([]byte(nil), b...)
	if o, ok := d.Longs["LastUpdate"]; ok {
		binary.BigEndian.PutUint64(b[o:], uint64(lastUpdate))
	}
	if o, ok := d.Longs["InhabitedTime"]; ok {
		binary.BigEndian.PutUint64(b[o:], uint64(inhabited))
	}
	return b, nil
}

// Strip zeroes the two counters that change every time a chunk is saved, even
// if nothing in it did. Without this no two saves of a chunk would be equal.
// b is modified.
func Strip(b []byte, d *nbt.Doc) (lastUpdate, inhabited int64) {
	if o, ok := d.Longs["LastUpdate"]; ok {
		lastUpdate = int64(binary.BigEndian.Uint64(b[o:]))
		clear(b[o : o+8])
	}
	if o, ok := d.Longs["InhabitedTime"]; ok {
		inhabited = int64(binary.BigEndian.Uint64(b[o:]))
		clear(b[o : o+8])
	}
	return
}
