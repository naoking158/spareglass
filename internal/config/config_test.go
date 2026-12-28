package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]func(*Config){
		"fps":     func(c *Config) { c.FPS = 0 },
		"scale":   func(c *Config) { c.RenderScale = 10 },
		"clients": func(c *Config) { c.MaxClients = 0 },
	}
	for name, mutate := range cases {
		c := Default()
		mutate(&c)
		if c.Validate() == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestUpdateCheckIsOnUnlessTheFileTurnsItOff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	p, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]bool{
		`{"fps": 30}`:                        true,
		`{"fps": 30, "update_check": false}`: false,
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.UpdateCheck != want {
			t.Errorf("%s: UpdateCheck = %v, want %v", body, cfg.UpdateCheck, want)
		}
	}
}
