package engine

import (
	"sort"
	"strconv"
	"strings"

	"github.com/kubaleroy/chunkback/internal/nbt"
	"github.com/kubaleroy/chunkback/internal/world"
)

// Item is a stack in a player's inventory.
type Item struct {
	Slot     string   `json:"slot"`
	ID       string   `json:"id"`
	Count    int      `json:"count"`
	Name     string   `json:"name,omitempty"`
	Enchants []string `json:"enchants,omitempty"`
	Contents []Item   `json:"contents,omitempty"` // of a shulker box or bundle
}

// PlayerView is what a player had on them.
type PlayerView struct {
	world.Player
	Level  int     `json:"level"`
	Health float64 `json:"health"`
	Items  []Item  `json:"items"`
	Ender  []Item  `json:"ender"`
}

// ViewPlayer reads a player's belongings from a snapshot.
func (e *Engine) ViewPlayer(s *Snapshot, who string) (*PlayerView, error) {
	p, f, err := e.FindPlayer(s, who)
	if err != nil {
		return nil, err
	}
	b, err := e.ReadFile(f)
	if err != nil {
		return nil, err
	}
	c, err := world.ParseDat(b)
	if err != nil {
		return nil, err
	}
	v := &PlayerView{Player: p, Level: c.Int("XpLevel"), Items: []Item{}, Ender: []Item{}}
	if h, ok := c["Health"].(float32); ok {
		v.Health = float64(h)
	}
	for _, it := range c.Items("Inventory", "inventory") {
		if i, ok := item(it); ok {
			i.Slot = slotName(i.Slot)
			v.Items = append(v.Items, i)
		}
	}
	if eq := c.Sub("equipment"); eq != nil { // armour moved here in 1.21.5
		for _, k := range []string{"head", "chest", "legs", "feet", "offhand"} {
			if i, ok := item(eq[k]); ok {
				i.Slot = k
				v.Items = append(v.Items, i)
			}
		}
	}
	for _, it := range c.Items("EnderItems", "ender_items") {
		if i, ok := item(it); ok {
			v.Ender = append(v.Ender, i)
		}
	}
	return v, nil
}

func slotName(s string) string {
	switch s {
	case "100":
		return "feet"
	case "101":
		return "legs"
	case "102":
		return "chest"
	case "103":
		return "head"
	case "-106":
		return "offhand"
	}
	return s
}

func item(v any) (Item, bool) {
	c, ok := nbt.Unwrap(v).(nbt.Compound)
	if !ok || c.Str("id") == "" {
		return Item{}, false
	}
	i := Item{ID: c.Str("id"), Count: c.Int("count", "Count")}
	if i.Count == 0 {
		i.Count = 1
	}
	if n, ok := nbt.Int(c["Slot"]); ok {
		i.Slot = strconv.Itoa(n)
	} else if n, ok := nbt.Int(c["slot"]); ok {
		i.Slot = strconv.Itoa(n)
	}
	comp := c.Sub("components")
	switch n := comp["minecraft:custom_name"].(type) {
	case string:
		i.Name = plainText(n)
	case nbt.Compound:
		i.Name = n.Str("text")
	}
	for _, k := range []string{"minecraft:enchantments", "minecraft:stored_enchantments"} {
		en := comp.Sub(k)
		if l := en.Sub("levels"); l != nil { // before 1.21.5
			en = l
		}
		for id, lvl := range en {
			if n, ok := nbt.Int(lvl); ok {
				i.Enchants = append(i.Enchants, strings.TrimPrefix(id, "minecraft:")+" "+strconv.Itoa(n))
			}
		}
	}
	sort.Strings(i.Enchants)
	for _, x := range comp.Items("minecraft:container") {
		if w, ok := nbt.Unwrap(x).(nbt.Compound); ok {
			if in, ok := item(w["item"]); ok {
				in.Slot = strconv.Itoa(w.Int("slot"))
				i.Contents = append(i.Contents, in)
			}
		}
	}
	for _, x := range comp.Items("minecraft:bundle_contents") {
		if in, ok := item(x); ok {
			i.Contents = append(i.Contents, in)
		}
	}
	return i, true
}

// plainText strips the JSON that wrapped custom names up to 1.21.4.
func plainText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 1 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	if _, rest, ok := strings.Cut(s, `"text":"`); ok {
		t, _, _ := strings.Cut(rest, `"`)
		return t
	}
	return s
}
