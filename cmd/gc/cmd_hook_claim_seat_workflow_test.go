package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// gc-snsf.416: a sweep retired a reviewer's drain step between its do-work close
// and its next claim, and the seat claimed another workflow instead of draining.
func TestDoHookClaimPoolSeatStaysInItsWorkflowAfterStepClose(t *testing.T) {
	step := func(id, root, ref, status string) beads.Bead {
		return beads.Bead{ID: id, Status: status, Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey: root,
			beadmeta.StepRefMetadataKey:    "mol-do-work." + ref,
			beadmeta.RoutedToMetadataKey:   "worker",
		}}
	}
	otherA := step("other-a", "root-2", "do-work", "open")
	otherB := step("other-b", "root-3", "do-work", "open")
	ownDrain := step("own-drain", "root-1", "drain", "open")

	for _, tc := range []struct {
		name        string
		lastClaim   string
		own         []beads.Bead // the last claim's workflow
		ready       []beads.Bead // the work query, in order
		wantClaimed string       // "" wants a drain
	}{
		{
			name:      "retired drain step drains",
			lastClaim: "own-work",
			own:       []beads.Bead{step("own-work", "root-1", "do-work", "closed"), step("own-drain", "root-1", "drain", "closed")},
			ready:     []beads.Bead{otherA, otherB},
		},
		{
			name:        "open drain step beats another root",
			lastClaim:   "own-work",
			own:         []beads.Bead{step("own-work", "root-1", "do-work", "closed"), ownDrain},
			ready:       []beads.Bead{otherA, ownDrain},
			wantClaimed: "own-drain",
		},
		{
			name:        "workflow without a drain step keeps claiming",
			lastClaim:   "own-work",
			own:         []beads.Bead{step("own-work", "root-1", "do-work", "closed")},
			ready:       []beads.Bead{otherA},
			wantClaimed: "other-a",
		},
		{
			name:        "released step keeps claiming",
			lastClaim:   "own-work",
			own:         []beads.Bead{step("own-work", "root-1", "do-work", "open"), ownDrain},
			ready:       []beads.Bead{otherA},
			wantClaimed: "other-a",
		},
		{
			name:        "new seat takes the queued work",
			ready:       []beads.Bead{otherA},
			wantClaimed: "other-a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := json.Marshal(tc.ready)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			store := beads.NewMemStoreFrom(0, tc.own, nil)
			var claimed []string
			drains := 0
			ops := hookClaimOps{
				Runner: func(string, string) (string, error) { return string(output), nil },
				Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
					claimed = append(claimed, beadID)
					return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
				},
				WorkflowStore: func(context.Context, string, []string, string, string) beads.Store { return store },
				InputVerdict: func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
					return workflowInputVerdict{}, nil
				},
				DrainAck: func(io.Writer) error {
					drains++
					return nil
				},
				ListContinuation:  func(context.Context, string, []string, string, string) ([]beads.Bead, error) { return nil, nil },
				ResolveWorkBranch: func(hookClaimWorkTree) string { return "" },
				StampWorkMeta: func(context.Context, string, []string, string, string, map[string]string) error {
					return nil
				},
				PublishRunMap: func(string, string, ...string) error { return nil },
			}

			// Twice: the worker prompt re-checks after a drain answer.
			claims := 2
			if tc.wantClaimed != "" {
				claims = 1
			}
			for range claims {
				var stdout, stderr bytes.Buffer
				code := doHookClaim("query", "/rig", hookClaimOptions{
					Assignee:     "worker-1",
					RouteTargets: []string{"worker"},
					DrainAck:     true,
					JSON:         true,
					PoolSeat:     hookPoolSeat{LastClaim: tc.lastClaim},
				}, ops, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("doHookClaim = %d, want 0 (stderr=%q)", code, stderr.String())
				}
			}

			if tc.wantClaimed == "" {
				if len(claimed) != 0 || drains != 2 {
					t.Fatalf("claimed %v with %d drains, want no claim and 2 drains", claimed, drains)
				}
				return
			}
			if len(claimed) != 1 || claimed[0] != tc.wantClaimed || drains != 0 {
				t.Fatalf("claimed %v with %d drains, want %q and no drain", claimed, drains, tc.wantClaimed)
			}
		})
	}
}

// The last claim may live in another store than the work on offer, and a store
// that cannot be read must not free the seat.
func TestClaimHookWorkPoolSeatStaysInItsWorkflowAcrossStores(t *testing.T) {
	step := func(id, ref string) beads.Bead {
		return beads.Bead{ID: id, Status: "closed", Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey: "root-1",
			beadmeta.StepRefMetadataKey:    "mol-do-work." + ref,
		}}
	}
	for _, tc := range []struct {
		name       string
		city       beads.Store
		wantReason string
		wantDrains int
	}{
		{
			name:       "rig work waits for another seat",
			city:       beads.NewMemStoreFrom(0, []beads.Bead{step("own-work", "do-work"), step("own-drain", "drain")}, nil),
			wantReason: hookClaimReasonNoWork,
			wantDrains: 1,
		},
		{
			name:       "unreadable last claim asks for a retry",
			city:       unreadableClaimStore{beads.NewMemStore()},
			wantReason: hookClaimReasonDeadline,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := []hookStore{{dir: "city", env: []string{"S=city"}}, {dir: "riga", env: []string{"S=riga"}, rig: "riga"}}
			run := func(_, dir string, _ []string) (string, error) {
				if dir == "riga" {
					return `[{"id":"rig-work","status":"open","metadata":{"gc.routed_to":"worker","gc.root_bead_id":"root-2"}}]`, nil
				}
				return `[]`, nil
			}
			drains := 0
			ops := hookClaimOps{
				Claim: func(_ context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
					t.Errorf("claimed %s from another workflow", beadID)
					return beads.Bead{}, false, nil
				},
				WorkflowStore: func(_ context.Context, dir string, _ []string, _, _ string) beads.Store {
					if dir == "city" {
						return tc.city
					}
					return beads.NewMemStore()
				},
				InputVerdict: func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
					return workflowInputVerdict{}, nil
				},
				DrainAck: func(io.Writer) error {
					drains++
					return nil
				},
			}
			var stdout, stderr bytes.Buffer
			claimHookWorkWithRunner("query", "city", stores[0].env, stores, hookClaimOptions{
				Assignee:     "worker-1",
				RouteTargets: []string{"worker"},
				DrainAck:     true,
				JSON:         true,
				PoolSeat:     hookPoolSeat{LastClaim: "own-work"},
			}, ops, run, func(string, error) {}, &stdout, &stderr)
			var result hookClaimJSONResult
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
				t.Fatalf("stdout %q: %v (stderr=%q)", stdout.String(), err, stderr.String())
			}
			if result.Action != "drain" || result.Reason != tc.wantReason || drains != tc.wantDrains {
				t.Fatalf("result = %+v with %d drains, want drain/%s with %d", result, drains, tc.wantReason, tc.wantDrains)
			}
		})
	}
}

type unreadableClaimStore struct{ beads.Store }

func (unreadableClaimStore) Get(string) (beads.Bead, error) {
	return beads.Bead{}, errors.New("store timed out")
}
