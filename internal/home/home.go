package home

import (
	"os"
	"path/filepath"
)

// Dir returns $DURABLE_AGENT_HOME, or ~/.durable-agent when it is unset.
func Dir() (string, error) {
	if dir := os.Getenv("DURABLE_AGENT_HOME"); dir != "" {
		return dir, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(userHome, ".durable-agent"), nil
}
