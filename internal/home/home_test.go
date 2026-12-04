package home

import (
	"path/filepath"
	"testing"
)

func TestDir(t *testing.T) {
	t.Setenv("HOME", "/home/someone")

	t.Setenv("DURABLE_AGENT_HOME", "")
	if got, _ := Dir(); got != filepath.FromSlash("/home/someone/.durable-agent") {
		t.Errorf("Dir() = %q, want ~/.durable-agent", got)
	}

	t.Setenv("DURABLE_AGENT_HOME", "/elsewhere")
	if got, _ := Dir(); got != "/elsewhere" {
		t.Errorf("Dir() with DURABLE_AGENT_HOME = %q, want /elsewhere", got)
	}
}
