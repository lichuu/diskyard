package migrate

import (
	"os"
	"path/filepath"
	"testing"
)

// No test may write the machine's own /etc/diskyard/agent.json.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "diskyard-migrate-test-")
	if err != nil {
		panic(err)
	}
	defaultAgentPolicyPath = filepath.Join(dir, "agent.json")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
