package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/orders"
)

// providerOwnedHealthFixture is a city with one provider-owned rig whose
// provider script records each op it is asked to run.
func providerOwnedHealthFixture(t *testing.T, rigExtra string) (city, rig, logPath string) {
	t.Helper()
	city = t.TempDir()
	rig = filepath.Join(city, "rigs", "r1")
	if err := os.MkdirAll(rig, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath = filepath.Join(city, "provider.log")
	provider := filepath.Join(city, "gc-beads-bd.sh")
	if err := os.WriteFile(provider, []byte("#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$GC_TEST_PROVIDER_LOG\"\n"), 0o755); err != nil { //nolint:gosec // fixture must be executable
		t.Fatal(err)
	}
	t.Setenv("GC_TEST_PROVIDER_LOG", logPath)
	t.Setenv("GC_SUSPENDED", "")
	toml := "[beads]\nprovider = \"exec:" + provider + "\"\n[[rigs]]\nname = \"r1\"\npath = \"rigs/r1\"\n" + rigExtra
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte(toml), 0o644); err != nil { //nolint:gosec // fixture
		t.Fatal(err)
	}
	if err := persistProviderScopeOwnership(city, rig, providerScopeIntent{Transport: "direct", Target: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := markProviderScopeOwnershipReady(city, rig); err != nil {
		t.Fatal(err)
	}
	return city, rig, logPath
}

func providerOpsLogged(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func stubBeadsScopeIdleRetired(t *testing.T, retired bool) {
	t.Helper()
	old := beadsScopeIdleRetired
	t.Cleanup(func() { beadsScopeIdleRetired = old })
	beadsScopeIdleRetired = func(string) bool { return retired }
}

// A health pass pings a scope whose proxy is expected up, and leaves alone a
// scope whose proxy retired on its idle timeout: that is healthy, and a ping
// would restart it.
func TestProviderOwnedHealthSkipsAnIdleRetiredScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retired  bool
		wantPing bool
	}{
		{name: "expected up", wantPing: true},
		{name: "idle-retired", retired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city, _, logPath := providerOwnedHealthFixture(t, "")
			stubBeadsScopeIdleRetired(t, tc.retired)
			if err := runProviderOwnedScopesLifecycleOp(city, "health"); err != nil {
				t.Fatal(err)
			}
			if got := providerOpsLogged(t, logPath) == "health"; got != tc.wantPing {
				t.Fatalf("health ran = %v, want %v (ops %q)", got, tc.wantPing, providerOpsLogged(t, logPath))
			}
		})
	}
}

// A suspended rig gets no start and no health op. A retiring op still visits
// it when its pair may be running, but skips a proxied suspended scope whose
// pair is already down.
func TestProviderOwnedLifecycleLeavesASuspendedRigCold(t *testing.T) {
	city, rig, logPath := providerOwnedHealthFixture(t, "suspended_on_start = true\n")
	t.Setenv("GC_SUSPENDED", "")
	stubBeadsScopeIdleRetired(t, false)
	for _, op := range []string{"health", "start"} {
		roots, err := providerOwnedLifecycleScopeRoots(city, op)
		if err != nil {
			t.Fatal(err)
		}
		for _, root := range roots {
			if samePath(root, rig) {
				t.Fatalf("op %q visits the suspended rig: %v", op, roots)
			}
		}
	}
	if err := runProviderOwnedScopesLifecycleOp(city, "health"); err != nil {
		t.Fatal(err)
	}
	if ops := providerOpsLogged(t, logPath); ops != "" {
		t.Fatalf("a suspended rig was health-checked: %q", ops)
	}
	roots, err := providerOwnedLifecycleScopeRoots(city, "stop")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, root := range roots {
		found = found || samePath(root, rig)
	}
	if !found {
		t.Fatalf("stop does not visit the suspended rig: %v", roots)
	}
}

// A retiring op skips a suspended proxied scope whose pair is already down,
// but still visits it while its pair is live.
func TestProviderOwnedLifecycleStopSkipsAColdSuspendedProxiedRig(t *testing.T) {
	city, rig, _ := providerOwnedHealthFixture(t, "suspended_on_start = true\n")
	t.Setenv("GC_SUSPENDED", "")
	live := false
	old := suspendedScopePair
	t.Cleanup(func() { suspendedScopePair = old })
	suspendedScopePair = func(root string) (bool, bool) {
		if samePath(root, rig) {
			return true, live
		}
		return false, false
	}
	hasRig := func(roots []string) bool {
		for _, root := range roots {
			if samePath(root, rig) {
				return true
			}
		}
		return false
	}
	roots, err := providerOwnedLifecycleScopeRoots(city, "stop")
	if err != nil {
		t.Fatal(err)
	}
	if hasRig(roots) {
		t.Fatalf("stop visits a cold suspended proxied rig: %v", roots)
	}
	live = true
	roots, err = providerOwnedLifecycleScopeRoots(city, "stop")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRig(roots) {
		t.Fatalf("stop does not visit a suspended proxied rig whose pair is live: %v", roots)
	}
}

// A suspended city leaves every scope out of start and health.
func TestProviderOwnedLifecycleLeavesASuspendedCityCold(t *testing.T) {
	city, _, _ := providerOwnedHealthFixture(t, "")
	t.Setenv("GC_SUSPENDED", "1")
	roots, err := providerOwnedLifecycleScopeRoots(city, "health")
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 0 {
		t.Fatalf("health visits %v in a suspended city, want nothing", roots)
	}
}

// An exec order's script may still hold the rig list from before a suspend. Its
// late `gc bd` call on a suspended proxied scope is refused; a session's or an
// operator's is not.
func TestOrderRunBdRefusalLeavesASuspendedProxiedRigCold(t *testing.T) {
	city, rig, _ := providerOwnedHealthFixture(t, "suspended_on_start = true\n")
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(city, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	proxied := true
	old := suspendedScopePair
	t.Cleanup(func() { suspendedScopePair = old })
	suspendedScopePair = func(string) (bool, bool) { return proxied, false }

	dispatched := testOrderOutcomeFile(t, true)
	manual := testOrderOutcomeFile(t, false)
	stale := testOrderOutcomeFile(t, true)
	if err := stale.remove(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		orderRun string
		root     string
		proxied  bool
		want     bool
	}{
		{name: "dispatched order, suspended rig", orderRun: dispatched.path, root: rig, proxied: true, want: true},
		{name: "manual order with outcome file", orderRun: manual.path, root: rig, proxied: true},
		{name: "session inheriting a finished dispatch's environment", orderRun: stale.path, root: rig, proxied: true},
		{name: "session or operator", root: rig, proxied: true},
		{name: "dispatched order, running city", orderRun: dispatched.path, root: city, proxied: true},
		{name: "dispatched order, store with no proxy", orderRun: dispatched.path, root: rig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(orders.ExecOutcomeFileEnv, tc.orderRun)
			proxied = tc.proxied
			if msg, refused := orderRunBdRefusal(city, cfg, tc.root); refused != tc.want {
				t.Fatalf("refused = %v (%q), want %v", refused, msg, tc.want)
			}
		})
	}
}

func TestOrderRunBdRefusalBeforeScopeProbe(t *testing.T) {
	city, rig, _ := providerOwnedHealthFixture(t, "prefix = \"r1\"\nsuspended_on_start = true\n")
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(city, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(city)
	t.Setenv("GC_RIG", "")
	t.Setenv(orders.ExecOutcomeFileEnv, testOrderOutcomeFile(t, true).path)
	oldPair, oldProbe := suspendedScopePair, bdBeadExists
	t.Cleanup(func() { suspendedScopePair, bdBeadExists = oldPair, oldProbe })
	suspendedScopePair = func(root string) (bool, bool) { return root == rig, false }
	bdBeadExists = func(_ string, _ *config.City, target execStoreTarget, _ string) bool {
		t.Fatalf("scope resolution probed store %s before refusing the command", target.ScopeRoot)
		return false
	}

	// comment has no deterministic subject route, so this would probe r1
	// before selecting it or falling back to the city.
	_, err = resolveBdScopeTarget(cfg, city, "", []string{"comment", "r1-abc", "hello"}, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), rig+" is suspended; not running bd") {
		t.Fatalf("scope resolution error = %v, want refusal for %s", err, rig)
	}
}

func testOrderOutcomeFile(t *testing.T, dispatched bool) *orderOutcomeFile {
	t.Helper()
	var f *orderOutcomeFile
	var err error
	if dispatched {
		f, err = newDispatchedOrderOutcomeFile()
	} else {
		f, err = newOrderOutcomeFile()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.remove(); err != nil {
			t.Error(err)
		}
	})
	return f
}
