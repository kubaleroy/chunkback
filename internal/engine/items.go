package engine

import (
	"encoding/json"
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
	i.Name = plainText(comp["minecraft:custom_name"])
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
	old := c.Sub("tag") // before 1.20.5
	if n := old.Sub("display")["Name"]; n != nil {
		i.Name = plainText(n)
	}
	for _, x := range append(old.Items("Enchantments"), old.Items("StoredEnchantments")...) {
		if en, ok := nbt.Unwrap(x).(nbt.Compound); ok {
			i.Enchants = append(i.Enchants, strings.TrimPrefix(en.Str("id"), "minecraft:")+" "+strconv.Itoa(en.Int("lvl")))
		}
	}
	for _, x := range append(old.Sub("BlockEntityTag").Items("Items"), old.Items("Items")...) {
		if in, ok := item(x); ok {
			i.Contents = append(i.Contents, in)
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

// plainText reads the letters out of a text component. Up to 1.21.4 custom
// names were JSON inside a string.
func plainText(v any) string {
	switch v := nbt.Unwrap(v).(type) {
	case string:
		var j any
		if v != "" && strings.ContainsRune("\"{[", rune(v[0])) && json.Unmarshal([]byte(v), &j) == nil {
			if t := jsonText(j); t != "" {
				return t
			}
		}
		return v
	case nbt.Compound:
		t := v.Str("text", "fallback", "translate")
		for _, x := range v.Items("extra") {
			t += plainText(x)
		}
		return t
	case nbt.List:
		t := ""
		for _, x := range v.Items {
			t += plainText(x)
		}
		return t
	}
	return ""
}

func jsonText(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case map[string]any:
		for _, k := range []string{"text", "fallback", "translate"} {
			if t, ok := v[k].(string); ok {
				return t + jsonText(v["extra"])
			}
		}
		return jsonText(v["extra"])
	case []any:
		t := ""
		for _, x := range v {
			t += jsonText(x)
		}
		return t
	}
	return ""
}
