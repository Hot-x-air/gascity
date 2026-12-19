package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBeadsCircuitDirFor(t *testing.T) {
	runtimeDir := t.TempDir()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	tests := []struct {
		name string
		goos string
		env  map[string]string
		want string
	}{
		{"linux with a runtime dir", "linux", map[string]string{"XDG_RUNTIME_DIR": runtimeDir}, filepath.Join(runtimeDir, "gc", "beads-circuit")},
		{"an explicit directory wins", "linux", map[string]string{"XDG_RUNTIME_DIR": runtimeDir, beadsCircuitDirEnv: "/elsewhere"}, ""},
		{"no runtime dir", "linux", map[string]string{}, ""},
		{"relative runtime dir", "linux", map[string]string{"XDG_RUNTIME_DIR": "run/user"}, ""},
		{"missing runtime dir", "linux", map[string]string{"XDG_RUNTIME_DIR": filepath.Join(runtimeDir, "absent")}, ""},
		{"runtime dir is a file", "linux", map[string]string{"XDG_RUNTIME_DIR": file}, ""},
		{"darwin keeps the default", "darwin", map[string]string{"XDG_RUNTIME_DIR": runtimeDir}, ""},
		{"windows keeps the default", "windows", map[string]string{"XDG_RUNTIME_DIR": runtimeDir}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := beadsCircuitDirFor(tt.goos, env(tt.env)); got != tt.want {
				t.Fatalf("beadsCircuitDirFor = %q, want %q", got, tt.want)
			}
		})
	}
}

// A test binary must not export the override: beads' own tests choose their
// directory, and gc tests must not write under the developer's runtime dir.
func TestRedirectBeadsCircuitDirSkipsTestBinaries(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(beadsCircuitDirEnv, "")
	redirectBeadsCircuitDir()
	if got := os.Getenv(beadsCircuitDirEnv); got != "" {
		t.Fatalf("%s = %q in a test binary, want it left unset", beadsCircuitDirEnv, got)
	}
}
