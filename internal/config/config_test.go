package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, name, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(t.TempDir(), "repo")
	p := write(t, filepath.Join(dir, "chunkback.toml"), "world = \"świat\"\nrepo = '"+abs+"'\nevery = \"1h\"\nexclude = [\"a\"]\n[keep]\nweekly = \"52w\"\n")
	t.Setenv("CHUNKBACK_EVERY", "5m")
	t.Setenv("CHUNKBACK_ALLOW_RESTORE", "true")
	t.Setenv("CHUNKBACK_HOSTS", "a.example, b.example")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.World != filepath.Join(dir, "świat") || c.Repo != abs || !c.Restore || len(c.Hosts) != 2 || len(c.Exclude) != 1 {
		t.Errorf("%+v", c)
	}
	if d, err := c.Interval(); d != 5*time.Minute || err != nil {
		t.Error(d, err)
	}
	if k, err := c.Policy(); err != nil || k.All != 48*time.Hour || k.Weekly != 364*24*time.Hour {
		t.Errorf("%+v %v", k, err)
	}
	if _, err := Load(write(t, p, "wrold = \"x\"")); err == nil {
		t.Error("a misspelt setting passed")
	}
	t.Setenv("CHUNKBACK_ALLOW_RESTORE", "maybe")
	if _, err := Load(""); err == nil {
		t.Error("allow_restore=maybe passed")
	}
}

func TestBadTimes(t *testing.T) {
	for _, every := range []string{"", "10", "30s", "-5m", "0d", "1.5d", "d"} {
		c := Default()
		c.Every = every
		if d, err := c.Interval(); err == nil {
			t.Errorf("every = %q gave %v", every, d)
		}
	}
	c := Default()
	c.Keep.Hourly = "1d"
	if _, err := c.Policy(); err == nil {
		t.Error("hourly shorter than all passed")
	}
	c = Default()
	c.Keep.Daily = "-1d"
	if _, err := c.Policy(); err == nil {
		t.Error("a negative age passed")
	}
}

func TestConsole(t *testing.T) {
	dir := t.TempDir()
	c := Default()
	c.World = filepath.Join(dir, "world")
	if a, p, err := c.Console(); a+p != "" || err != nil {
		t.Error(a, p, err)
	}
	props := filepath.Join(dir, "server.properties")
	write(t, props, "#Minecraft server properties\r\nenable-rcon=true\r\nrcon.password=a\\=b\\u0041\\\\c\r\nrcon.port=25599\r\nmotd=\\u00A7x\r\n")
	if a, p, err := c.Console(); a != "127.0.0.1:25599" || p != `a=bA\c` || err != nil {
		t.Error(a, p, err)
	}
	c.RCON.Addr, c.RCON.File = "other:1", write(t, filepath.Join(dir, "pw"), "secret\n")
	if a, p, err := c.Console(); a != "other:1" || p != "secret" || err != nil {
		t.Error(a, p, err)
	}
	c.RCON.Mode = "off"
	if a, _, _ := c.Console(); a != "" {
		t.Error("not off")
	}
	write(t, props, "enable-rcon=false\nrcon.password=x\n")
	c = Default()
	c.World, c.RCON.Mode = filepath.Join(dir, "world"), "on"
	if _, _, err := c.Console(); err == nil {
		t.Error("on, but there is nothing to connect to")
	}
}
