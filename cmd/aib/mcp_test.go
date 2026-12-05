package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateMCPToken(t *testing.T) {
	t.Setenv(mcpTokenKey, "")
	path := filepath.Join(t.TempDir(), "sub", "mcp.env")
	tok, err := loadOrCreateMCPToken(path)
	if err != nil || len(tok) != 64 {
		t.Fatalf("create: %q %v", tok, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	again, err := loadOrCreateMCPToken(path)
	if err != nil || again != tok {
		t.Errorf("reuse: %q %v", again, err)
	}
	other := filepath.Join(t.TempDir(), "other.env")
	_ = os.WriteFile(other, []byte("FOO=bar\nAIB_MCP_TOKEN=\"quoted\"\n"), 0o600)
	if got, _ := loadOrCreateMCPToken(other); got != "quoted" {
		t.Errorf("parse: %q", got)
	}
	_ = os.WriteFile(other, []byte("FOO=bar\n"), 0o600)
	if _, err := loadOrCreateMCPToken(other); err == nil || !strings.Contains(err.Error(), "no AIB_MCP_TOKEN") {
		t.Errorf("missing key: %v", err)
	}
	t.Setenv(mcpTokenKey, "fromenv")
	if got, _ := loadOrCreateMCPToken(other); got != "fromenv" {
		t.Errorf("env: %q", got)
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{"127.0.0.1:1": true, "localhost:1": true, "[::1]:1": true, "0.0.0.0:1": false, ":8091": false, "10.0.0.1:1": false} {
		if got := isLoopback(addr); got != want {
			t.Errorf("%s: %v", addr, got)
		}
	}
}
