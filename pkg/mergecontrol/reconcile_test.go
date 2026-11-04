package mergecontrol

import (
	"strings"
	"testing"
	"time"

	"github.com/reforgeapp/reforge/pkg/forge"
	"github.com/reforgeapp/reforge/pkg/policy"
)

func TestResolveObservedStateUnblocksDirectReconcilingOpenPR(t *testing.T) {
	now := time.Now().UTC()
	gate := Gate{Binding: policy.Binding{Head: strings.Repeat("a", 40)}}
	open := forge.MergeResult{State: "open", HeadSHA: gate.Binding.Head}

	recent := Operation{State: "reconciling", UpdatedAt: now.Add(-30 * time.Second)}
	if state, _ := resolveObservedState(recent, open, gate, now); state != "reconciling" {
		t.Fatalf("recent reconciling transitioned early: %q", state)
	}

	stale := Operation{State: "reconciling", UpdatedAt: now.Add(-3 * time.Minute)}
	if state, _ := resolveObservedState(stale, open, gate, now); state != "blocked" {
		t.Fatalf("stale direct open PR state = %q, want blocked", state)
	}

	cancelled := Operation{State: "reconciling", CancelRequested: true, UpdatedAt: now.Add(-3 * time.Minute)}
	if state, _ := resolveObservedState(cancelled, open, gate, now); state != "cancelled" {
		t.Fatalf("cancelled direct open PR state = %q, want cancelled", state)
	}

	queuedGate := gate
	queuedGate.Snapshot.Rules.RequireQueue = true
	if state, _ := resolveObservedState(stale, open, queuedGate, now); state != "reconciling" {
		t.Fatalf("queue-required merge left reconciling unexpectedly: %q", state)
	}
}
