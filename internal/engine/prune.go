package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/kubaleroy/chunkback/internal/store"
)

// Policy says how snapshots thin out with age. Everything younger than All is
// kept, then one per hour, one per day and one per week. A Weekly of zero
// keeps weekly snapshots for ever. Pinned snapshots and the newest always stay.
//
// Time in which no snapshots were taken only counts up to maxGap per gap, so a
// clock that jumps years ahead does not make everything old at once.
type Policy struct {
	All, Hourly, Daily, Weekly time.Duration
}

var DefaultPolicy = Policy{All: 48 * time.Hour, Hourly: 14 * 24 * time.Hour, Daily: 180 * 24 * time.Hour}

const maxGap = 7 * 24 * time.Hour

// Expired picks the snapshots to remove; snaps is sorted oldest first.
func (p Policy) Expired(snaps []*Snapshot, now time.Time) []*Snapshot {
	var out []*Snapshot
	last := ""
	ages := make([]time.Duration, len(snaps))
	sum, next := time.Duration(0), now
	for i := len(snaps) - 1; i >= 0; i-- {
		sum += min(next.Sub(snaps[i].Time), maxGap)
		next = snaps[i].Time
		ages[i] = min(sum, now.Sub(next))
	}
	for i, s := range snaps {
		age := ages[i]
		var slot string
		t := s.Time.Local()
		switch {
		case i == len(snaps)-1 || s.Pinned || age <= p.All:
			continue
		case age <= p.Hourly:
			slot = s.Time.UTC().Format("2006-01-02 15h") // no hour twice when the clocks go back
		case age <= p.Daily:
			slot = t.Format("2006-01-02")
		case p.Weekly == 0 || age <= p.Weekly:
			y, w := t.ISOWeek()
			slot = time.Date(y, 1, w, 0, 0, 0, 0, time.UTC).Format("2006 week 002")
		default:
			out = append(out, s)
			continue
		}
		if slot == last {
			out = append(out, s)
		}
		last = slot
	}
	return out
}

// Remove deletes snapshots and the data only they used. The newest snapshot,
// and any that was pinned since the caller looked, stay.
func (e *Engine) Remove(remove []*Snapshot) (freed int64, err error) {
	e.busy.Lock()
	defer e.busy.Unlock()
	unlock, err := e.Store.Lock(true, 30*time.Second)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := e.Store.Reload(); err != nil {
		return 0, err
	}
	all, lost, err := e.list()
	if err != nil {
		return 0, err
	}
	for id := range lost {
		return 0, fmt.Errorf("nothing was cleaned up, because snapshot %s cannot be read and so it is not known which data it needs. To give it up, delete %s", id, filepath.Join(e.Store.Dir, "snapshots", id+".json"))
	}
	asked := map[string]*Snapshot{}
	for _, s := range remove {
		asked[s.ID] = s
	}
	gone := map[string]bool{}
	for i, s := range all {
		if a := asked[s.ID]; a != nil && i < len(all)-1 && (!s.Pinned || a.Pinned) {
			gone[s.ID] = true
		}
	}
	type pair struct{ prev, s *Snapshot }
	var stay []*Snapshot
	var redo []pair // snapshots whose change list starts at one that goes away
	var prev *Snapshot
	lostPrev := false
	for _, s := range all {
		if gone[s.ID] {
			lostPrev = true
			continue
		}
		if lostPrev {
			redo = append(redo, pair{prev, s})
		}
		stay = append(stay, s)
		prev, lostPrev = s, false
	}
	keep, err := e.used(stay)
	if err != nil {
		return 0, fmt.Errorf("nothing was cleaned up: %w; see chunkback verify", err)
	}
	var later []pair
	for _, p := range redo {
		h, err := e.relist(p.prev, p.s)
		if err != nil {
			later = append(later, p) // the disk may be full
		} else if !h.IsZero() {
			keep[h] = true
		}
	}
	for id := range gone {
		if err := os.Remove(filepath.Join(e.Store.Dir, "snapshots", id+".json")); err != nil && !os.IsNotExist(err) {
			return 0, err
		}
	}
	store.SyncDir(filepath.Join(e.Store.Dir, "snapshots")) // before the data goes
	e.dropOldTiles()
	if freed, err = e.Store.GC(keep); err != nil {
		return freed, err
	}
	for _, p := range later {
		if _, err := e.relist(p.prev, p.s); err != nil {
			return freed, err
		}
	}
	return freed, nil
}

// relist works out again what changed since prev, which may be nil.
func (e *Engine) relist(prev, s *Snapshot) (Hash, error) {
	n := *s
	n.Sites, n.Placed, n.Removed = Hash{}, 0, 0
	if prev != nil {
		sites, err := e.Compare(prev, s)
		if err != nil {
			n.Problems = append(slices.Clone(n.Problems), "could not work out what changed: "+err.Error())
		}
		if len(sites) > 0 {
			for i := range sites {
				p, r := sites[i].Count()
				n.Placed += p
				n.Removed += r
			}
			b, _ := json.Marshal(sites)
			w := e.Store.NewWriter()
			defer w.Abort()
			if n.Sites, err = w.Put(b, Hash{}); err != nil {
				return Hash{}, err
			}
			if err := w.Commit(); err != nil {
				return Hash{}, err
			}
		}
	}
	return n.Sites, e.save(&n)
}

// dropOldTiles removes map pictures drawn long ago. They are drawn again when
// somebody looks.
func (e *Engine) dropOldTiles() {
	m, _ := filepath.Glob(filepath.Join(e.Store.Dir, "cache", "tiles", "*", "*"))
	for _, p := range m {
		if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > 30*24*time.Hour {
			os.Remove(p)
		}
	}
}

func (e *Engine) used(snaps []*Snapshot) (map[Hash]bool, error) {
	keep := map[Hash]bool{}
	add := func(h Hash) {
		if !h.IsZero() {
			keep[h] = true
		}
	}
	for _, s := range snaps {
		add(s.Sites)
		if keep[s.Tree] {
			continue
		}
		add(s.Tree)
		t, err := e.TreeOf(s)
		if err != nil {
			return nil, err
		}
		for _, f := range t.Files {
			for _, h := range f.Parts {
				add(h)
			}
		}
		for _, r := range t.Regions {
			if keep[r.Tree] {
				continue
			}
			add(r.Tree)
			b, err := e.Store.Get(r.Tree)
			if err != nil {
				return nil, err
			}
			sl, err := decodeSlots(b)
			if err != nil {
				return nil, err
			}
			for i := range sl.Chunk {
				add(sl.Chunk[i])
				add(sl.Surface[i])
			}
		}
	}
	return keep, nil
}

// SetPinned changes whether a snapshot is exempt from cleaning up, and its label.
func (e *Engine) SetPinned(id string, pinned bool, label *string) error {
	e.busy.Lock()
	defer e.busy.Unlock()
	unlock, err := e.Store.Lock(true, 30*time.Second) // or a clean-up could be removing it
	if err != nil {
		return err
	}
	defer unlock()
	s, err := e.load(id)
	if os.IsNotExist(err) {
		return fmt.Errorf("there is no snapshot %s", id)
	}
	if err != nil {
		return err
	}
	n := *s
	n.Pinned = pinned
	if label != nil {
		n.Label = *label
	}
	return e.save(&n)
}
