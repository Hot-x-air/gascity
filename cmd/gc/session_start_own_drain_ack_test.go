package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// gc-snsf.80: the post-start clear must not erase a drain ack that the
// incarnation it just started has already written, but must still clear the
// residue an earlier incarnation left on the chair.

// fastAckStartProvider starts the session and then, before Start returns,
// writes the drain ack the way `gc runtime drain-ack` run by that new pane
// does: the requester stamp (digest of the pane's own GC_INSTANCE_TOKEN), the
// agent source and the flag. That is a patrol turn finishing before the
// controller commits the start.
type fastAckStartProvider struct {
	*runtime.Fake
	startedToken string
}

func (p *fastAckStartProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	if err := p.Fake.Start(ctx, name, cfg); err != nil {
		return err
	}
	p.startedToken = cfg.Env[runtime.InstanceTokenEnv]
	for _, kv := range [][2]string{
		{drainAckRequesterInstanceTokenKey, drainAckInstanceTokenDigest(p.startedToken)},
		{reconcilerDrainAckSourceKey, drainAckSourceAgentValue},
		{"GC_DRAIN_ACK", "1"},
	} {
		if err := p.SetMeta(name, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

func startOneForDrainAckTest(t *testing.T, sp runtime.Provider) int {
	t.Helper()
	store := beads.NewMemStore()
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 18, 14, 55, 0, time.UTC)}
	tp := TemplateParams{Command: "echo ready", SessionName: "boot", TemplateName: "helper"}
	bead, err := store.Create(beads.Bead{
		Title:  "helper",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":          "boot",
			"session_name_explicit": "true",
			"template":              "helper",
			"state":                 "asleep",
			"generation":            "1",
			"instance_token":        "tok-current",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return executePlannedStartsTraced(
		context.Background(),
		[]startCandidate{{info: sessiontest.SeedBead(t, bead), tp: tp, order: 0}},
		&config.City{Agents: []config.Agent{{Name: "helper"}}},
		map[string]TemplateParams{"boot": tp},
		sp,
		store,
		"",
		t.TempDir(),
		clk,
		events.Discard,
		5*time.Second,
		ioDiscard{},
		ioDiscard{}, nil,
	)
}

func TestExecutePlannedStartsKeepsDrainAckTheStartedIncarnationWrote(t *testing.T) {
	sp := &fastAckStartProvider{Fake: runtime.NewFake()}
	if woken := startOneForDrainAckTest(t, sp); woken != 1 {
		t.Fatalf("woken = %d, want 1", woken)
	}
	if sp.startedToken == "" {
		t.Fatal("start handed the runtime no GC_INSTANCE_TOKEN; the test cannot bind the ack")
	}
	if ack, _ := sp.GetMeta("boot", "GC_DRAIN_ACK"); ack != "1" {
		t.Fatalf("GC_DRAIN_ACK = %q, want the new incarnation's own ack kept", ack)
	}
	if src, _ := sp.GetMeta("boot", reconcilerDrainAckSourceKey); src != drainAckSourceAgentValue {
		t.Fatalf("ack source = %q, want %q kept", src, drainAckSourceAgentValue)
	}
	if got, want := metaOrEmpty(sp, "boot", drainAckRequesterInstanceTokenKey), drainAckInstanceTokenDigest(sp.startedToken); got != want {
		t.Fatalf("requester stamp = %q, want %q kept", got, want)
	}
}

func metaOrEmpty(sp runtime.Provider, name, key string) string {
	v, _ := sp.GetMeta(name, key)
	return v
}

func TestExecutePlannedStartsClearsAgentDrainAckFromAnEarlierIncarnation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stamp string
	}{
		{name: "stale stamp", stamp: drainAckInstanceTokenDigest("tok-previous-occupant")},
		{name: "no stamp", stamp: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := runtime.NewFake()
			if tc.stamp != "" {
				mustSetMeta(t, sp, "boot", drainAckRequesterInstanceTokenKey, tc.stamp)
			}
			mustSetMeta(t, sp, "boot", reconcilerDrainAckSourceKey, drainAckSourceAgentValue)
			mustSetMeta(t, sp, "boot", "GC_DRAIN_ACK", "1")

			if woken := startOneForDrainAckTest(t, sp); woken != 1 {
				t.Fatalf("woken = %d, want 1", woken)
			}
			for _, key := range []string{"GC_DRAIN_ACK", reconcilerDrainAckSourceKey, drainAckRequesterInstanceTokenKey} {
				if got, _ := sp.GetMeta("boot", key); got != "" {
					t.Fatalf("%s = %q, want cleared: an earlier incarnation's ack must not stop the new one", key, got)
				}
			}
		})
	}
}

func TestClearDrainAckResidueAfterStart(t *testing.T) {
	const name = "boot"
	seed := func(t *testing.T, source, stamp string) *runtime.Fake {
		t.Helper()
		sp := runtime.NewFake()
		if stamp != "" {
			mustSetMeta(t, sp, name, drainAckRequesterInstanceTokenKey, stamp)
		}
		mustSetMeta(t, sp, name, reconcilerDrainAckSourceKey, source)
		mustSetMeta(t, sp, name, "GC_DRAIN_ACK", "1")
		return sp
	}
	acked := func(sp *runtime.Fake) bool {
		v, _ := sp.GetMeta(name, "GC_DRAIN_ACK")
		return v == "1"
	}

	t.Run("own agent ack kept", func(t *testing.T) {
		sp := seed(t, drainAckSourceAgentValue, drainAckInstanceTokenDigest("tok-new"))
		if err := clearDrainAckResidueAfterStart(sp, name, "tok-new"); err != nil {
			t.Fatal(err)
		}
		if !acked(sp) {
			t.Fatal("own ack cleared")
		}
	})
	t.Run("reconciler ack cleared even with a matching stamp", func(t *testing.T) {
		sp := seed(t, reconcilerDrainAckSourceValue, drainAckInstanceTokenDigest("tok-new"))
		if err := clearDrainAckResidueAfterStart(sp, name, "tok-new"); err != nil {
			t.Fatal(err)
		}
		if acked(sp) {
			t.Fatal("reconciler ack kept")
		}
	})
	t.Run("empty started token clears", func(t *testing.T) {
		sp := seed(t, drainAckSourceAgentValue, drainAckInstanceTokenDigest(""))
		if err := clearDrainAckResidueAfterStart(sp, name, ""); err != nil {
			t.Fatal(err)
		}
		if acked(sp) {
			t.Fatal("ack kept without a token to bind to")
		}
	})
	t.Run("unreadable source clears", func(t *testing.T) {
		sp := seed(t, drainAckSourceAgentValue, drainAckInstanceTokenDigest("tok-new"))
		sp.GetMetaErrors[name] = map[string]error{reconcilerDrainAckSourceKey: errors.New("read failed")}
		if err := clearDrainAckResidueAfterStart(sp, name, "tok-new"); err != nil {
			t.Fatal(err)
		}
		if acked(sp) {
			t.Fatal("ack kept on an unreadable source")
		}
	})
	t.Run("unreadable stamp clears", func(t *testing.T) {
		sp := seed(t, drainAckSourceAgentValue, drainAckInstanceTokenDigest("tok-new"))
		sp.GetMetaErrors[name] = map[string]error{drainAckRequesterInstanceTokenKey: errors.New("read failed")}
		if err := clearDrainAckResidueAfterStart(sp, name, "tok-new"); err != nil {
			t.Fatal(err)
		}
		if acked(sp) {
			t.Fatal("ack kept on an unreadable stamp")
		}
	})
}
