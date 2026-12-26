// Package config reads chunkback.toml and the server's own settings.
package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/kubaleroy/chunkback/internal/engine"
)

// Config is chunkback.toml. Relative paths are relative to the file.
type Config struct {
	World   string   `toml:"world"`
	Repo    string   `toml:"repo"`
	Every   string   `toml:"every"`
	Listen  string   `toml:"listen"`
	Restore bool     `toml:"allow_restore"`
	Pass    string   `toml:"password"`
	Hosts   []string `toml:"hosts"`
	Exclude []string `toml:"exclude"`
	Workers int      `toml:"workers"`

	RCON struct {
		Mode     string `toml:"mode"` // auto, on, off
		Addr     string `toml:"address"`
		Password string `toml:"password"`
		File     string `toml:"password_file"`
	} `toml:"rcon"`

	Keep struct {
		All    string `toml:"all"`
		Hourly string `toml:"hourly"`
		Daily  string `toml:"daily"`
		Weekly string `toml:"weekly"`
	} `toml:"keep"`

	path string
}

func Default() *Config {
	c := &Config{Every: "10m", Listen: "127.0.0.1:8427"}
	c.RCON.Mode = "auto"
	c.Keep.All, c.Keep.Hourly, c.Keep.Daily, c.Keep.Weekly = "2d", "14d", "180d", "forever"
	return c
}

// Load reads a config file and applies CHUNKBACK_* environment variables.
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		md, err := toml.DecodeFile(path, c)
		if err != nil {
			return nil, err
		}
		if u := md.Undecoded(); len(u) > 0 {
			return nil, fmt.Errorf("%s: unknown setting %q", path, u[0].String())
		}
		c.path, _ = filepath.Abs(path)
		c.World, c.Repo, c.RCON.File = c.rel(c.World), c.rel(c.Repo), c.rel(c.RCON.File)
	}
	for name, dst := range map[string]*string{
		"WORLD": &c.World, "REPO": &c.Repo, "EVERY": &c.Every, "LISTEN": &c.Listen, "PASSWORD": &c.Pass,
		"RCON": &c.RCON.Mode, "RCON_ADDRESS": &c.RCON.Addr, "RCON_PASSWORD": &c.RCON.Password, "RCON_PASSWORD_FILE": &c.RCON.File,
		"KEEP_ALL": &c.Keep.All, "KEEP_HOURLY": &c.Keep.Hourly, "KEEP_DAILY": &c.Keep.Daily, "KEEP_WEEKLY": &c.Keep.Weekly,
	} {
		if v, ok := os.LookupEnv("CHUNKBACK_" + name); ok {
			*dst = v
		}
	}
	if v, ok := os.LookupEnv("CHUNKBACK_ALLOW_RESTORE"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("CHUNKBACK_ALLOW_RESTORE: %w", err)
		}
		c.Restore = b
	}
	if v, ok := os.LookupEnv("CHUNKBACK_HOSTS"); ok {
		c.Hosts = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	}
	if v, ok := os.LookupEnv("CHUNKBACK_EXCLUDE"); ok {
		c.Exclude = strings.FieldsFunc(v, func(r rune) bool { return r == ',' })
	}
	return c, nil
}

func (c *Config) rel(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(filepath.Dir(c.path), p)
}

// Interval is the time between snapshots.
func (c *Config) Interval() (time.Duration, error) {
	d, err := engine.ParseAge(c.Every)
	if err != nil {
		return 0, fmt.Errorf("every: %w", err)
	}
	if d < time.Minute {
		return 0, fmt.Errorf("every: %s is too often; the minimum is 1m", c.Every)
	}
	return d, nil
}

// Policy reads the [keep] section.
func (c *Config) Policy() (engine.Policy, error) {
	var p engine.Policy
	for _, f := range []struct {
		name, val string
		dst       *time.Duration
	}{{"all", c.Keep.All, &p.All}, {"hourly", c.Keep.Hourly, &p.Hourly}, {"daily", c.Keep.Daily, &p.Daily}, {"weekly", c.Keep.Weekly, &p.Weekly}} {
		if f.name == "weekly" && (f.val == "forever" || f.val == "") {
			continue
		}
		d, err := engine.ParseAge(f.val)
		if err != nil {
			return p, fmt.Errorf("keep.%s: %w", f.name, err)
		}
		*f.dst = d
	}
	if p.Hourly < p.All || p.Daily < p.Hourly || p.Weekly != 0 && p.Weekly < p.Daily {
		return p, fmt.Errorf("keep: each of all, hourly, daily and weekly has to be at least as long as the one before")
	}
	return p, nil
}

// Console works out how to reach the server's console. In auto mode it reads
// server.properties next to the world, so the password lives in one place.
func (c *Config) Console() (addr, password string, err error) {
	if c.RCON.Mode == "off" {
		return "", "", nil
	}
	addr, password = c.RCON.Addr, c.RCON.Password
	if c.RCON.File != "" {
		b, err := os.ReadFile(c.RCON.File)
		if err != nil {
			return "", "", err
		}
		password = strings.TrimSpace(string(b))
	}
	props := properties(filepath.Join(filepath.Dir(c.World), "server.properties"))
	if props["enable-rcon"] == "true" && props["rcon.password"] != "" {
		if password == "" {
			password = props["rcon.password"]
		}
		if addr == "" {
			port := props["rcon.port"]
			if port == "" {
				port = "25575"
			}
			addr = "127.0.0.1:" + port
		}
	}
	if password == "" {
		addr = ""
	}
	if c.RCON.Mode == "on" && addr == "" {
		return "", "", fmt.Errorf("rcon.mode is on, but there is no address or password")
	}
	return addr, password, nil
}

func properties(path string) map[string]string {
	m := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		l := strings.TrimSpace(s.Text())
		if l == "" || l[0] == '#' || l[0] == '!' {
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			m[strings.TrimSpace(k)] = unescape(strings.TrimSpace(v))
		}
	}
	return m
}

// unescape handles the backslashes Java writes in front of : = # and !
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'u':
			if i+4 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+5], 16, 16); err == nil {
					b.WriteRune(rune(v))
					i += 4
					continue
				}
			}
			b.WriteByte('u')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
