package engine

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"
)

// simulate runs the policy as chunkback run does, with a clock that only
// exists here, and returns what is left.
func simulate(p Policy, start time.Time, days int, every time.Duration, clock func(real time.Time) time.Time, pin func(i int) bool) (snaps, made []*Snapshot) {
	end := start.AddDate(0, 0, days)
	var pruned time.Time
	for now, i := start, 0; now.Before(end); now, i = now.Add(every), i+1 {
		t := clock(now).UTC().Truncate(time.Second)
		if n := len(snaps); n > 0 && !t.After(snaps[n-1].Time) {
			t = snaps[n-1].Time.Add(time.Second)
		}
		s := &Snapshot{ID: fmt.Sprint(i), Time: t, Pinned: pin(i)}
		snaps, made = append(snaps, s), append(made, s)
		if now.Sub(pruned) > 6*time.Hour {
			pruned = now
			gone := map[*Snapshot]bool{}
			for _, s := range p.Expired(snaps, clock(now)) {
				gone[s] = true
			}
			var left []*Snapshot
			for _, s := range snaps {
				if !gone[s] {
					left = append(left, s)
				}
			}
			snaps = left
		}
	}
	return snaps, made
}

func never(int) bool { return false }

func TestHalfAYearOfSnapshots(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Skip(err)
	}
	old := time.Local
	time.Local = loc
	defer func() { time.Local = old }()
	for _, start := range []time.Time{time.Date(2026, 1, 3, 7, 3, 0, 0, loc), time.Date(2026, 6, 20, 7, 3, 0, 0, loc)} { // both changes of the clock
		p := Policy{All: 48 * time.Hour, Hourly: 14 * 24 * time.Hour, Daily: 120 * 24 * time.Hour}
		left, made := simulate(p, start, 183, 10*time.Minute, func(r time.Time) time.Time { return r }, func(i int) bool { return i%5000 == 77 })
		now := made[len(made)-1].Time
		have := map[*Snapshot]bool{}
		for _, s := range left {
			have[s] = true
		}
		hours, days, weeks := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, s := range left {
			l := s.Time.Local()
			hours[s.Time.UTC().Format("2006-01-02 15")], days[l.Format("2006-01-02")] = true, true
			y, w := l.ISOWeek()
			weeks[fmt.Sprint(y, w)] = true
		}
		for _, s := range made {
			age, l := now.Sub(s.Time), s.Time.Local()
			y, w := l.ISOWeek()
			switch {
			case s.Pinned && !have[s]:
				t.Errorf("pinned %v is gone", l)
			case age <= p.All && !have[s]:
				t.Errorf("%v is gone although it is %v old", l, age)
			case age <= p.Hourly-time.Hour && !hours[s.Time.UTC().Format("2006-01-02 15")]:
				t.Errorf("nothing left of the hour of %v", l)
			case age <= p.Daily-24*time.Hour && !days[l.Format("2006-01-02")]:
				t.Errorf("nothing left of the day of %v", l)
			case !weeks[fmt.Sprint(y, w)]:
				t.Errorf("nothing left of the week of %v", l)
			}
		}
		// 48 h + 6 h of all, 12 days of 24, 106 days, 9 or 10 weeks, pins.
		if n := len(left); n < 700 || n > 54*6+13*24+107+11+8 {
			t.Errorf("%d snapshots left", n)
		}
	}
}

func TestClockJumps(t *testing.T) {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	p := DefaultPolicy
	p.Weekly = 365 * 24 * time.Hour
	at := func(day int) time.Time { return start.AddDate(0, 0, day) }
	for name, clock := range map[string]func(r time.Time) time.Time{
		"ten years ahead for a day": func(r time.Time) time.Time {
			if r.After(at(20)) && r.Before(at(21)) {
				return r.AddDate(10, 0, 0)
			}
			return r
		},
		"ten years ahead for good": func(r time.Time) time.Time {
			if r.After(at(20)) {
				return r.AddDate(10, 0, 0)
			}
			return r
		},
		"1970 for a day": func(r time.Time) time.Time {
			if r.After(at(20)) && r.Before(at(21)) {
				return time.Unix(0, 0).Add(r.Sub(at(20)))
			}
			return r
		},
		"1970 from the start": func(r time.Time) time.Time {
			if r.Before(at(20)) {
				return time.Unix(0, 0).Add(r.Sub(at(0)))
			}
			return r
		},
	} {
		left, made := simulate(p, start, 22, 30*time.Minute, clock, never)
		if left[len(left)-1] != made[len(made)-1] {
			t.Errorf("%s: the newest snapshot is gone", name)
		}
		// Whatever the clock says, each real day still has a snapshot.
		have := map[string]bool{}
		for _, s := range left {
			var i int
			fmt.Sscan(s.ID, &i)
			have[start.Add(time.Duration(i)*30*time.Minute).Format("01-02")] = true
		}
		if len(have) < 21 {
			t.Errorf("%s: only %d of 22 days left (%d snapshots)", name, len(have), len(left))
		}
	}
}

// Real data through the same: what stays can be read, and space comes back.
func TestCleaningUpFreesSpace(t *testing.T) {
	e, w := fakeWorld(t)
	r := rand.New(rand.NewSource(9))
	want := map[string]map[string]string{}
	now := time.Now()
	var pinned string
	for i := range 20 {
		x := r.Intn(3)
		writeRegion(t, filepath.Join(w, fmt.Sprintf("region/r.%d.1.mca", x)), region(x*32, 32, 200, i), past.Add(time.Duration(i)*time.Second))
		s := take(t, e, SnapshotOptions{Pinned: i == 5})
		if i == 5 {
			pinned = s.ID
		}
		want[s.ID] = worldContents(t, w)
	}
	all, _ := e.List()
	before := e.Store.Stats().Bytes
	old := Policy{All: time.Hour, Hourly: 2 * time.Hour, Daily: 3 * time.Hour, Weekly: 4 * time.Hour}.Expired(all, now.Add(48*time.Hour))
	freed, err := e.Remove(old)
	if err != nil {
		t.Fatal(err)
	}
	if after := e.Store.Stats().Bytes; freed < before-after || after > before/2 {
		t.Errorf("%d bytes before, %d after, %d freed", before, after, freed)
	}
	left, _ := e.List()
	if len(left) != 2 || left[0].ID != pinned || left[1].ID != all[len(all)-1].ID {
		t.Fatalf("%d left", len(left))
	}
	if bad, err := e.Verify(nil); err != nil || len(bad) > 0 {
		t.Fatal(bad, err)
	}
	for _, s := range left {
		sameContents(t, contents(t, e, s), want[s.ID])
	}
	if s, _ := e.SitesOf(left[1]); len(s) == 0 {
		t.Error("the list of changes was not worked out again")
	}
}
