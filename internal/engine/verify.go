package engine

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"

	"github.com/kubaleroy/chunkback/internal/anvil"
)

// Verify reads everything back and says what is damaged and which snapshots
// that affects. The caller holds the repository lock.
func (e *Engine) Verify(progress func(done, total int)) ([]string, error) {
	if err := e.Store.Reload(); err != nil {
		return nil, err
	}
	bad := e.Store.Verify(progress)
	all, lost, err := e.list()
	if err != nil {
		return nil, err
	}
	out := e.Store.Damaged()
	for id, err := range lost {
		out = append(out, fmt.Sprintf("snapshot %s cannot be read: %v (%s)", id, err, filepath.Join("snapshots", id+".json")))
	}
	broken := func(h Hash) bool {
		if h.IsZero() {
			return false
		}
		_, b := bad[h]
		return b || !e.Store.Has(h)
	}
	hurt := map[Hash]bool{}
	type item struct {
		h    Hash
		name string
	}
	type place struct {
		tree Hash
		name string
	}
	regions := map[place][]item{} // damage inside a region, which many snapshots share
	first, last, count := map[string]string{}, map[string]string{}, map[string]int{}
	var names []string
	for _, s := range all {
		if s.damage != "" {
			out = append(out, fmt.Sprintf("snapshot %s: its description is damaged: %s", s.ID, s.damage))
		}
		found := map[Hash]bool{}
		note := func(h Hash, name string) {
			hurt[h], found[h] = true, true
			if count[name]++; count[name] == 1 {
				first[name] = s.ID
				names = append(names, name)
			}
			last[name] = s.ID
		}
		if broken(s.Sites) {
			note(s.Sites, "the list of changes")
		}
		t, err := e.TreeOf(s)
		if err != nil || broken(s.Tree) {
			hurt[s.Tree] = true
			out = append(out, fmt.Sprintf("snapshot %s: the list of its files is damaged, so it cannot be restored; to give it up, delete %s", s.ID, filepath.Join("snapshots", s.ID+".json")))
			continue
		}
		for _, f := range t.Files {
			for _, h := range f.Parts {
				if broken(h) {
					note(h, f.Path)
				}
			}
		}
		for _, r := range t.Regions {
			name := path.Join(r.Dir, r.Kind, anvil.FileName(r.X, r.Z))
			if broken(r.Tree) {
				note(r.Tree, "all of "+name)
				continue
			}
			key := place{r.Tree, name}
			items, known := regions[key]
			if !known {
				b, err := e.Store.Get(r.Tree)
				if err != nil {
					return nil, err
				}
				sl, err := decodeSlots(b)
				if err != nil {
					return nil, fmt.Errorf("%s in snapshot %s: %w", name, s.ID, err)
				}
				for i := range sl.Chunk {
					if broken(sl.Chunk[i]) {
						items = append(items, item{sl.Chunk[i], fmt.Sprintf("chunk %d, %d in %s", r.X*32+i&31, r.Z*32+i>>5, name)})
					}
					if broken(sl.Surface[i]) {
						items = append(items, item{sl.Surface[i], fmt.Sprintf("the map of chunk %d, %d in %s", r.X*32+i&31, r.Z*32+i>>5, name)})
					}
				}
				regions[key] = items
			}
			for _, it := range items {
				note(it.h, it.name)
			}
		}
		if n := len(found); n > 0 {
			out = append(out, fmt.Sprintf("snapshot %s: %d pieces of data are damaged", s.ID, n))
		}
	}
	const most = 100
	for i, n := range names {
		if i == most {
			out = append(out, fmt.Sprintf("... and %d more", len(names)-most))
			break
		}
		l := "damaged: " + n + ", in snapshot " + first[n]
		if count[n] > 1 {
			l = fmt.Sprintf("damaged: %s, in %d snapshots from %s to %s", n, count[n], first[n], last[n])
		}
		out = append(out, l)
	}
	if len(hurt) == 0 && len(lost) == 0 && len(out) > 0 {
		if keep, err := e.used(all); err == nil {
			for _, p := range e.Store.Unneeded(keep) {
				out = append(out, "no snapshot needs "+p+", so it can be deleted")
			}
		}
	}
	var unused []string
	for h, err := range bad {
		if !hurt[h] {
			unused = append(unused, fmt.Sprintf("unused data: %v", err))
		}
	}
	sort.Strings(unused)
	if len(unused) > most {
		unused = append(unused[:most], fmt.Sprintf("... and %d more pieces of unused data", len(unused)-most))
	}
	return append(out, unused...), nil
}
