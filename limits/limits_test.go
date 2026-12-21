// SPDX-License-Identifier: MIT

package limits_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/JayJamieson/ajar/limits"
)

func TestBudget(t *testing.T) {
	b := limits.NewBudget(limits.Call{MaxHostCalls: 2, MaxBridgeBytes: 10})
	ctx := limits.NewContext(context.Background(), b)
	if limits.FromContext(ctx) != b || limits.FromContext(context.Background()) != nil {
		t.Fatal("FromContext did not round-trip")
	}
	if b.HostCall() != nil || b.HostCall() != nil {
		t.Fatal("calls within the limit failed")
	}
	err := b.HostCall()
	if e, ok := errors.AsType[*limits.Error](err); !ok || e.Code() != "ERR_LIMIT_HOST_CALLS" {
		t.Fatalf("third call: %v", err)
	}
	if b.Bridge(10) != nil {
		t.Fatal("bytes within the limit failed")
	}
	if e, ok := errors.AsType[*limits.Error](b.Bridge(1)); !ok || e.Code() != "ERR_LIMIT_BRIDGE_BYTES" {
		t.Fatal("bytes over the limit passed")
	}

	refund := limits.NewBudget(limits.Call{MaxBridgeBytes: 10})
	if refund.Bridge(50) == nil || refund.Bridge(10) != nil {
		t.Fatal("a refused charge was kept")
	}
}

func TestNilAndUnlimitedBudgets(t *testing.T) {
	var nilBudget *limits.Budget
	free := limits.NewBudget(limits.Call{})
	for _, b := range []*limits.Budget{nilBudget, free} {
		for range 1000 {
			if b.HostCall() != nil || b.Bridge(1<<20) != nil {
				t.Fatal("an unlimited budget refused")
			}
		}
	}
}

func TestBudgetConcurrent(t *testing.T) {
	b := limits.NewBudget(limits.Call{MaxHostCalls: 100})
	var wg sync.WaitGroup
	var mu sync.Mutex
	over := 0
	for range 10 {
		wg.Go(func() {
			for range 20 {
				if b.HostCall() != nil {
					mu.Lock()
					over++
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	if over != 100 {
		t.Fatalf("%d calls refused, want 100 of 200", over)
	}
}
