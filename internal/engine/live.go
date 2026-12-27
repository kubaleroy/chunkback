package engine

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubaleroy/chunkback/internal/anvil"
	"github.com/kubaleroy/chunkback/internal/blocks"
	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/rcon"
	"github.com/kubaleroy/chunkback/internal/world"
)

// MaxLiveChunks limits a restore into a running server, which has to load
// every chunk.
const MaxLiveChunks = 1024

// stateKey spells a block state the same way whichever format it is stored in.
func stateKey(raw any) string {
	v := nbt.Unwrap(raw)
	c, ok := v.(nbt.Compound)
	if !ok {
		return world.StateName(raw)
	}
	props := c.Sub("Properties", "properties")
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(world.StateName(raw))
	for _, k := range keys {
		fmt.Fprintf(&b, ",%s=%v", k, props[k])
	}
	return b.String()
}

// fullKey is stateKey with the properties that 26.4 leaves out because they
// have their default value, to compare with chunks from older versions.
func fullKey(raw any) string {
	name := world.StateName(raw)
	def := blocks.Defaults(name)
	if len(def) == 0 {
		return stateKey(raw)
	}
	props := nbt.Compound{}
	for k, v := range def {
		props[k] = v
	}
	if c, ok := nbt.Unwrap(raw).(nbt.Compound); ok {
		for k, v := range c.Sub("Properties", "properties") {
			props[k] = v
		}
	}
	return stateKey(nbt.Compound{"Name": name, "Properties": props})
}

func property(raw any, name string) string {
	if c, ok := nbt.Unwrap(raw).(nbt.Compound); ok {
		if v := c.Sub("Properties", "properties").Str(name); v != "" {
			return v
		}
	}
	return blocks.Defaults(world.StateName(raw))[name]
}

func isWaterlogged(raw any) bool {
	return blocks.IsWater(world.StateName(raw)) || property(raw, "waterlogged") == "true"
}

func blockEntities(c *world.Chunk) map[[3]int]nbt.Compound {
	m := map[[3]int]nbt.Compound{}
	for _, b := range c.BlockEntities {
		n := nbt.Compound{}
		for k, v := range b {
			switch k {
			case "x", "y", "z", "keepPacked":
			default:
				n[k] = v
			}
		}
		m[[3]int{b.Int("x"), b.Int("y"), b.Int("z")}] = n
	}
	return m
}

// sameContents compares block entities. The game gives a chest whose loot has
// not been rolled yet a new seed when it places it, so that does not count.
func sameContents(a, b nbt.Compound) bool {
	if a["LootTable"] != nil && b["LootTable"] != nil {
		a, b = maps.Clone(a), maps.Clone(b)
		delete(a, "LootTableSeed")
		delete(b, "LootTableSeed")
	}
	return reflect.DeepEqual(a, b)
}

type cell struct {
	pos   [3]int
	raw   any
	be    nbt.Compound
	flows bool // there is water, lava or fire now
}

// cells lists the blocks in the area where want differs from have. wet are the
// ones that would wrongly keep the water that is there now.
//
// liquid says whether water, lava or fire is among what has to go or come.
// differ leaves out what grows, melts or flows and may have moved on by itself.
func cells(have, want *world.Chunk, a Area) (out []cell, wet [][3]int, liquid bool, differ int) {
	air := airFor(want)
	hb, wb := blockEntities(have), blockEntities(want)
	ys := map[int]bool{}
	for _, s := range have.Sections {
		ys[s.Y] = true
	}
	for _, s := range want.Sections {
		ys[s.Y] = true
	}
	order := make([]int, 0, len(ys))
	for y := range ys {
		order = append(order, y)
	}
	sort.Ints(order)
	key := stateKey
	if have.DataVersion != want.DataVersion {
		key = fullKey
	}
	keys := func(s *world.Section) []string {
		if s == nil {
			return []string{stateKey("minecraft:air")}
		}
		k := make([]string, len(s.Palette))
		for i := range s.Palette {
			k[i] = key(s.Palette[i].Raw)
		}
		return k
	}
	index := func(s *world.Section, i int) int {
		if s == nil || s.Idx == nil {
			return 0
		}
		return int(s.Idx[i])
	}
	for _, sy := range order {
		if sy*16+15 < a.Y1 || sy*16 > a.Y2 {
			continue
		}
		hs, ws := have.Section(sy), want.Section(sy)
		hk, wk := keys(hs), keys(ws)
		for i := range 4096 {
			p := [3]int{want.X*16 + i&15, sy*16 + i>>8, want.Z*16 + i>>4&15}
			if p[0] < a.X1 || p[0] > a.X2 || p[1] < a.Y1 || p[1] > a.Y2 || p[2] < a.Z1 || p[2] > a.Z2 {
				continue
			}
			hi, wi := index(hs, i), index(ws, i)
			if hk[hi] == wk[wi] && sameContents(hb[p], wb[p]) {
				continue
			}
			raw, was, name := air, "minecraft:air", "minecraft:air"
			if ws != nil {
				raw, name = ws.Palette[wi].Raw, ws.Palette[wi].Name
			}
			if hs != nil {
				was = hs.Palette[hi].Name
			}
			soaked := hs != nil && isWaterlogged(hs.Palette[hi].Raw) && !isWaterlogged(raw) && !blocks.IsAir(world.StateName(raw))
			if soaked {
				wet = append(wet, p)
			}
			if soaked || blocks.Compare(was, name) != blocks.Same {
				differ++
			}
			liquid = liquid || soaked || flows(was) || flows(name)
			be := wb[p]
			if be == nil && hb[p] != nil {
				be = nbt.Compound{} // has the game empty the container first, instead of dropping what is in it
			}
			out = append(out, cell{p, raw, be, flows(was)})
		}
	}
	return out, wet, liquid, differ
}

func flows(name string) bool {
	return name == "minecraft:water" || name == "minecraft:lava" || name == "minecraft:fire"
}

// decorations are entities that are part of a build and stay where they are put.
var decorations = map[string]bool{
	"minecraft:item_frame": true, "minecraft:glow_item_frame": true, "minecraft:painting": true,
	"minecraft:armor_stand": true, "minecraft:leash_knot": true, "minecraft:text_display": true,
	"minecraft:block_display": true, "minecraft:item_display": true, "minecraft:mannequin": true,
}

type entity struct {
	pos     [3]float64
	nbt     nbt.Compound
	version int     // DataVersion
	old     *entity // what has to go for this one
}

func (n entity) uuid() string {
	u, _ := n.nbt["UUID"].([]int32)
	if len(u) != 4 {
		return ""
	}
	h := fmt.Sprintf("%08x%08x%08x%08x", uint32(u[0]), uint32(u[1]), uint32(u[2]), uint32(u[3]))
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// restless are the parts of an entity that change without anybody touching it.
var restless = []string{"UUID", "Pos", "Motion", "Air", "Fire", "OnGround", "FallDistance", "fall_distance", "PortalCooldown",
	"TicksFrozen", "HasVisualFire", "HurtTime", "HurtByTimestamp", "DeathTime", "AbsorptionAmount", "Health", "Brain", "attributes",
	"FallFlying", "ItemDropChance", "TileX", "TileY", "TileZ", "block_pos",
	"current_impulse_context_reset_grace_time"}

func (n entity) sameContents(o entity) bool {
	a, b := maps.Clone(n.nbt), maps.Clone(o.nbt)
	for _, k := range restless {
		delete(a, k)
		delete(b, k)
	}
	for _, c := range []nbt.Compound{a, b} {
		for k := range c { // the notes of Paper and Spigot, such as the age
			if strings.HasPrefix(k, "Paper.") || strings.HasPrefix(k, "Spigot.") || strings.HasPrefix(k, "Bukkit.") || strings.HasPrefix(k, "WorldUUID") {
				delete(c, k)
			}
		}
		// -90 and 270 degrees are the same
		var turn []any
		for _, v := range c.Items("Rotation") {
			if f, ok := nbt.Unwrap(v).(float32); ok {
				v = math.Mod(math.Mod(float64(f), 360)+360, 360)
			}
			turn = append(turn, v)
		}
		c["Rotation"] = turn
	}
	return reflect.DeepEqual(a, b)
}

func (a Area) has(b [3]int) bool {
	return b[0] >= a.X1 && b[0] <= a.X2 && b[1] >= a.Y1 && b[1] <= a.Y2 && b[2] >= a.Z1 && b[2] <= a.Z2
}

func (n entity) id() string { return withNS(n.nbt.Str("id")) }

func withNS(s string) string {
	if !strings.Contains(s, ":") {
		return "minecraft:" + s
	}
	return s
}

func (n entity) block() [3]int {
	var b [3]int
	for i, v := range n.pos {
		b[i] = int(v)
		if v < float64(b[i]) {
			b[i]--
		}
	}
	return b
}

func (e *Engine) entities(h Hash) ([]entity, error) {
	if h.IsZero() {
		return nil, nil
	}
	b, err := e.Store.Get(h)
	if err != nil {
		return nil, err
	}
	d, err := nbt.Decode(b)
	if err != nil {
		return nil, err
	}
	var out []entity
	for _, it := range d.Root.Items("Entities", "entities") {
		c, ok := nbt.Unwrap(it).(nbt.Compound)
		if !ok {
			continue
		}
		pos := c.Items("Pos", "pos")
		if len(pos) != 3 || !decorations[withNS(c.Str("id"))] {
			continue
		}
		n := entity{nbt: c, version: d.Root.Int("DataVersion")}
		for i := range pos {
			n.pos[i], _ = nbt.Unwrap(pos[i]).(float64)
		}
		out = append(out, n)
	}
	return out, nil
}

// structure builds a structure file. Only the listed cells are placed; the
// game leaves everything else in the box alone.
func structure(dataVersion int, cs []cell, ents []entity) (file []byte, origin [3]int, err error) {
	lo, hi := [3]int{1 << 30, 1 << 30, 1 << 30}, [3]int{-1 << 30, -1 << 30, -1 << 30}
	grow := func(p [3]int) {
		for i, v := range p {
			lo[i], hi[i] = min(lo[i], v), max(hi[i], v)
		}
	}
	for _, c := range cs {
		grow(c.pos)
	}
	for _, n := range ents {
		grow(n.block())
	}
	ints := func(v ...int) nbt.List {
		l := nbt.List{Type: nbt.TagInt}
		for _, x := range v {
			l.Items = append(l.Items, int32(x))
		}
		return l
	}
	ids := map[string]int32{}
	var pal []any
	bl := nbt.List{Type: nbt.TagCompound}
	for _, c := range cs {
		k := stateKey(c.raw)
		id, ok := ids[k]
		if !ok {
			id = int32(len(pal))
			ids[k] = id
			pal = append(pal, nbt.Unwrap(c.raw))
		}
		b := nbt.Compound{"pos": ints(c.pos[0]-lo[0], c.pos[1]-lo[1], c.pos[2]-lo[2]), "state": id}
		if c.be != nil {
			b["nbt"] = c.be
		}
		bl.Items = append(bl.Items, b)
	}
	// Chunks shorten states without properties to a plain string from 26.4 on.
	// Structure files do not, but do use the new key names.
	pl := nbt.List{Type: nbt.TagCompound}
	for _, p := range pal {
		if s, ok := p.(string); ok {
			p = nbt.Compound{"id": s}
		}
		pl.Items = append(pl.Items, p)
	}
	el := nbt.List{Type: nbt.TagCompound}
	for _, n := range ents {
		b := n.block()
		el.Items = append(el.Items, nbt.Compound{
			"pos":      nbt.List{Type: nbt.TagDouble, Items: []any{n.pos[0] - float64(lo[0]), n.pos[1] - float64(lo[1]), n.pos[2] - float64(lo[2])}},
			"blockPos": ints(b[0]-lo[0], b[1]-lo[1], b[2]-lo[2]),
			"nbt":      n.nbt,
		})
	}
	raw, err := nbt.Encode(nbt.Compound{
		"DataVersion": int32(dataVersion),
		"size":        ints(hi[0]-lo[0]+1, hi[1]-lo[1]+1, hi[2]-lo[2]+1),
		"palette":     pl, "blocks": bl, "entities": el,
	})
	if err != nil {
		return nil, lo, err
	}
	var z bytes.Buffer
	g := gzip.NewWriter(&z)
	g.Write(raw)
	g.Close()
	return z.Bytes(), lo, nil
}

type placer struct {
	c      *rcon.Client
	world  string
	strict bool
	run    string
	n      int
	waited time.Duration // for entities to load
}

func unknownCommand(out string) bool {
	return strings.Contains(out, "<--[HERE]") || strings.Contains(out, "Unknown or incomplete")
}

// place loads a structure into the world and waits for the chunk if needed.
func (p *placer) place(dim string, file []byte, at [3]int) error {
	p.n++
	name := fmt.Sprintf("%s-%d", p.run, p.n)
	base := filepath.Join(p.world, "generated", "chunkback")
	for _, f := range []string{"structures", "structure"} { // the folder's name depends on the version
		dir := filepath.Join(base, f)
		if err := anvil.MkdirAll(dir); err != nil {
			return err
		}
		if err := anvil.WriteFileAtomic(filepath.Join(dir, name+".nbt"), file, 0o644); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		cmd := fmt.Sprintf("execute in %s run place template chunkback:%s %d %d %d none none 1.0 0", dim, name, at[0], at[1], at[2])
		if p.strict {
			cmd += " strict"
		}
		out, err := p.c.Run(cmd)
		if err != nil {
			return err
		}
		low := strings.ToLower(out)
		switch {
		case strings.Contains(low, "loaded template") || strings.Contains(low, "generated"):
			return nil
		case strings.Contains(low, "not loaded") && time.Now().Before(deadline):
			time.Sleep(200 * time.Millisecond)
			continue
		case p.strict && unknownCommand(out): // before 1.21.5
			p.strict = false
			continue
		case unknownCommand(out):
			return errors.New("the server has no /place template command (it came with Minecraft 1.19); stop the server and restore then")
		}
		return fmt.Errorf("the server refused: %s", out)
	}
}

// airFor spells air the way the game version that wrote c does: 26.4 shortened
// block states without properties from {Name: ...} to a plain string.
func airFor(c *world.Chunk) any {
	for _, s := range c.Sections {
		for _, p := range s.Palette {
			switch v := nbt.Unwrap(p.Raw).(type) {
			case string:
				return "minecraft:air"
			case nbt.Compound:
				if v.Str("Name") != "" {
					return nbt.Compound{"Name": "minecraft:air"}
				}
			}
		}
	}
	return "minecraft:air"
}

// RestoreLive puts an area back while the server is running. It writes the
// blocks that differ into structure files and has the server place them, so
// the server itself makes every change to its world.
func (e *Engine) RestoreLive(src *Snapshot, a Area) (res *Result, err error) {
	a.normalise()
	cx1, cz1, cx2, cz2 := a.X1>>4, a.Z1>>4, a.X2>>4, a.Z2>>4
	n := (cx2 - cx1 + 1) * (cz2 - cz1 + 1)
	if n > MaxLiveChunks {
		return nil, fmt.Errorf("the area is %d chunks; at most %d can be restored while the server is running", n, MaxLiveChunks)
	}
	c, err := e.Server()
	if err != nil {
		return nil, err
	}
	defer func() { c.Close() }()
	pre, w, done, err := e.begin(src, fmt.Sprintf("%s %d, %d to %d, %d", a.Dim, a.X1, a.Z1, a.X2, a.Z2))
	if err != nil {
		return nil, err
	}
	defer done()
	if pre.stale {
		return nil, fmt.Errorf("nothing was restored: %s", pre.Problems[0])
	}
	res = &Result{Before: pre.ID, Live: true}
	jobs, missing, err := e.plan(src, pre, a, new(int))
	if err != nil {
		return nil, err
	}
	if missing == n {
		return nil, fmt.Errorf("the snapshot or the world has no chunks in this area of %s", a.Dim)
	}
	if res.Missing = missing; missing > 0 {
		res.Notes = append(res.Notes, "some chunks of this area do not exist in the snapshot or in the world, or were not finished in the snapshot")
	}
	if len(jobs) == 0 {
		res.Notes = append(res.Notes, "nothing to do: the area already looks like that")
		return res, nil
	}
	run := fmt.Sprintf("r%d", time.Now().UnixNano()) // the server remembers structures by name
	p := &placer{c: c, world: w.Dir, strict: true, run: run}
	if _, err := os.Stat(e.journalPath()); err == nil {
		return nil, errors.New("nothing was restored: an earlier restore was cut off and the server could not be cleaned up yet; see the log")
	}
	var left []string
	log := &journal{path: e.journalPath(), Time: time.Now(), Area: a, From: src.ID, Before: pre.ID, Run: run}
	if err := log.save(); err != nil {
		return nil, fmt.Errorf("nothing was restored: %w", err)
	}
	defer func() {
		p.clean()
		if len(left) == 0 {
			os.Remove(log.path)
		}
	}()

	// undo runs a command that must not be left out, even if the connection is gone.
	undo := func(cmd string) {
		if len(left) == 0 {
			if _, err := c.Run(cmd); err == nil {
				return
			}
			if again, err := e.Server(); err == nil {
				c.Close()
				c = again
				if _, err := c.Run(cmd); err == nil {
					return
				}
			}
		}
		left = append(left, cmd)
	}
	defer func() {
		if len(left) > 0 {
			err = fmt.Errorf("%w. If the server still runs, clean up in its console with: %s", cmp.Or(err, errors.New("the connection to the server was lost")), strings.Join(left, "; "))
		}
	}()

	// Liquids would keep flowing into the area while the blocks go in, so time
	// stands still for the few seconds that takes.
	liquid := false
	for _, j := range jobs {
		liquid = liquid || j.liquid
	}
	if liquid {
		if q, err := c.Run("tick query"); err == nil && !unknownCommand(q) && !strings.Contains(q, "frozen") {
			log.Frozen = true
			if err := log.save(); err != nil {
				return res, err
			}
			defer undo("tick unfreeze")
			if _, err := c.Run("tick freeze"); err != nil {
				return res, err
			}
			now, err := e.snapshot(SnapshotOptions{transient: true})
			if err == nil && now.stale {
				err = errors.New(now.Problems[0])
			}
			if err != nil {
				return res, err
			}
			if jobs, _, err = e.plan(src, now, a, new(int)); err != nil {
				return res, err
			}
		}
	}
	held := map[[2]int]bool{} // the chunks we looked at, and whether we keep them loaded
	defer func() {
		for h, ours := range held {
			if !ours {
				continue
			}
			undo(forceload(a.Dim, "remove", h))
		}
	}()
	touched := map[[2]int]bool{}
	var last *Snapshot
	// Before 1.20.3 time cannot be stopped, so what still flows is replaced
	// until it stays away, as long as that helps.
	flowing := liquid && !log.Frozen
	for least, idle, round := 0, 0, 0; flowing && idle < 5 && round < 20; round++ {
		// First everything wet goes, while the walls around it still stand.
		n := 0
		var dry []job
		for _, j := range jobs {
			d := job{x: j.x, z: j.z, want: j.want, extra: true}
			for _, k := range j.cs {
				if k.flows {
					d.cs = append(d.cs, cell{k.pos, airFor(j.want), nbt.Compound{}, false})
				}
			}
			if n += len(d.cs); len(d.cs) > 0 {
				dry = append(dry, d)
			}
		}
		if n == 0 {
			break
		}
		if idle++; round == 0 || n < least {
			least, idle = n, 0
		}
		err := p.keepLoaded(a.Dim, dry, held, log)
		for i := 0; i < len(dry) && err == nil; i++ {
			err = e.placeJob(p, a.Dim, dry[i])
			touched[[2]int{dry[i].x, dry[i].z}] = true
		}
		time.Sleep(time.Second)
		var now *Snapshot
		if err == nil {
			now, err = e.snapshot(SnapshotOptions{transient: true})
		}
		if err == nil && now.stale {
			err = errors.New(now.Problems[0])
		}
		if err == nil {
			jobs, _, err = e.plan(src, now, a, new(int))
		}
		if err != nil {
			return res, fmt.Errorf("stopped after %d chunks: %w. Restore snapshot %s to undo", len(touched), err, pre.ID)
		}
	}
	least, idle, quiet := 0, 0, false
	for pass := 1; ; pass++ {
		// The game also waterlogs blocks from a source next to them, which may be
		// in another chunk. If that happened, take the water around them away
		// while they go in.
		var around, across []job
		if pass > 1 {
			if !p.strict {
				across = acrossBorders(jobs)
			}
			if around, err = e.waterAround(last, a.Dim, jobs); err != nil {
				return res, err
			}
		}
		all := slices.Concat(drain(jobs, around), jobs, across, around)
		if err := p.keepLoaded(a.Dim, all, held, log); err != nil {
			return res, fmt.Errorf("stopped after %d chunks: %w. Restore snapshot %s to undo", len(touched), err, pre.ID)
		}
		for _, j := range all {
			if err := e.placeJob(p, a.Dim, j); err != nil {
				return res, fmt.Errorf("stopped after %d chunks: %w. Restore snapshot %s to undo", len(touched), err, pre.ID)
			}
			if !j.extra {
				touched[[2]int{j.x, j.z}] = true
			}
			if pass == 1 && !j.extra {
				res.Blocks += len(j.cs)
				res.Entities += len(j.ents)
			}
		}
		res.Chunks = len(touched)
		// Read the world back to see whether it worked.
		now, err := e.snapshot(SnapshotOptions{transient: true})
		if err == nil && now.stale {
			err = errors.New(now.Problems[0])
		}
		if err != nil {
			res.Notes = append(res.Notes, "the blocks were placed, but the result could not be checked: "+err.Error())
			return res, nil
		}
		if jobs, _, err = e.plan(src, now, a, nil); err != nil {
			return res, err
		}
		last = now
		rest := 0
		res.Differ = 0
		for _, j := range jobs {
			rest += len(j.cs)
			res.Differ += j.differ
		}
		if !flowing {
			if len(jobs) == 0 || pass == 3 {
				break
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if len(jobs) == 0 && quiet {
			break
		}
		quiet = len(jobs) == 0
		if idle++; pass == 1 || rest < least {
			least, idle = rest, 0
		}
		if !quiet && idle >= 8 || pass >= 40 {
			res.Notes = append(res.Notes, fmt.Sprintf("%d blocks still differ because water or lava keeps flowing; if they do not go away by themselves, stop its source and restore again", rest))
			break
		}
		time.Sleep(time.Second) // lava moves every 1.5 seconds
	}
	stuck := 0
	if jobs, _, err = e.plan(src, last, a, &stuck); err != nil {
		return res, err
	}
	for _, j := range jobs {
		stuck += len(j.ents)
	}
	if stuck > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("%d item frames, paintings, armor stands or displays still differ from the snapshot", stuck))
	}
	if _, err := e.snapshot(SnapshotOptions{Reason: "after-restore", Label: "After restoring from " + src.Time.Local().Format("2 Jan 2006 15:04")}); err != nil {
		res.Notes = append(res.Notes, "no snapshot could be taken afterwards: "+err.Error())
	}
	return res, nil
}

// job is the work to do in one chunk.
type job struct {
	x, z   int
	want   *world.Chunk
	cs     []cell
	wet    [][3]int
	ents   []entity
	liquid bool
	differ int // blocks that differ in more than detail
	extra  bool
}

// acrossBorders puts neighbouring blocks of two chunks into one structure.
// Before 1.21.5, half a bed cannot be placed while the other half is missing.
func acrossBorders(jobs []job) (out []job) {
	all := map[[3]int]cell{}
	for _, j := range jobs {
		for _, c := range j.cs {
			all[c.pos] = c
		}
	}
	for _, j := range jobs {
		for _, d := range [][2]int{{1, 0}, {0, 1}} {
			n := job{x: j.x, z: j.z, want: j.want, extra: true}
			for _, c := range j.cs {
				q := [3]int{c.pos[0] + d[0], c.pos[1], c.pos[2] + d[1]}
				if o, ok := all[q]; ok && (q[0]>>4 != j.x || q[2]>>4 != j.z) {
					n.cs = append(n.cs, c, o)
				}
			}
			if len(n.cs) > 0 {
				out = append(out, n)
			}
		}
	}
	return out
}

// drain replaces everything that must not stay wet, and the water around it, by air.
func drain(jobs, around []job) (out []job) {
	for _, j := range jobs {
		d := job{x: j.x, z: j.z, want: j.want, extra: true}
		for _, p := range j.wet {
			d.cs = append(d.cs, cell{p, airFor(j.want), nbt.Compound{}, false})
		}
		if len(d.cs) > 0 {
			out = append(out, d)
		}
	}
	for _, j := range around {
		d := job{x: j.x, z: j.z, want: j.want, extra: true}
		for _, c := range j.cs {
			d.cs = append(d.cs, cell{c.pos, airFor(j.want), nbt.Compound{}, false})
		}
		out = append(out, d)
	}
	return out
}

// waterAround lists the blocks with water in them that touch a block which
// should be dry and that stay as they are now, grouped by chunk.
func (e *Engine) waterAround(now *Snapshot, dim string, jobs []job) (out []job, err error) {
	seen := map[[3]int]bool{}
	for _, j := range jobs {
		for _, c := range j.cs {
			seen[c.pos] = true
		}
	}
	t, err := e.TreeOf(now)
	if err != nil {
		return nil, err
	}
	at := map[[2]int]int{} // index in out, one job for each chunk
	be := map[[2]int]map[[3]int]nbt.Compound{}
	for _, j := range jobs {
		for _, w := range j.wet {
			for _, d := range [][3]int{{0, 1, 0}, {0, -1, 0}, {1, 0, 0}, {-1, 0, 0}, {0, 0, 1}, {0, 0, -1}} {
				p := [3]int{w[0] + d[0], w[1] + d[1], w[2] + d[2]}
				if seen[p] {
					continue
				}
				seen[p] = true
				cx, cz := p[0]>>4, p[2]>>4
				k, ok := at[[2]int{cx, cz}]
				if !ok {
					sl, err := e.regionSlots(t, dim, "region", cx>>5, cz>>5)
					if err != nil {
						return nil, err
					}
					n := job{x: cx, z: cz, extra: true}
					if i := anvil.Slot(cx, cz); sl != nil && !sl.Chunk[i].IsZero() {
						if n.want, err = e.chunk(sl.Chunk[i]); err != nil {
							return nil, err
						}
						be[[2]int{cx, cz}] = blockEntities(n.want)
					}
					k = len(out)
					at[[2]int{cx, cz}] = k
					out = append(out, n)
				}
				if out[k].want == nil {
					continue
				}
				if s := out[k].want.Section(p[1] >> 4); s != nil {
					if raw := s.At(p[1]&15<<8 | p[2]&15<<4 | p[0]&15).Raw; isWaterlogged(raw) {
						out[k].cs = append(out[k].cs, cell{p, raw, be[[2]int{cx, cz}][p], false})
					}
				}
			}
		}
	}
	return slices.DeleteFunc(out, func(j job) bool { return len(j.cs) == 0 }), nil
}

// plan compares the area in two snapshots and lists the chunks to change.
// Decorations are left out if stuck is nil; otherwise it is raised by the
// number of those that differ but cannot be put back.
func (e *Engine) plan(src, cur *Snapshot, a Area, stuck *int) (jobs []job, missing int, err error) {
	st, err := e.TreeOf(src)
	if err != nil {
		return nil, 0, err
	}
	ct, err := e.TreeOf(cur)
	if err != nil {
		return nil, 0, err
	}
	decorations := stuck != nil
	var now map[string]entity
	if decorations {
		if now, err = e.nearby(ct, a); err != nil {
			return nil, 0, err
		}
	}
	for rx := a.X1 >> 9; rx <= a.X2>>9; rx++ {
		for rz := a.Z1 >> 9; rz <= a.Z2>>9; rz++ {
			var sl [4]*Slots // terrain and entities, wanted and current
			for i, q := range []struct {
				t    *Tree
				kind string
			}{{st, "region"}, {ct, "region"}, {st, "entities"}, {ct, "entities"}} {
				if sl[i], err = e.regionSlots(q.t, a.Dim, q.kind, rx, rz); err != nil {
					return nil, 0, err
				}
				if sl[i] == nil {
					sl[i] = &Slots{}
				}
			}
			for i := range anvil.Slots {
				cx, cz := rx*32+i&31, rz*32+i>>5
				if cx < a.X1>>4 || cx > a.X2>>4 || cz < a.Z1>>4 || cz > a.Z2>>4 {
					continue
				}
				if sl[0].Chunk[i].IsZero() || sl[1].Chunk[i].IsZero() {
					missing++
					continue
				}
				same := sl[0].Chunk[i] == sl[1].Chunk[i]
				if same && (!decorations || sl[2].Chunk[i] == sl[3].Chunk[i]) {
					continue
				}
				want, err := e.chunk(sl[0].Chunk[i])
				if err != nil {
					return nil, 0, err
				}
				if !want.Full { // it holds air where the game had not generated anything yet
					missing++
					continue
				}
				j := job{x: cx, z: cz, want: want}
				if !same {
					have, err := e.chunk(sl[1].Chunk[i])
					if err != nil {
						return nil, 0, err
					}
					j.cs, j.wet, j.liquid, j.differ = cells(have, want, a)
				}
				if decorations {
					n := 0
					if j.ents, n, err = e.missingDecorations(sl[2].Chunk[i], sl[3].Chunk[i], a, now); err != nil {
						return nil, 0, err
					}
					*stuck += n
				}
				if len(j.cs)+len(j.ents) > 0 {
					jobs = append(jobs, j)
				}
			}
		}
	}
	return jobs, missing, nil
}

// nearby returns the decorations in and around an area by UUID, to notice those that moved.
func (e *Engine) nearby(t *Tree, a Area) (map[string]entity, error) {
	const more = 2
	out := map[string]entity{}
	x1, z1, x2, z2 := a.X1>>4-more, a.Z1>>4-more, a.X2>>4+more, a.Z2>>4+more
	for rx := x1 >> 5; rx <= x2>>5; rx++ {
		for rz := z1 >> 5; rz <= z2>>5; rz++ {
			sl, err := e.regionSlots(t, a.Dim, "entities", rx, rz)
			if err != nil {
				return nil, err
			}
			for i := range anvil.Slots {
				cx, cz := rx*32+i&31, rz*32+i>>5
				if sl == nil || cx < x1 || cx > x2 || cz < z1 || cz > z2 {
					continue
				}
				l, err := e.entities(sl.Chunk[i])
				if err != nil {
					return nil, err
				}
				for _, n := range l {
					if u := n.uuid(); u != "" {
						out[u] = n
					}
				}
			}
		}
	}
	return out, nil
}

// missingDecorations lists the decorations to put back in a chunk. One that is
// still there with other contents, or was moved, is replaced: for that it has
// to be in the area, too. stuck counts those that have to stay as they are.
func (e *Engine) missingDecorations(want, have Hash, a Area, now map[string]entity) (out []entity, stuck int, err error) {
	we, err := e.entities(want)
	if err != nil {
		return nil, 0, err
	}
	he, err := e.entities(have)
	if err != nil {
		return nil, 0, err
	}
	spot := func(n entity) string { return fmt.Sprint(n.id(), n.block(), n.nbt["Facing"], n.nbt["facing"]) }
	known := map[string]bool{} // still the same ones as in the snapshot
	for _, n := range we {
		if u := n.uuid(); u != "" {
			known[u] = true
		}
	}
	there := map[string][]entity{} // others in the same spots, put there by hand or by a restore
	for _, n := range he {
		if !known[n.uuid()] {
			there[spot(n)] = append(there[spot(n)], n)
		}
	}
	for _, n := range we {
		if !a.has(n.block()) {
			continue
		}
		old, ok := now[n.uuid()]
		if !ok {
			l := there[spot(n)]
			if len(l) == 0 {
				out = append(out, n)
				continue
			}
			k := max(0, slices.IndexFunc(l, n.sameContents)) // an equal one if there is one
			old = l[k]
			there[spot(n)] = slices.Delete(l, k, k+1)
		}
		switch {
		case spot(n) == spot(old) && (n.version != old.version || n.sameContents(old)):
			// Fine, or not comparable across versions.
		case !a.has(old.block()) || old.uuid() == "" || n.nbt["Passengers"] != nil || old.nbt["Passengers"] != nil:
			stuck++
		default:
			n.old = &old
			out = append(out, n)
		}
	}
	return out, stuck, nil
}

// keepLoaded keeps the chunks of all jobs loaded, after noting down which ones it adds.
func (p *placer) keepLoaded(dim string, jobs []job, held map[[2]int]bool, log *journal) error {
	var add [][2]int
	look := func(c [2]int) error {
		if _, ok := held[c]; ok {
			return nil
		}
		out, err := p.c.Run(forceload(dim, "query", c))
		if err != nil {
			return err
		}
		held[c] = false
		if strings.Contains(out, "is not marked") {
			add = append(add, c)
		}
		return nil
	}
	for _, j := range jobs {
		if err := look([2]int{j.x, j.z}); err != nil {
			return err
		}
		for _, n := range j.ents {
			if n.old != nil {
				b := n.old.block()
				if err := look([2]int{b[0] >> 4, b[2] >> 4}); err != nil {
					return err
				}
			}
		}
	}
	if len(add) == 0 {
		return nil
	}
	log.Forced = append(log.Forced, add...)
	if err := log.save(); err != nil {
		return err
	}
	for _, c := range add {
		held[c] = true
		if _, err := p.c.Run(forceload(dim, "add", c)); err != nil {
			return err
		}
	}
	return nil
}

// remove takes an entity away without drops. It reports false if the server
// does not know it, which can also mean that it has not loaded it yet.
func (p *placer) remove(n *entity) (bool, error) {
	for {
		out, err := p.c.Run("kill " + n.uuid())
		if err != nil {
			return false, err
		}
		if strings.Contains(out, "Killed") {
			return true, nil
		}
		if p.waited >= 5*time.Second {
			return false, nil
		}
		time.Sleep(100 * time.Millisecond)
		p.waited += 100 * time.Millisecond
	}
}

func (e *Engine) placeJob(p *placer, dim string, j job) error {
	var ents []entity
	for _, n := range j.ents {
		if n.old != nil {
			if gone, err := p.remove(n.old); err != nil {
				return err
			} else if !gone { // placing it anyway could make two of it
				continue
			}
		}
		ents = append(ents, n)
	}
	if len(j.cs)+len(ents) == 0 {
		return nil
	}
	f, at, err := structure(j.want.DataVersion, j.cs, ents)
	if err != nil {
		return err
	}
	return p.place(dim, f, at)
}

// clean removes the structure files, and their folders if nothing else is there.
func (p *placer) clean() {
	base := filepath.Join(p.world, "generated", "chunkback")
	for _, f := range []string{"structures", "structure"} {
		m, _ := filepath.Glob(filepath.Join(base, f, p.run+"-*.nbt"))
		half, _ := filepath.Glob(filepath.Join(base, f, ".chunkback-*.tmp")) // killed while writing one
		for _, x := range append(m, half...) {
			os.Remove(x)
		}
		os.Remove(filepath.Join(base, f))
	}
	os.Remove(base)
	os.Remove(filepath.Dir(base))
}
