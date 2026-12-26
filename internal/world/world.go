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
	Links []string // symbolic links found by Scan, which it does not follow
}

// Open checks that dir holds a Java Edition world.
func Open(dir string) (*World, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if _, err := os.Stat(filepath.Join(dir, "level.dat")); err != nil {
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
		if st, err := os.Stat(filepath.Join(dir+key, dim)); err == nil && st.IsDir() {
			w.Roots = append(w.Roots, Root{key, dir + key})
		}
	}
	sort.Slice(w.Roots, func(i, j int) bool { return w.Roots[i].Key < w.Roots[j].Key })
	return w, nil
}

// RootDir returns the folder for a root key.
func (w *World) RootDir(key string) string { return w.Dir + key }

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

// Scan lists the files of the world. skip decides on paths relative to a root.
func (w *World) Scan(skip func(rel string) bool) (regions []RegionFile, files []PlainFile, err error) {
	w.Links = nil
	for _, r := range w.Roots {
		err = filepath.WalkDir(r.Dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && p != r.Dir {
					return nil // deleted while we were looking
				}
				return err
			}
			rel, _ := filepath.Rel(r.Dir, p)
			rel = filepath.ToSlash(rel)
			if rel == "." {
				return nil
			}
			if skip != nil && skip(rel) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if _, err := os.Stat(filepath.Join(p, "chunkback.json")); err == nil {
					return filepath.SkipDir // our own repository
				}
				return nil
			}
			name := d.Name()
			if d.Type()&os.ModeSymlink != 0 {
				w.Links = append(w.Links, p)
			}
			if !d.Type().IsRegular() || name == "session.lock" || strings.HasPrefix(name, ".chunkback-") || strings.HasSuffix(name, ".tmp") {
				return nil
			}
			dir := path.Dir(rel)
			kind := path.Base(dir)
			if kind == "region" || kind == "entities" || kind == "poi" {
				if x, z, ok := anvil.ParseName(name); ok {
					dim := path.Dir(dir)
					if dim == "." {
						dim = ""
					}
					regions = append(regions, RegionFile{r.Key, dim, kind, x, z, p})
					return nil
				}
				if strings.HasSuffix(name, ".mcc") {
					return nil // read through its region file
				}
			}
			files = append(files, PlainFile{r.Key, rel, p})
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return regions, files, nil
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
