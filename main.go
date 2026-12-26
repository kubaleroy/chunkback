// Chunkback keeps the history of a Minecraft Java world and brings back any
// part of it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/kubaleroy/chunkback/internal/config"
	"github.com/kubaleroy/chunkback/internal/engine"
	"github.com/kubaleroy/chunkback/internal/store"
	"github.com/kubaleroy/chunkback/internal/web"
	"github.com/kubaleroy/chunkback/internal/world"
)

var version = "dev"

const usage = `chunkback keeps the history of a Minecraft Java world and brings back any part of it.

Usage: chunkback [-c chunkback.toml] <command>

  init <world> [repo]             set up a repository and write chunkback.toml
  run                             take snapshots on schedule and serve the map
  snapshot [-m label] [-pin]      take a snapshot now
           [-full]                read every chunk, not only those marked as changed
  list [-v]                       list snapshots, with -v also the problems they met
  changes [from] [to]             what was built between two moments (default: the last day)

  restore area <when> <dimension> <x1> <z1> <x2> <z2> [-y low:high]
  restore player <when> <name> [-everything]
  restore world <when> [-newer]
                                  the world must be stopped; the old one is kept aside
  export <when> <folder>          write the world as it was to a new folder
  repair [-n]                     replace damaged chunks with their last good version

  pin <id> [label] | unpin <id>   never remove a snapshot | allow it again
  prune [-n]                      remove old snapshots now, as set in [keep]
  verify                          read back everything in the repository
  version

<when> is a snapshot id, "latest", an age such as 3h or 2d, or a time such as "2026-12-24 18:00".
`

const restoreUsage = `usage: chunkback restore area <when> <dimension> <x1> <z1> <x2> <z2> [-y low:high]
       chunkback restore player <when> <name> [-everything]
       chunkback restore world <when> [-newer]`

type app struct {
	cfg    *config.Config
	eng    *engine.Engine
	st     *store.Store
	policy engine.Policy
}

// parse reads flags and leaves reporting mistakes to main.
func parse(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(os.Stderr, usage)
	case err != nil:
		return fmt.Errorf("%w; see chunkback help", err)
	case fs.NArg() > 0 && fs.Name() != "chunkback":
		return fmt.Errorf("%s: unexpected %q; see chunkback help", fs.Name(), fs.Arg(0))
	}
	return err
}

func main() {
	err := run(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "chunkback:", err)
		if errors.Is(err, world.ErrInUse) {
			fmt.Fprintln(os.Stderr, "Stop the server first. Areas and players can also be restored while it runs, if RCON is enabled in server.properties.")
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("chunkback", flag.ContinueOnError)
	conf := fs.String("c", os.Getenv("CHUNKBACK_CONFIG"), "config file")
	if err := parse(fs, args); err != nil {
		return err
	}
	args = fs.Args()
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return flag.ErrHelp
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Print(usage)
		return nil
	case "version":
		v := version
		if b, ok := debug.ReadBuildInfo(); ok && v == "dev" && b.Main.Version != "" && b.Main.Version != "(devel)" {
			v = b.Main.Version
		}
		fmt.Println("chunkback", v)
		return nil
	case "init":
		return initRepo(args, *conf)
	}
	handlers := map[string]func(*app, []string) error{
		"run": serve, "snapshot": snapshot, "list": list, "changes": changes, "restore": restore, "export": export,
		"repair": repair, "pin": pin, "unpin": unpin, "prune": prune, "verify": verify,
	}
	h, ok := handlers[cmd]
	if !ok {
		return fmt.Errorf("unknown command %q; see chunkback help", cmd)
	}
	a, err := open(*conf, cmd == "run", cmd == "verify")
	if err != nil {
		return err
	}
	defer a.st.Close()
	return h(a, args)
}

func open(path string, create, quiet bool) (*app, error) {
	if path == "" {
		if _, err := os.Stat("chunkback.toml"); err == nil {
			path = "chunkback.toml"
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if cfg.World == "" || cfg.Repo == "" {
		return nil, errors.New("no chunkback.toml here. Run chunkback init <world>, or point to one with -c")
	}
	if create { // in a container there is no separate init step
		if _, err := world.Open(cfg.World); err != nil && !os.IsNotExist(errors.Unwrap(err)) {
			return nil, err
		}
		if err := store.Init(cfg.Repo); err != nil {
			return nil, err
		}
	}
	a := &app{cfg: cfg}
	if a.policy, err = cfg.Policy(); err != nil {
		return nil, err
	}
	addr, pass, err := cfg.Console()
	if err != nil {
		return nil, err
	}
	if a.st, err = store.Open(cfg.Repo); err != nil {
		return nil, err
	}
	if !quiet {
		for _, d := range a.st.Damaged() {
			fmt.Fprintln(os.Stderr, "chunkback: damaged:", d+". Everything else still works; chunkback verify says what is affected.")
		}
	}
	a.eng = engine.New(a.st, engine.Options{World: cfg.World, Exclude: cfg.Exclude, RCON: addr, RCONPassword: pass, Workers: cfg.Workers, Logf: logf})
	return a, nil
}

func logf(f string, v ...any) {
	fmt.Fprintf(os.Stderr, "%s "+f+"\n", append([]any{time.Now().Format("2006-01-02 15:04:05")}, v...)...)
}

func initRepo(args []string, conf string) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: chunkback init <world> [repo]")
	}
	w, err := world.Open(args[0])
	if err != nil {
		return err
	}
	repo := filepath.Join(filepath.Dir(w.Dir), "chunkback-repo")
	if len(args) == 2 {
		if repo, err = filepath.Abs(args[1]); err != nil {
			return err
		}
	}
	if conf == "" {
		conf = "chunkback.toml"
	}
	if _, err := os.Stat(conf); err == nil {
		return fmt.Errorf("%s already exists", conf)
	}
	if err := store.Init(repo); err != nil {
		return err
	}
	text := fmt.Sprintf(`world = %q
repo = %q

# How often "chunkback run" takes a snapshot.
every = "10m"

# Where the map is served. To reach it from other devices, put a proxy with
# HTTPS and a login in front, for example: tailscale serve --bg 8427
listen = "127.0.0.1:8427"

# Let the map restore things, not only show them.
allow_restore = false

# Ask for this password before showing the map.
# password = ""

# How long to keep snapshots: all of them, then one an hour, a day and a week.
[keep]
all = "2d"
hourly = "14d"
daily = "180d"
weekly = "forever"

# The server's console is used to save before a snapshot and to restore while
# the server runs. "auto" takes the settings from server.properties.
[rcon]
mode = "auto"
`, w.Dir, repo)
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		return err
	}
	fmt.Printf("World:      %s\nRepository: %s\nSettings:   %s\n", w.Dir, repo, conf)
	c, err := config.Load(conf)
	if err != nil {
		return err
	}
	if addr, _, _ := c.Console(); addr != "" {
		fmt.Println("Console:    RCON at " + addr + ", from server.properties")
	} else {
		fmt.Println("Console:    not available. Enable RCON in server.properties to restore while the server runs.")
	}
	fmt.Println("\nNext: chunkback snapshot, or chunkback run to keep going.")
	return nil
}

func report(s *engine.Snapshot) {
	fmt.Printf("%s  %d chunks, %d changed, %d new, %s added in %.1f s\n", s.ID, s.Chunks, s.Changed, s.NewChunk, size(s.Bytes), float64(s.Millis)/1000)
	for _, p := range s.Problems {
		fmt.Println("  ! " + p)
	}
}

func snapshot(a *app, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	label := fs.String("m", "", "label")
	pinned := fs.Bool("pin", false, "never remove it automatically")
	full := fs.Bool("full", false, "read every chunk, even those the region header says did not change")
	if err := parse(fs, args); err != nil {
		return err
	}
	s, err := a.eng.Snapshot(engine.SnapshotOptions{Reason: "manual", Label: *label, Pinned: *pinned, Full: *full})
	if err != nil {
		return err
	}
	report(s)
	return nil
}

func size(n int64) string {
	switch {
	case n < 10_000:
		return fmt.Sprintf("%d B", n)
	case n < 1_000_000:
		return fmt.Sprintf("%d kB", n/1000)
	case n < 10_000_000_000:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}

func list(a *app, args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	verbose := fs.Bool("v", false, "show problems")
	if err := parse(fs, args); err != nil {
		return err
	}
	all, err := a.eng.List()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTIME\tPLACED\tREMOVED\tADDED\t")
	for _, s := range all {
		note := s.Label
		if s.Pinned {
			note = strings.TrimSpace("[pinned] " + note)
		}
		if len(s.Problems) > 0 {
			note = strings.TrimSpace(note + fmt.Sprintf(" (%d problems)", len(s.Problems)))
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\n", s.ID, s.Time.Local().Format("Mon 2 Jan 2006 15:04"), s.Placed, s.Removed, size(s.Bytes), note)
	}
	w.Flush()
	st := a.st.Stats()
	fmt.Printf("%d snapshots, %s on disk\n", len(all), size(st.Bytes))
	if *verbose {
		for _, s := range all {
			for _, p := range s.Problems {
				fmt.Printf("%s  ! %s\n", s.ID, p)
			}
		}
	}
	return nil
}

func top(m map[string]int, n int) string {
	type kv struct {
		k string
		v int
	}
	var l []kv
	for k, v := range m {
		l = append(l, kv{strings.ReplaceAll(strings.TrimPrefix(k, "minecraft:"), "_", " "), v})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v || l[i].v == l[j].v && l[i].k < l[j].k })
	var out []string
	for i, e := range l {
		if i == n {
			out = append(out, "...")
			break
		}
		out = append(out, fmt.Sprintf("%d %s", e.v, e.k))
	}
	return strings.Join(out, ", ")
}

func changes(a *app, args []string) error {
	from, to := "1d", "latest"
	if len(args) > 0 {
		from = args[0]
	}
	if len(args) > 1 {
		to = args[1]
	}
	b, err := a.eng.Find(to)
	if err != nil {
		return err
	}
	s, err := a.eng.Find(from)
	if err != nil {
		all, e2 := a.eng.List()
		if e2 != nil || len(all) == 0 || len(args) > 0 {
			return err
		}
		s = all[0]
	}
	sites, err := a.eng.Compare(s, b)
	if err != nil {
		return err
	}
	const f = "Mon 2 Jan 15:04"
	fmt.Printf("From %s to %s:\n", s.Time.Local().Format(f), b.Time.Local().Format(f))
	if len(sites) == 0 {
		fmt.Println("  nothing was built")
	}
	for _, t := range sites {
		p, r := t.Count()
		fmt.Printf("\n%s  x %d to %d, y %d to %d, z %d to %d\n", strings.TrimPrefix(t.Dim, "minecraft:"), t.Min[0], t.Max[0], t.Min[1], t.Max[1], t.Min[2], t.Max[2])
		if p > 0 {
			fmt.Printf("  placed %d: %s\n", p, top(t.Placed, 6))
		}
		if r > 0 {
			fmt.Printf("  removed %d: %s\n", r, top(t.Removed, 6))
		}
		if len(t.Players) > 0 {
			fmt.Printf("  seen nearby: %s\n", strings.Join(t.Players, ", "))
		}
	}
	return nil
}

// flagsLast lets flags follow the other arguments, and keeps negative
// coordinates from being taken for flags.
func flagsLast(args []string) (rest, flags []string) {
	for i, s := range args {
		if len(s) > 1 && s[0] == '-' && (s[1] < '0' || s[1] > '9') {
			return args[:i], args[i:]
		}
	}
	return args, nil
}

func restore(a *app, args []string) error {
	args, flags := flagsLast(args)
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	y := fs.String("y", "", "height range, low:high")
	newer := fs.Bool("newer", false, "restore a world from a newer version of Minecraft than the current world")
	everything := fs.Bool("everything", false, "also position, health and ender chest")
	if err := parse(fs, flags); err != nil {
		return err
	}
	bad := errors.New(restoreUsage)
	if len(args) < 2 {
		return bad
	}
	s, err := a.eng.Find(args[1])
	if err != nil {
		return err
	}
	when := s.Time.Local().Format("Mon 2 Jan 2006 15:04")
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for range stop {
			fmt.Fprintln(os.Stderr, "finishing first, so that the world is not left half restored")
		}
	}()
	var res *engine.Result
	switch {
	case args[0] == "area" && len(args) == 7:
		ar := engine.Area{Dim: args[2]}
		for i, d := range []*int{&ar.X1, &ar.Z1, &ar.X2, &ar.Z2} {
			if *d, err = strconv.Atoi(args[3+i]); err != nil {
				return fmt.Errorf("%q is not a whole block coordinate", args[3+i])
			}
		}
		if *y != "" {
			ar.Height = true
			if _, err := fmt.Sscanf(*y, "%d:%d", &ar.Y1, &ar.Y2); err != nil {
				return fmt.Errorf("-y wants low:high, for example -y 60:120")
			}
		}
		res, err = a.eng.Restore(s, ar)
	case args[0] == "player" && len(args) == 3:
		res, err = a.eng.RestorePlayer(s, args[2], *everything)
	case args[0] == "world" && len(args) == 2:
		var aside string
		if res, aside, err = a.eng.RestoreWorld(s, *newer); err == nil {
			fmt.Println("The previous world is in " + aside + ". Delete it when you no longer need it.")
		}
	default:
		return bad
	}
	if err != nil {
		return err
	}
	fmt.Printf("Restored from %s.\n", when)
	if res.Live {
		if res.Blocks+res.Entities > 0 {
			fmt.Printf("%d blocks and %d decorations in %d chunks, placed by the running server.\n", res.Blocks, res.Entities, res.Chunks)
		}
	} else if res.Chunks > 0 {
		fmt.Printf("%d chunks.\n", res.Chunks)
	}
	if res.Differ > 0 {
		fmt.Printf("%d blocks still differ from the snapshot. Something may have changed them again meanwhile.\n", res.Differ)
	}
	if res.Missing > 0 {
		fmt.Printf("%d chunks were left alone because the snapshot does not have them.\n", res.Missing)
	}
	for _, n := range res.Notes {
		fmt.Println(n)
	}
	fmt.Println("The state before is snapshot " + res.Before + ".")
	return nil
}

func export(a *app, args []string) error {
	if len(args) != 2 {
		return errors.New("usage: chunkback export <when> <folder>")
	}
	s, err := a.eng.Find(args[0])
	if err != nil {
		return err
	}
	if err := a.eng.Export(s, args[1]); err != nil {
		return err
	}
	fmt.Printf("Wrote the world of %s to %s\n", s.Time.Local().Format("Mon 2 Jan 2006 15:04"), args[1])
	return nil
}

func repair(a *app, args []string) error {
	fs := flag.NewFlagSet("repair", flag.ContinueOnError)
	dry := fs.Bool("n", false, "only report")
	if err := parse(fs, args); err != nil {
		return err
	}
	bad, res, err := a.eng.Repair(*dry)
	if err != nil {
		return err
	}
	if len(bad) == 0 {
		fmt.Println("No damaged chunks.")
		return nil
	}
	for _, d := range bad {
		s := "has a good version"
		if !d.CanFix {
			s = "was never read successfully, so it cannot be repaired"
		}
		fmt.Printf("chunk %d, %d in %s %s\n", d.CX, d.CZ, d.Path, s)
	}
	if res != nil {
		fmt.Printf("Repaired %d chunks. The state before is snapshot %s.\n", res.Chunks, res.Before)
		for _, n := range res.Notes {
			fmt.Println(n)
		}
	}
	return nil
}

func pin(a *app, args []string) error {
	if len(args) < 1 {
		return errors.New("usage: chunkback pin <id> [label]")
	}
	s, err := a.eng.Find(args[0])
	if err != nil {
		return err
	}
	var label *string
	if len(args) > 1 {
		l := strings.Join(args[1:], " ")
		label = &l
	}
	if err := a.eng.SetPinned(s.ID, true, label); err != nil {
		return err
	}
	fmt.Printf("Snapshot %s will be kept until you unpin it.\n", s.ID)
	return nil
}

func unpin(a *app, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: chunkback unpin <id>")
	}
	s, err := a.eng.Find(args[0])
	if err != nil {
		return err
	}
	if err := a.eng.SetPinned(s.ID, false, nil); err != nil {
		return err
	}
	fmt.Printf("Snapshot %s can be removed again when it gets old.\n", s.ID)
	return nil
}

func prune(a *app, args []string) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	dry := fs.Bool("n", false, "only show what would be removed")
	if err := parse(fs, args); err != nil {
		return err
	}
	all, err := a.eng.List()
	if err != nil {
		return err
	}
	old := a.policy.Expired(all, time.Now())
	if *dry {
		for _, s := range old {
			fmt.Println(s.ID, s.Time.Local().Format("Mon 2 Jan 2006 15:04"), s.Label)
		}
		fmt.Printf("%d of %d snapshots would be removed\n", len(old), len(all))
		return nil
	}
	freed, err := a.eng.Remove(old)
	if err != nil {
		return err
	}
	fmt.Printf("Removed %d of %d snapshots, freed %s\n", len(old), len(all), size(freed))
	return nil
}

func verify(a *app, _ []string) error {
	unlock, err := a.st.Lock(false, 30*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	var progress func(done, total int)
	if st, err := os.Stderr.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		progress = func(done, total int) { fmt.Fprintf(os.Stderr, "\r%d of %d", done, total) }
	}
	broken, err := a.eng.Verify(progress)
	if progress != nil {
		fmt.Fprintf(os.Stderr, "\r%30s\r", "")
	}
	if err != nil {
		return err
	}
	if len(broken) == 0 {
		st := a.st.Stats()
		fmt.Printf("All %d pieces of data (%s) are intact.\n", st.Blobs, size(st.Bytes))
		return nil
	}
	for _, b := range broken {
		fmt.Println(b)
	}
	return fmt.Errorf("%d problems found", len(broken))
}

func serve(a *app, _ []string) error {
	every, err := a.cfg.Interval()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := web.New(a.eng, web.Options{Listen: a.cfg.Listen, AllowRestore: a.cfg.Restore, Password: a.cfg.Pass, Hosts: a.cfg.Hosts, Every: every, Version: version, Logf: logf})
	if err != nil {
		return err
	}
	web := make(chan error, 1)
	go func() { web <- srv.Run(ctx) }()
	logf("map on http://%s, a snapshot every %s", a.cfg.Listen, a.cfg.Every)
	timer := time.NewTimer(time.Second)
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return <-web
		case err := <-web:
			return err
		case <-timer.C:
		}
		next := time.Now().Add(every)
		s, err := a.eng.Snapshot(engine.SnapshotOptions{Reason: "schedule", SkipUnchanged: true, Progress: srv.Progress})
		srv.SetError(err)
		if sk := (*engine.Skipped)(nil); errors.As(err, &sk) {
			logf("nothing changed on disk since the last snapshot, but %v", err)
			err = nil
		}
		switch {
		case err != nil:
			logf("snapshot failed: %v", err)
		case s != nil:
			logf("snapshot %s: %d changed, %d new, %s added in %.1f s", s.ID, s.Changed, s.NewChunk, size(s.Bytes), float64(s.Millis)/1000)
			for _, p := range s.Problems {
				logf("  ! %s", p)
			}
		}
		if err == nil && time.Since(pruned) > 6*time.Hour {
			pruned = time.Now()
			if all, err := a.eng.List(); err == nil {
				if old := a.policy.Expired(all, time.Now()); len(old) > 0 || a.st.Stats().Packs > 200 { // merges small packs too
					if freed, err := a.eng.Remove(old); err != nil {
						logf("cleaning up failed: %v", err)
					} else {
						logf("removed %d old snapshots, freed %s", len(old), size(freed))
					}
				}
			}
		}
		timer.Reset(max(time.Until(next), time.Second))
	}
}
