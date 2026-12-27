//go:build integration && unix

package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// piProbeExtension loads slower than the test's ready delay, records every
// message Pi submits and handles it, so no model is called.
const piProbeExtension = `const fs = require("node:fs");
module.exports = async (pi) => {
  await new Promise((resolve) => setTimeout(resolve, 5000));
  pi.on("input", (event) => {
    fs.appendFileSync(process.env.PROBE_OUT, JSON.stringify(event.text) + "\n");
    return { action: "handled" };
  });
};
`

// TestPiFreshSeatGetsItsFullPrompt starts the installed Pi, with the managed
// hooks, the way a fresh seat starts: the role prompt rides the startup nudge.
// Pi must submit it as one message, byte for byte, also when it starts slower
// than its ready delay, and the pane's launch command must not carry it.
func TestPiFreshSeatGetsItsFullPrompt(t *testing.T) {
	if !hasTmux() {
		t.Skip("tmux not installed")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("pi not installed")
	}
	hooks, err := filepath.Abs("../../bootstrap/packs/core/overlay/per-provider/pi/.pi/extensions/gc-hooks.js")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.SocketName = privateSocketName("pifresh")
	p := NewProviderWithConfig(cfg)
	socketPath := namedSocketPath(cfg.SocketName)
	t.Cleanup(func() {
		if err := p.TeardownServer(); err != nil && !errors.Is(err, ErrNoServer) {
			t.Errorf("tear down test tmux server: %v", err)
		}
		_ = os.Remove(socketPath)
	})

	dir := t.TempDir()
	probe := filepath.Join(dir, "probe.js")
	if err := os.WriteFile(probe, []byte(piProbeExtension), 0o600); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("BEGIN-OF-PROMPT\n")
	for i := range 1000 {
		fmt.Fprintf(&b, "line %04d of a synthetic role prompt, as long as a real one\n", i)
	}
	b.WriteString("END-OF-PROMPT")
	prompt := b.String()

	out := filepath.Join(dir, "submitted.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err = p.Start(ctx, "piseat", runtime.Config{
		Command: "pi --no-session --no-extensions --no-mcp --no-skills --no-context-files --no-approve" +
			" -e " + shellQuote(hooks) + " -e " + shellQuote(probe),
		WorkDir:      dir,
		ReadyDelayMs: 1000,
		ProcessNames: []string{"pi", "node", "bun"},
		Nudge:        prompt,
		Env: map[string]string{
			"GC_PROVIDER":         "pi",
			"GC_BIN":              "true",
			"PI_OFFLINE":          "1",
			"PI_CODING_AGENT_DIR": filepath.Join(dir, "agent"),
			"PROBE_OUT":           out,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	command, err := p.tm.run("display-message", "-t", paneTarget("piseat"), "-p", "#{pane_start_command}")
	if err != nil {
		t.Fatalf("reading the pane's launch command: %v", err)
	}
	if !strings.Contains(command, "gc-hooks.js") || strings.Contains(command, "OF-PROMPT") {
		t.Errorf("launch command has %d bytes, want the pi command without the prompt", len(command))
	}

	var raw []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(IdlePollInterval) {
		if raw, _ = os.ReadFile(out); strings.HasSuffix(string(raw), "\n") {
			break
		}
	}
	// A prompt split into several messages submits the rest right behind.
	time.Sleep(time.Second)
	if raw, err = os.ReadFile(out); err != nil {
		t.Fatalf("Pi submitted nothing: %v", err)
	}
	messages := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var got string
	if err := json.Unmarshal([]byte(messages[0]), &got); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || got != prompt {
		t.Fatalf("Pi submitted %d message(s), the first of %d bytes; want the one prompt of %d bytes", len(messages), len(got), len(prompt))
	}
}
