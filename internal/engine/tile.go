package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"os"
	"path/filepath"
	"sort"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/blocks"
	"github.com/kubaleroy/chunkback/internal/world"
)

// RegionKey is a region that can be drawn. Two regions with the same key look
// the same, so clients can keep one picture for many snapshots.
type RegionKey struct {
	X   int    `json:"x"`
	Z   int    `json:"z"`
	Key string `json:"k"`
	// Which chunks of 0 to 31 it really has: west, north, east, south.
	Box *[4]int `json:"b,omitempty"` // nil when it reaches all four sides
}

type tileSource struct {
	main, north *Slots
}

func (t tileSource) key() string {
	h := sha256.New()
	h.Write([]byte("tile 1"))
	for i := range t.main.Surface {
		h.Write(t.main.Surface[i][:])
	}
	if t.north != nil { // its last row shades our first one
		for i := anvil.Slots - 32; i < anvil.Slots; i++ {
			h.Write(t.north.Surface[i][:])
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func (t tileSource) box() *[4]int {
	b := [4]int{31, 31, 0, 0}
	for i, h := range t.main.Surface {
		if !h.IsZero() {
			x, z := i&31, i>>5
			b = [4]int{min(b[0], x), min(b[1], z), max(b[2], x), max(b[3], z)}
		}
	}
	if b == [4]int{0, 0, 31, 31} {
		return nil
	}
	return &b
}

func (e *Engine) tileSources(s *Snapshot, dim string) (map[[2]int]tileSource, error) {
	t, err := e.TreeOf(s)
	if err != nil {
		return nil, err
	}
	m := map[[2]int]*Slots{}
	for _, r := range t.Regions {
		if r.Kind == "region" && r.Dim() == dim {
			if m[[2]int{r.X, r.Z}], err = e.slots(r.Tree); err != nil {
				return nil, err
			}
		}
	}
	out := map[[2]int]tileSource{}
	for p, sl := range m {
		for _, h := range sl.Surface {
			if !h.IsZero() {
				out[p] = tileSource{sl, m[[2]int{p[0], p[1] - 1}]}
				break
			}
		}
	}
	return out, nil
}

// Dims lists the drawable regions of a snapshot by dimension.
func (e *Engine) Dims(s *Snapshot) (map[string][]RegionKey, error) {
	t, err := e.TreeOf(s)
	if err != nil {
		return nil, err
	}
	out := map[string][]RegionKey{}
	for _, r := range t.Regions {
		if _, done := out[r.Dim()]; done || r.Kind != "region" {
			continue
		}
		src, err := e.tileSources(s, r.Dim())
		if err != nil {
			return nil, err
		}
		l := []RegionKey{}
		for p, ts := range src {
			l = append(l, RegionKey{p[0], p[1], ts.key(), ts.box()})
		}
		sort.Slice(l, func(i, j int) bool { return l[i].X < l[j].X || l[i].X == l[j].X && l[i].Z < l[j].Z })
		out[r.Dim()] = l
	}
	for d, l := range out {
		if len(l) == 0 {
			delete(out, d)
		}
	}
	return out, nil
}

var errNoTile = errors.New("no such region in this snapshot")

// Tile returns a PNG of a region, 512 >> lod pixels wide.
func (e *Engine) Tile(s *Snapshot, dim string, x, z, lod int) ([]byte, error) {
	if lod < 0 || lod > 5 {
		return nil, errNoTile
	}
	t, err := e.TreeOf(s)
	if err != nil {
		return nil, err
	}
	var ts tileSource
	if ts.main, err = e.regionSlots(t, dim, "region", x, z); err != nil {
		return nil, err
	}
	if ts.main == nil {
		return nil, errNoTile
	}
	if ts.north, err = e.regionSlots(t, dim, "region", x, z-1); err != nil {
		return nil, err
	}
	k := ts.key()
	dir := filepath.Join(e.Store.Dir, "cache", "tiles", k[:2])
	path := func(l int) string { return filepath.Join(dir, fmt.Sprintf("%s-%d.png", k, l)) }
	if b, err := os.ReadFile(path(lod)); err == nil {
		return b, nil
	}
	img, err := e.draw(ts)
	if err != nil {
		return nil, err
	}
	if lod > 0 {
		img = shrink(img, 1<<lod)
	}
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&b, img); err != nil {
		return nil, err
	}
	if os.MkdirAll(dir, 0o755) == nil {
		_ = anvil.WriteFileAtomic(path(lod), b.Bytes(), 0o644)
	}
	return b.Bytes(), nil
}

func (e *Engine) surface(h Hash) (*world.Surface, error) {
	b, err := e.Store.Get(h)
	if err != nil {
		return nil, err
	}
	return world.DecodeSurface(b)
}

func (e *Engine) draw(ts tileSource) (*image.NRGBA, error) {
	img := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	const none = -1 << 20
	var heights [513 * 512]int32 // one extra row at the top, for the shading
	for i := range heights {
		heights[i] = none
	}
	if ts.north != nil {
		for cx := range 32 {
			if h := ts.north.Surface[31*32+cx]; !h.IsZero() {
				s, err := e.surface(h)
				if err != nil {
					return nil, err
				}
				for x := range 16 {
					if s.Block[15*16+x] != 0 {
						heights[cx*16+x] = int32(s.Y[15*16+x])
					}
				}
			}
		}
	}
	err := e.each(anvil.Slots, func(i int) error {
		h := ts.main.Surface[i]
		if h.IsZero() {
			return nil
		}
		s, err := e.surface(h)
		if err != nil {
			return err
		}
		colors := make([]blocks.RGB, len(s.Names)+1)
		for k, n := range s.Names {
			colors[k+1], _ = blocks.Color(n)
		}
		ox, oz := i%32*16, i/32*16
		for c := range 256 {
			px, pz := ox+c%16, oz+c/16
			b := s.Block[c]
			if b == 0 && s.Water[c] == 0 {
				continue
			}
			heights[(pz+1)*512+px] = int32(s.Y[c])
			rgb := colors[b]
			if d := int(s.Water[c]); d > 0 {
				heights[(pz+1)*512+px] = int32(s.Y[c]) + int32(d) // the water's surface is flat
				rgb = mix(rgb, blocks.RGB{38, 82, 168}, min(94, 52+d*5))
				rgb = mix(rgb, blocks.RGB{14, 34, 92}, min(70, d*3))
			}
			img.SetNRGBA(px, pz, color.NRGBA{rgb[0], rgb[1], rgb[2], 255})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for z := range 512 {
		for x := range 512 {
			h, up := heights[(z+1)*512+x], heights[z*512+x]
			if h == none || up == none {
				continue
			}
			f := 100
			switch d := h - up; {
			case d > 2:
				f = 118
			case d > 0:
				f = 109
			case d < -2:
				f = 78
			case d < 0:
				f = 88
			}
			if f != 100 {
				p := img.Pix[z*img.Stride+x*4:]
				for c := range 3 {
					p[c] = uint8(min(255, int(p[c])*f/100))
				}
			}
		}
	}
	return img, nil
}

func mix(a, b blocks.RGB, percent int) (c blocks.RGB) {
	for i := range c {
		c[i] = uint8((int(a[i])*(100-percent) + int(b[i])*percent) / 100)
	}
	return
}

func shrink(img *image.NRGBA, n int) *image.NRGBA {
	size := img.Rect.Dx() / n
	out := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			var sum [3]int
			cnt := 0
			for dy := range n {
				for dx := range n {
					p := img.Pix[(y*n+dy)*img.Stride+(x*n+dx)*4:]
					if p[3] != 0 {
						cnt++
						for c := range 3 {
							sum[c] += int(p[c])
						}
					}
				}
			}
			if cnt*2 >= n*n || cnt > 0 && n > 8 {
				out.SetNRGBA(x, y, color.NRGBA{uint8(sum[0] / cnt), uint8(sum[1] / cnt), uint8(sum[2] / cnt), 255})
			}
		}
	}
	return out
}

// Timelapse draws an area at every snapshot in which it looks different.
func (e *Engine) Timelapse(a Area, from, to string, maxFrames int) ([]byte, error) {
	a.normalise()
	w, h := a.X2-a.X1+1, a.Z2-a.Z1+1
	if w > 1024 || h > 1024 {
		return nil, errors.New("a timelapse can be at most 1024 blocks wide and high")
	}
	all, err := e.List()
	if err != nil {
		return nil, err
	}
	var frames []*image.NRGBA
	var last map[[2]int]string
	tiles := map[string]*image.NRGBA{}
	var picked []*Snapshot
	var pickedSrc []map[[2]int]tileSource
	for _, s := range all {
		if from != "" && s.ID < from || to != "" && s.ID > to {
			continue
		}
		src, err := e.tileSources(s, a.Dim)
		if err != nil {
			return nil, err
		}
		keys := map[[2]int]string{}
		diff := last == nil
		in := map[[2]int]tileSource{}
		for rx := a.X1 >> 9; rx <= a.X2>>9; rx++ {
			for rz := a.Z1 >> 9; rz <= a.Z2>>9; rz++ {
				p := [2]int{rx, rz}
				if ts, ok := src[p]; ok {
					keys[p], in[p] = ts.key(), ts
				}
				diff = diff || keys[p] != last[p]
			}
		}
		if diff {
			picked, pickedSrc = append(picked, s), append(pickedSrc, in)
		}
		last = keys
	}
	if len(picked) == 0 {
		return nil, errors.New("there are no snapshots in this period")
	}
	if maxFrames < 2 {
		maxFrames = 2
	}
	step := max(1, (len(picked)+maxFrames-2)/(maxFrames-1))
	scale := max(1, min(8, 480/max(w, h)))
	hist := map[color.NRGBA]int{}
	for i, src := range pickedSrc {
		if i%step != 0 && i != len(pickedSrc)-1 {
			continue
		}
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for p, ts := range src {
			k := ts.key()
			t := tiles[k]
			if t == nil {
				if t, err = e.draw(ts); err != nil {
					return nil, err
				}
				if len(tiles) > 32 {
					clear(tiles)
				}
				tiles[k] = t
			}
			for z := max(a.Z1, p[1]*512); z <= min(a.Z2, p[1]*512+511); z++ {
				for x := max(a.X1, p[0]*512); x <= min(a.X2, p[0]*512+511); x++ {
					c := t.NRGBAAt(x&511, z&511)
					if c.A == 0 {
						c = color.NRGBA{18, 23, 26, 255}
					}
					c.R, c.G, c.B = c.R&0xf8|c.R>>5, c.G&0xf8|c.G>>5, c.B&0xf8|c.B>>5
					img.SetNRGBA(x-a.X1, z-a.Z1, c)
					hist[c]++
				}
			}
		}
		if n := len(frames); n > 0 && bytes.Equal(frames[n-1].Pix, img.Pix) {
			continue // the change was elsewhere in the region
		}
		frames = append(frames, img)
	}
	type hc struct {
		c color.NRGBA
		n int
	}
	var hs []hc
	for c, n := range hist {
		hs = append(hs, hc{c, n})
	}
	sort.Slice(hs, func(i, j int) bool {
		if hs[i].n != hs[j].n {
			return hs[i].n > hs[j].n
		}
		a, b := hs[i].c, hs[j].c
		return int(a.R)<<16|int(a.G)<<8|int(a.B) < int(b.R)<<16|int(b.G)<<8|int(b.B)
	})
	pal := color.Palette{color.NRGBA{18, 23, 26, 255}}
	for _, c := range hs {
		if len(pal) == 256 {
			break
		}
		pal = append(pal, c.c)
	}
	index := map[color.NRGBA]uint8{}
	g := &gif.GIF{}
	for i, f := range frames {
		out := image.NewPaletted(image.Rect(0, 0, w*scale, h*scale), pal)
		for y := range h {
			for x := range w {
				c := f.NRGBAAt(x, y)
				if c.A == 0 {
					continue
				}
				id, ok := index[c]
				if !ok {
					id = uint8(pal.Index(c))
					index[c] = id
				}
				for dy := range scale {
					row := out.Pix[(y*scale+dy)*out.Stride+x*scale:]
					for dx := range scale {
						row[dx] = id
					}
				}
			}
		}
		g.Image = append(g.Image, out)
		d := 25
		if i == len(frames)-1 {
			d = 200
		}
		g.Delay = append(g.Delay, d)
	}
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, g); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
