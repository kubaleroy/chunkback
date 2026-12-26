package world

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kubaleroy/chunkback/internal/blocks"
	"github.com/kubaleroy/chunkback/internal/nbt"
)

// State is a block state from a section palette. Raw is the palette entry as
// it was found, in whichever format that game version uses.
type State struct {
	Name string
	Raw  any
}

// Section is a 16x16x16 part of a chunk. Data is nil when Palette has one entry.
type Section struct {
	Y       int
	Palette []State
	Idx     []uint16 // 4096 palette indexes in y, z, x order
	data    []int64
}

// Chunk is the part of a chunk's data that chunkback understands.
type Chunk struct {
	X, Z          int
	DataVersion   int
	Full          bool // generation has finished
	Sections      []*Section
	BlockEntities []nbt.Compound
	Doc           *nbt.Doc
}

var ErrNoBlocks = errors.New("this chunk predates Minecraft 1.13")

// Position returns the coordinates a chunk of any kind says it has.
// known is false for kinds that do not record it.
func Position(d *nbt.Doc) (x, z int, known bool) {
	c := d.Root
	if l := c.Sub("Level"); l != nil {
		c = l
	}
	if p, ok := c["Position"].([]int32); ok && len(p) == 2 {
		return int(p[0]), int(p[1]), true
	}
	// Points of interest have no position of their own, but their records do.
	for _, s := range c.Sub("Sections", "sections") {
		if s, ok := s.(nbt.Compound); ok {
			for _, r := range s.Items("Records", "records") {
				if r, ok := nbt.Unwrap(r).(nbt.Compound); ok {
					if p, ok := r["pos"].([]int32); ok && len(p) == 3 {
						return int(p[0] >> 4), int(p[2] >> 4), true
					}
				}
			}
		}
	}
	xv, ok1 := nbt.Int(c["xPos"])
	zv, ok2 := nbt.Int(c["zPos"])
	return xv, zv, ok1 && ok2
}

// StateName reads the block name out of a palette entry: {Name, Properties}
// up to 26.3, a plain string or {id, properties} from 26.4.
func StateName(raw any) string {
	switch v := nbt.Unwrap(raw).(type) {
	case string:
		return withNamespace(v)
	case nbt.Compound:
		return withNamespace(v.Str("Name", "id", "name"))
	}
	return ""
}

func withNamespace(s string) string {
	if s != "" && !strings.Contains(s, ":") {
		return "minecraft:" + s
	}
	return s
}

// ParseChunk reads the blocks of a terrain chunk.
func ParseChunk(d *nbt.Doc) (*Chunk, error) {
	c := d.Root
	ch := &Chunk{DataVersion: c.Int("DataVersion"), Doc: d}
	if l := c.Sub("Level"); l != nil {
		c = l
	}
	ch.X, ch.Z = c.Int("xPos"), c.Int("zPos")
	st := strings.TrimPrefix(c.Str("Status", "status"), "minecraft:")
	ch.Full = st == "full" || st == "postprocessed" || st == "fullchunk" || st == "mobs_spawned"
	for _, be := range c.Items("block_entities", "TileEntities") {
		if b, ok := nbt.Unwrap(be).(nbt.Compound); ok {
			ch.BlockEntities = append(ch.BlockEntities, b)
		}
	}
	for _, it := range c.Items("sections", "Sections") {
		sc, ok := nbt.Unwrap(it).(nbt.Compound)
		if !ok {
			continue
		}
		s := &Section{Y: sc.Int("Y")}
		var pal []any
		if bs := sc.Sub("block_states"); bs != nil {
			pal = bs.Items("palette")
			s.data, _ = bs["data"].([]int64)
		} else if pal = sc.Items("Palette"); pal != nil {
			s.data, _ = sc["BlockStates"].([]int64)
		} else if _, old := sc["Blocks"]; old {
			return ch, ErrNoBlocks
		}
		if len(pal) == 0 {
			continue
		}
		for _, p := range pal {
			s.Palette = append(s.Palette, State{Name: StateName(p), Raw: p})
		}
		if len(pal) > 1 {
			idx, err := unpack(s.data, len(pal))
			if err != nil {
				return ch, fmt.Errorf("section %d: %w", s.Y, err)
			}
			s.Idx = idx
		}
		ch.Sections = append(ch.Sections, s)
	}
	slices.SortFunc(ch.Sections, func(a, b *Section) int { return b.Y - a.Y }) // top first
	return ch, nil
}

func unpack(data []int64, palette int) ([]uint16, error) {
	if palette > 4096 {
		return nil, fmt.Errorf("a palette of %d", palette)
	}
	bits := 4
	for 1<<bits < palette {
		bits++
	}
	out := make([]uint16, 4096)
	mask := uint64(1)<<bits - 1
	per := 64 / bits
	switch len(data) {
	case (4096 + per - 1) / per: // 1.16 and later: entries do not cross longs
		i := 0
		for _, l := range data {
			v := uint64(l)
			for k := 0; k < per && i < 4096; k++ {
				out[i] = uint16(v & mask)
				v >>= bits
				i++
			}
		}
	case 4096 * bits / 64: // 1.13 to 1.15: tightly packed
		for i := range out {
			p := i * bits
			v := uint64(data[p/64]) >> (p % 64)
			if p%64+bits > 64 {
				v |= uint64(data[p/64+1]) << (64 - p%64)
			}
			out[i] = uint16(v & mask)
		}
	default:
		return nil, fmt.Errorf("%d longs of block data for a palette of %d", len(data), palette)
	}
	for _, v := range out {
		if int(v) >= palette {
			return nil, errors.New("block data points outside the palette")
		}
	}
	return out, nil
}

// At returns the state at an index in y, z, x order.
func (s *Section) At(i int) *State {
	if s.Idx == nil {
		return &s.Palette[0]
	}
	return &s.Palette[s.Idx[i]]
}

func (c *Chunk) Section(y int) *Section {
	for _, s := range c.Sections {
		if s.Y == y {
			return s
		}
	}
	return nil
}

// Diff summarises what a builder changed between two versions of a chunk.
type Diff struct {
	Placed   map[string]int `json:"placed,omitempty"`
	Removed  map[string]int `json:"removed,omitempty"`
	Min, Max [3]int         `json:"-"`
	N        int            `json:"-"`
}

func sameSection(a, b *Section) bool {
	if a == nil || b == nil || len(a.Palette) != len(b.Palette) || !slices.Equal(a.data, b.data) {
		return false
	}
	for i := range a.Palette {
		if a.Palette[i].Name != b.Palette[i].Name {
			return false
		}
	}
	return true
}

// Compare finds the blocks that differ, ignoring what changes by itself.
func Compare(old, new *Chunk) *Diff {
	d := &Diff{Placed: map[string]int{}, Removed: map[string]int{}}
	ys := map[int]bool{}
	for _, s := range old.Sections {
		ys[s.Y] = true
	}
	for _, s := range new.Sections {
		ys[s.Y] = true
	}
	add := func(p [3]int, k blocks.Kind, was, is string) {
		if k != blocks.Removed {
			d.Placed[is]++
		}
		if k != blocks.Placed {
			d.Removed[was]++
		}
		for j, v := range p {
			if d.N == 0 || v < d.Min[j] {
				d.Min[j] = v
			}
			if d.N == 0 || v > d.Max[j] {
				d.Max[j] = v
			}
		}
		d.N++
	}
	// Blocks that can fall wait until their column is complete: if as many
	// appeared as disappeared, they fell.
	type column struct {
		xz   int
		name string
	}
	type fall struct {
		pos  [3]int
		kind blocks.Kind
	}
	falls := map[column][]fall{}
	air := State{Name: "minecraft:air"}
	for y := range ys {
		a, b := old.Section(y), new.Section(y)
		if sameSection(a, b) {
			continue
		}
		type pair struct{ a, b string }
		kinds := map[pair]blocks.Kind{}
		for i := range 4096 {
			sa, sb := &air, &air
			if a != nil {
				sa = a.At(i)
			}
			if b != nil {
				sb = b.At(i)
			}
			if sa.Name == sb.Name {
				continue
			}
			p := pair{sa.Name, sb.Name}
			k, ok := kinds[p]
			if !ok {
				k = blocks.Compare(p.a, p.b)
				kinds[p] = k
			}
			if k == blocks.Same {
				continue
			}
			pos := [3]int{new.X*16 + i&15, y*16 + i>>8, new.Z*16 + i>>4&15}
			if k != blocks.Placed && blocks.Falls(p.a) {
				c := column{i & 255, p.a}
				falls[c] = append(falls[c], fall{pos, blocks.Removed})
				if k == blocks.Removed {
					continue
				}
				k = blocks.Placed
			}
			if k != blocks.Removed && blocks.Falls(p.b) {
				c := column{i & 255, p.b}
				falls[c] = append(falls[c], fall{pos, blocks.Placed})
				if k == blocks.Placed {
					continue
				}
				k = blocks.Removed
			}
			add(pos, k, p.a, p.b)
		}
	}
	for c, fs := range falls {
		balance := 0
		for _, f := range fs {
			if f.kind == blocks.Placed {
				balance++
			} else {
				balance--
			}
		}
		if balance == 0 {
			continue
		}
		for _, f := range fs {
			add(f.pos, f.kind, c.name, c.name)
		}
	}
	return d
}

// Surface is what a chunk looks like from above.
type Surface struct {
	Names []string
	Block [256]uint16 // 0 is nothing, otherwise index+1 into Names
	Y     [256]int16
	Water [256]uint8 // depth of water above Block
}

// SurfaceOf looks down on a chunk. With a roof, as in the Nether, it starts
// below the first gap instead of showing solid bedrock.
func SurfaceOf(c *Chunk, roof bool) *Surface {
	s := &Surface{}
	ids := map[string]uint16{}
	for col := range 256 {
		inGap := !roof
		water := 0
	scan:
		for _, sec := range c.Sections {
			if roof && sec.Y > 7 {
				continue
			}
			if sec.Idx == nil {
				n := sec.Palette[0].Name
				if blocks.IsAir(n) {
					inGap = true
					continue
				}
			}
			for y := 15; y >= 0; y-- {
				n := sec.At(y<<8 | col).Name
				if blocks.IsAir(n) {
					inGap = true
					continue
				}
				if !inGap {
					continue
				}
				if blocks.IsWater(n) {
					water++
					if water < 255 {
						continue
					}
				}
				if _, ok := blocks.Color(n); !ok {
					continue
				}
				id, ok := ids[n]
				if !ok {
					s.Names = append(s.Names, n)
					id = uint16(len(s.Names))
					ids[n] = id
				}
				s.Block[col], s.Y[col], s.Water[col] = id, int16(sec.Y*16+y), uint8(water)
				break scan
			}
		}
		if s.Block[col] == 0 && water > 0 {
			s.Water[col] = uint8(min(water, 255))
		}
	}
	return s
}

func (s *Surface) Encode() []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(s.Names)))
	for _, n := range s.Names {
		b = binary.BigEndian.AppendUint16(b, uint16(len(n)))
		b = append(b, n...)
	}
	for _, v := range s.Block {
		b = append(b, byte(v))
	}
	for _, v := range s.Y {
		b = append(b, byte(v>>8))
	}
	for _, v := range s.Y {
		b = append(b, byte(v))
	}
	b = append(b, s.Water[:]...)
	if len(s.Names) > 255 { // hardly ever: 256 columns, all different
		for _, v := range s.Block {
			b = append(b, byte(v>>8))
		}
	}
	return b
}

func DecodeSurface(b []byte) (*Surface, error) {
	bad := errors.New("damaged surface")
	if len(b) < 2 {
		return nil, bad
	}
	s := &Surface{}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	for range n {
		if len(b) < 2 {
			return nil, bad
		}
		l := int(binary.BigEndian.Uint16(b))
		if len(b) < 2+l {
			return nil, bad
		}
		s.Names = append(s.Names, string(b[2:2+l]))
		b = b[2+l:]
	}
	if len(b) < 1024 || n > 255 && len(b) < 1280 {
		return nil, bad
	}
	for i := range 256 {
		s.Block[i] = uint16(b[i])
		s.Y[i] = int16(uint16(b[256+i])<<8 | uint16(b[512+i]))
		s.Water[i] = b[768+i]
		if n > 255 {
			s.Block[i] |= uint16(b[1024+i]) << 8
		}
		if int(s.Block[i]) > n {
			return nil, bad
		}
	}
	return s, nil
}
