package home

import (
	"path/filepath"
	"testing"
)

func TestDir(t *testing.T) {
	t.Setenv("HOME", "/home/someone")

	t.Setenv("IONA_HOME", "")
	if got, _ := Dir(); got != filepath.FromSlash("/home/someone/.iona") {
		t.Errorf("Dir() = %q, want ~/.iona", got)
	}

	t.Setenv("IONA_HOME", "/elsewhere")
	if got, _ := Dir(); got != "/elsewhere" {
		t.Errorf("Dir() with IONA_HOME = %q, want /elsewhere", got)
	}
}
