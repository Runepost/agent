package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Without a machine-name, or with the ${HOSTNAME} of older sample configs, the
// host name is used.
func TestMachineNameDefaultsToHostname(t *testing.T) {
	h, _ := os.Hostname()
	want := strings.ToLower(strings.TrimSuffix(h, ".local"))
	for _, line := range []string{"", "machine-name: ${HOSTNAME}\n"} {
		dir := t.TempDir()
		raw := line + "sources: {github: {token-env: T, repo: o/n, assignee: a, machine-tag: \"${machine-name}\"}}\n"
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := Load(dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		if c.MachineName != want || c.Sources.GitHub.MachineTag != want {
			t.Errorf("%q: machine %q, tag %q, want %q", line, c.MachineName, c.Sources.GitHub.MachineTag, want)
		}
	}
}
