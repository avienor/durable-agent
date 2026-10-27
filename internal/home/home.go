// Package home locates Iona's directory, where it keeps its state on disk.
package home

import (
	"os"
	"path/filepath"
)

// Dir returns $IONA_HOME, or ~/.iona when it is unset.
func Dir() (string, error) {
	if dir := os.Getenv("IONA_HOME"); dir != "" {
		return dir, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(userHome, ".iona"), nil
}
