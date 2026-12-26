package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Policy says how snapshots thin out with age. Everything younger than All is
// kept, then one per hour, one per day and one per week. A Weekly of zero
// keeps weekly snapshots for ever. Pinned snapshots always stay.
type Policy struct {
	All, Hourly, Daily, Weekly time.Duration
}

var DefaultPolicy = Policy{All: 48 * time.Hour, Hourly: 14 * 24 * time.Hour, Daily: 180 * 24 * time.Hour}

// Expired picks the snapshots to remove; snaps is sorted oldest first.
func (p Policy) Expired(snaps []*Snapshot, now time.Time) []*Snapshot {
	var out []*Snapshot
	last := ""
	for i, s := range snaps {
		age := now.Sub(s.Time)
		var slot string
		t := s.Time.Local()
		switch {
		case i == len(snaps)-1 || s.Pinned || age <= p.All:
			continue
		case age <= p.Hourly:
			slot = t.Format("2006-01-02 15h")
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

// Remove deletes snapshots and the data only they used.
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
	all, err := e.List()
	if err != nil {
		return 0, err
	}
	gone := map[string]bool{}
	for _, s := range remove {
		gone[s.ID] = true
	}
	var stay []*Snapshot
	var prev *Snapshot
	lostPrev := false
	for _, s := range all {
		if gone[s.ID] {
			lostPrev = true
			continue
		}
		if lostPrev {
			// Its change list was relative to a snapshot that goes away.
			n := *s
			n.Sites, n.Placed, n.Removed = Hash{}, 0, 0
			if prev != nil {
				sites, err := e.Compare(prev, s)
				if err != nil {
					return 0, err
				}
				if len(sites) > 0 {
					for i := range sites {
						p, r := sites[i].Count()
						n.Placed += p
						n.Removed += r
					}
					b, _ := json.Marshal(sites)
					w := e.Store.NewWriter()
					if n.Sites, err = w.Put(b, Hash{}); err == nil {
						err = w.Commit()
					}
					w.Abort()
					if err != nil {
						return 0, err
					}
				}
			}
			if err := e.save(&n); err != nil {
				return 0, err
			}
			s, lostPrev = &n, false
		}
		stay = append(stay, s)
		prev = s
	}
	if len(stay) == 0 && len(all) > 0 {
		return 0, errors.New("refusing to remove every snapshot")
	}
	for id := range gone {
		if err := os.Remove(filepath.Join(e.Store.Dir, "snapshots", id+".json")); err != nil && !os.IsNotExist(err) {
			return 0, err
		}
	}
	keep, err := e.used(stay)
	if err != nil {
		return 0, err
	}
	return e.Store.GC(keep)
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
	unlock, err := e.Store.Lock(false, 30*time.Second) // or a snapshot being pruned could come back without its data
	if err != nil {
		return err
	}
	defer unlock()
	s, err := e.load(id)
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
