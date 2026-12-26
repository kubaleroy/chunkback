package engine

import (
	"fmt"
	"sort"
	"sync"

	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/world"
)

func (e *Engine) chunk(h Hash) (*world.Chunk, error) {
	b, err := e.Store.Get(h)
	if err != nil {
		return nil, err
	}
	d, err := nbt.Decode(b)
	if err != nil {
		return nil, err
	}
	return world.ParseChunk(d)
}

// each runs f for 0..n-1 on several goroutines and returns the first error.
func (e *Engine) each(n int, f func(i int) error) error {
	var mu sync.Mutex
	var first error
	var wg sync.WaitGroup
	next := 0
	for range min(n, max(2, e.Opt.Workers)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				i := next
				next++
				stop := first != nil
				mu.Unlock()
				if stop || i >= n {
					return
				}
				if err := f(i); err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return first
}

// sites compares pairs of chunks and groups the ones in which something was
// built by distance.
func (e *Engine) sites(pairs []changed, players []world.Player) ([]Site, error) {
	diffs := make([]*world.Diff, len(pairs))
	err := e.each(len(pairs), func(i int) error {
		a, err := e.chunk(pairs[i].old)
		if err == world.ErrNoBlocks {
			return nil
		}
		if err != nil {
			return err
		}
		b, err := e.chunk(pairs[i].new)
		if err != nil {
			return err
		}
		if a.Full && b.Full { // otherwise it is the game still generating
			diffs[i] = world.Compare(a, b)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	type pos struct {
		dim  string
		x, z int
	}
	at := map[pos]int{}
	for i, d := range diffs {
		if d != nil && d.N > 0 {
			at[pos{pairs[i].dim, pairs[i].x, pairs[i].z}] = i
		}
	}
	seen := map[int]bool{}
	var out []Site
	for i, d := range diffs {
		if d == nil || d.N == 0 || seen[i] {
			continue
		}
		s := Site{Dim: pairs[i].dim, Min: d.Min, Max: d.Max, Placed: map[string]int{}, Removed: map[string]int{}}
		queue := []int{i}
		seen[i] = true
		for len(queue) > 0 {
			k := queue[0]
			queue = queue[1:]
			p, dk := pairs[k], diffs[k]
			s.Chunks++
			for n, c := range dk.Placed {
				s.Placed[n] += c
			}
			for n, c := range dk.Removed {
				s.Removed[n] += c
			}
			for j := range 3 {
				s.Min[j], s.Max[j] = min(s.Min[j], dk.Min[j]), max(s.Max[j], dk.Max[j])
			}
			for dx := -2; dx <= 2; dx++ {
				for dz := -2; dz <= 2; dz++ {
					if m, ok := at[pos{p.dim, p.x + dx, p.z + dz}]; ok && !seen[m] {
						seen[m] = true
						queue = append(queue, m)
					}
				}
			}
		}
		s.Players = near(players, &s)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Count()
		c, d := out[j].Count()
		if a+b != c+d {
			return a+b > c+d
		}
		return fmt.Sprint(out[i].Dim, out[i].Min) < fmt.Sprint(out[j].Dim, out[j].Min)
	})
	return out, nil
}

func near(players []world.Player, s *Site) []string {
	const reach = 48
	var out []string
	have := map[string]bool{}
	for _, p := range players {
		n := p.Name
		if n == "" {
			n = p.UUID
		}
		if p.Dim == s.Dim && !have[n] &&
			p.X >= float64(s.Min[0]-reach) && p.X <= float64(s.Max[0]+reach) &&
			p.Z >= float64(s.Min[2]-reach) && p.Z <= float64(s.Max[2]+reach) {
			have[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// Compare returns the net difference between two snapshots. Players are the
// ones whose saved position came close at any snapshot in between.
func (e *Engine) Compare(a, b *Snapshot) ([]Site, error) {
	if a.Tree == b.Tree {
		return nil, nil
	}
	key := [2]Hash{a.Tree, b.Tree}
	e.diffMu.Lock()
	s, ok := e.diffCache[key]
	e.diffMu.Unlock()
	if ok {
		return s, nil
	}
	ta, err := e.TreeOf(a)
	if err != nil {
		return nil, err
	}
	tb, err := e.TreeOf(b)
	if err != nil {
		return nil, err
	}
	// Match by dimension, because updating a world to 26.1 moves its folders.
	type rk struct {
		dim  string
		x, z int
	}
	old := map[rk]Region{}
	for _, r := range ta.Regions {
		if r.Kind == "region" {
			old[rk{r.Dim(), r.X, r.Z}] = r
		}
	}
	var pairs []changed
	for _, r := range tb.Regions {
		o, ok := old[rk{r.Dim(), r.X, r.Z}]
		if !ok || r.Kind != "region" || o.Tree == r.Tree {
			continue
		}
		sa, err := e.slots(o.Tree)
		if err != nil {
			return nil, err
		}
		sb, err := e.slots(r.Tree)
		if err != nil {
			return nil, err
		}
		for i := range sa.Chunk {
			if sa.Chunk[i] != sb.Chunk[i] && !sa.Chunk[i].IsZero() && !sb.Chunk[i].IsZero() {
				pairs = append(pairs, changed{r.Dim(), r.X*32 + i&31, r.Z*32 + i>>5, sa.Chunk[i], sb.Chunk[i]})
			}
		}
	}
	var players []world.Player
	all, err := e.List()
	if err != nil {
		return nil, err
	}
	lo, hi := a.Time, b.Time
	if hi.Before(lo) {
		lo, hi = hi, lo
	}
	for _, s := range all {
		if s.Time.After(lo) && !s.Time.After(hi) {
			for _, p := range s.Players {
				if p.Seen >= lo.Unix() { // was online in this period
					players = append(players, p)
				}
			}
		}
	}
	if s, err = e.sites(pairs, players); err != nil {
		return nil, err
	}
	e.diffMu.Lock()
	if len(e.diffCache) > 64 {
		clear(e.diffCache)
	}
	e.diffCache[key] = s
	e.diffMu.Unlock()
	return s, nil
}

// HistoryEntry is a snapshot in which an area looked different than before.
type HistoryEntry struct {
	ID      string `json:"id"`
	Placed  int    `json:"placed"`
	Removed int    `json:"removed"`
}

// AreaHistory lists the snapshots that recorded building inside an area.
func (e *Engine) AreaHistory(dim string, x1, z1, x2, z2 int) ([]HistoryEntry, error) {
	all, err := e.List()
	if err != nil {
		return nil, err
	}
	out := []HistoryEntry{}
	for _, s := range all {
		sites, err := e.SitesOf(s)
		if err != nil {
			return nil, err
		}
		h := HistoryEntry{ID: s.ID}
		for _, t := range sites {
			if t.Dim == dim && t.Min[0] <= x2 && t.Max[0] >= x1 && t.Min[2] <= z2 && t.Max[2] >= z1 {
				p, r := t.Count()
				h.Placed += p
				h.Removed += r
			}
		}
		if h.Placed+h.Removed > 0 {
			out = append(out, h)
		}
	}
	return out, nil
}
