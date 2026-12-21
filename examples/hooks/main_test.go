// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/sandbox"
)

// testCode is the embedded tenant tree plus extra files, keyed by path.
func testCode(t *testing.T, extra map[string]string) fs.FS {
	t.Helper()
	code := fstest.MapFS{}
	err := fs.WalkDir(tenantCode(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(tenantCode(), name)
		code[name] = &fstest.MapFile{Data: data}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range extra {
		code[name] = &fstest.MapFile{Data: []byte(src)}
	}
	return code
}

// testShops is the demo data plus shops for the test-only tenants.
func testShops() map[Tenant]Shop {
	shops := maps.Clone(demoShops)
	shops["counter"] = Shop{
		Orders: map[string]Order{
			"o-1":  {ID: "o-1", CustomerID: "c-1", TotalCents: 100},
			"spin": {ID: "spin", CustomerID: "c-1", TotalCents: 100},
		},
	}
	shops["mallory"] = Shop{
		Orders:    map[string]Order{"m-1": {ID: "m-1", CustomerID: "c-9", TotalCents: 20000}},
		Customers: map[string]Customer{"c-9": {ID: "c-9", Name: "Mallory", Tier: "gold"}},
	}
	return shops
}

// counterHook counts its calls in a module variable, so its reason shows
// whether a call ran in the same sandbox as the last one. It loops forever
// for the order "spin".
const counterHook = `
import { getOrder } from "app:shop";
let calls = 0;
export async function discount({ orderId }) {
  calls++;
  const order = await getOrder({ id: orderId });
  if (order.id === "spin") for (;;) {}
  return { percent: 0, reason: "call " + calls };
}
`

func newHooks(t *testing.T, code fs.FS, deadline time.Duration, deploy map[Tenant]Version) *Hooks {
	t.Helper()
	h := NewHooks(code, testShops(), deadline)
	t.Cleanup(func() { h.Close() })
	for tenant, v := range deploy {
		if err := h.Deploy(tenant, v); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func discount(t *testing.T, h *Hooks, tenant Tenant, order string) Discount {
	t.Helper()
	d, err := h.Discount(context.Background(), tenant, order)
	if err != nil {
		t.Fatalf("%s %s: %v", tenant, order, err)
	}
	return d
}

func TestRun(t *testing.T) {
	leakcheck.Check(t)
	outcomes, err := run(context.Background(), 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 4 {
		t.Fatalf("got %d outcomes, want 4: %+v", len(outcomes), outcomes)
	}
	want := []struct {
		label    string
		discount Discount
		err      error
	}{
		{"acme@v1", Discount{10, "gold customer Ada"}, nil},
		{"globex@v1", Discount{}, sandbox.ErrDeadline},
		{"initech@v1", Discount{}, ErrInvalidOutput},
		{"acme@v2", Discount{15, "gold customer Ada, order over $100"}, nil},
	}
	for i, o := range outcomes {
		w := want[i]
		if label := string(o.Tenant) + "@" + string(o.Version); label != w.label {
			t.Errorf("outcome %d ran %s, want %s", i, label, w.label)
		}
		if o.Discount != w.discount {
			t.Errorf("%s gave %+v, want %+v", w.label, o.Discount, w.discount)
		}
		if w.err == nil && o.Err != nil || w.err != nil && !errors.Is(o.Err, w.err) {
			t.Errorf("%s returned error %v, want %v", w.label, o.Err, w.err)
		}
	}
}

func TestValidHookUsesHostInputs(t *testing.T) {
	leakcheck.Check(t)
	h := newHooks(t, tenantCode(), time.Second, map[Tenant]Version{"acme": "v1"})
	if got, want := discount(t, h, "acme", "a-1"), (Discount{10, "gold customer Ada"}); got != want {
		t.Errorf("a-1 gave %+v, want %+v", got, want)
	}
	if got, want := discount(t, h, "acme", "a-2"), (Discount{0, "standard customer Grace"}); got != want {
		t.Errorf("a-2 gave %+v, want %+v", got, want)
	}
}

func TestLoopingHookStoppedAtDeadline(t *testing.T) {
	leakcheck.Check(t)
	const deadline = 200 * time.Millisecond
	code := testCode(t, map[string]string{"counter/v1/hook.js": counterHook})
	h := newHooks(t, code, deadline, map[Tenant]Version{"counter": "v1"})
	discount(t, h, "counter", "o-1")
	if got := discount(t, h, "counter", "o-1"); got.Reason != "call 2" {
		t.Fatalf("second call gave %+v, want call 2 in the same sandbox", got)
	}

	start := time.Now()
	d, err := h.Discount(context.Background(), "counter", "spin")
	elapsed := time.Since(start)
	if !errors.Is(err, sandbox.ErrDeadline) {
		t.Fatalf("looping hook returned %+v, %v; want ErrDeadline", d, err)
	}
	if elapsed < deadline || elapsed > deadline+2*time.Second {
		t.Errorf("looping hook stopped after %v, want about %v", elapsed, deadline)
	}
	if d != (Discount{}) {
		t.Errorf("looping hook gave %+v, want no discount", d)
	}

	if got := discount(t, h, "counter", "o-1"); got.Reason != "call 1" {
		t.Errorf("call after the deadline gave %+v, want call 1 in a new sandbox", got)
	}
}

func TestLoopingTenantDoesNotDelayOthers(t *testing.T) {
	leakcheck.Check(t)
	h := newHooks(t, tenantCode(), time.Second, map[Tenant]Version{"acme": "v1", "globex": "v1"})
	looped := make(chan error, 1)
	go func() {
		_, err := h.Discount(context.Background(), "globex", "g-1")
		looped <- err
	}()
	time.Sleep(50 * time.Millisecond)
	discount(t, h, "acme", "a-1")
	select {
	case err := <-looped:
		t.Fatalf("globex returned (%v) before acme's call finished", err)
	default:
	}
	if err := <-looped; !errors.Is(err, sandbox.ErrDeadline) {
		t.Errorf("globex returned %v, want ErrDeadline", err)
	}
}

func TestInvalidOutputRejected(t *testing.T) {
	leakcheck.Check(t)
	cases := []struct {
		result string
		want   Discount
		valid  bool
	}{
		{result: `{ percent: 0, reason: "none" }`, want: Discount{0, "none"}, valid: true},
		{result: `{ percent: 50, reason: "most allowed" }`, want: Discount{50, "most allowed"}, valid: true},
		{result: `{ percent: 51, reason: "too much" }`},
		{result: `{ percent: -5, reason: "negative" }`},
		{result: `{ percent: 12.5, reason: "fractional" }`},
		{result: `{ percent: "10", reason: "string percent" }`},
		{result: `{ percent: 10, reason: "  " }`},
		{result: `{ percent: 10 }`},
		{result: `{ reason: "no percent" }`},
		{result: `{ percent: 10, reason: "extra field", coupon: "FREE" }`},
		{result: `undefined`},
		{result: `"10%"`},
		{result: `[10, "a list"]`},
	}
	extra := map[string]string{}
	deploy := map[Tenant]Version{}
	for i, c := range cases {
		tenant := Tenant("t" + string(rune('a'+i)))
		extra[string(tenant)+"/v1/hook.js"] = "export async function discount() { return " + c.result + "; }"
		deploy[tenant] = "v1"
	}
	h := newHooks(t, testCode(t, extra), time.Second, deploy)
	for i, c := range cases {
		d, err := h.Discount(context.Background(), Tenant("t"+string(rune('a'+i))), "o-1")
		switch {
		case c.valid && err != nil:
			t.Errorf("%s: rejected: %v", c.result, err)
		case !c.valid && !errors.Is(err, ErrInvalidOutput):
			t.Errorf("%s: returned %+v, %v; want ErrInvalidOutput", c.result, d, err)
		case d != c.want:
			t.Errorf("%s: gave %+v, want %+v", c.result, d, c.want)
		}
	}
}

func TestDeployNewVersion(t *testing.T) {
	leakcheck.Check(t)
	code := testCode(t, map[string]string{"counter/v1/hook.js": counterHook})
	h := newHooks(t, code, time.Second, map[Tenant]Version{"acme": "v1", "counter": "v1"})
	v1 := Discount{10, "gold customer Ada"}
	v2 := Discount{15, "gold customer Ada, order over $100"}
	if got := discount(t, h, "acme", "a-1"); got != v1 {
		t.Fatalf("acme@v1 gave %+v, want %+v", got, v1)
	}
	discount(t, h, "counter", "o-1")

	if err := h.Deploy("acme", "v2"); err != nil {
		t.Fatal(err)
	}
	if got := discount(t, h, "acme", "a-1"); got != v2 {
		t.Errorf("acme@v2 gave %+v, want %+v", got, v2)
	}
	if got := discount(t, h, "counter", "o-1"); got.Reason != "call 2" {
		t.Errorf("counter gave %+v after acme's deploy, want call 2 in its first sandbox", got)
	}

	if err := h.Deploy("acme", "v9"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deploying a missing version returned %v, want fs.ErrNotExist", err)
	}
	if got := discount(t, h, "acme", "a-1"); got != v2 {
		t.Errorf("acme gave %+v after a failed deploy, want v2's %+v", got, v2)
	}
	if err := h.Deploy("acme", "v1"); err != nil {
		t.Fatal(err)
	}
	if got := discount(t, h, "acme", "a-1"); got != v1 {
		t.Errorf("acme gave %+v after rolling back, want %+v", got, v1)
	}
}

func TestTenantCannotReachAnotherTenant(t *testing.T) {
	leakcheck.Check(t)
	code := testCode(t, map[string]string{
		"mallory/v1/hook.js": `
import { getOrder } from "app:shop";
export async function discount({ orderId }) {
  const order = await getOrder({ id: orderId });
  return { percent: 0, reason: "read " + order.id + " for " + order.customerId };
}`,
		"mallory/v2/hook.js": `export { discount } from "../../acme/v1/hook.js";`,
	})
	h := newHooks(t, code, time.Second, map[Tenant]Version{"acme": "v1", "mallory": "v1"})
	if got, want := discount(t, h, "mallory", "m-1"), (Discount{0, "read m-1 for c-9"}); got != want {
		t.Errorf("mallory's own order gave %+v, want %+v", got, want)
	}

	d, err := h.Discount(context.Background(), "mallory", "a-1")
	var se *sandbox.ScriptError
	if !errors.As(err, &se) || se.Name != "HostError" || !strings.Contains(se.Message, "not found") {
		t.Errorf("reading acme's order returned %+v, %v; want a HostError saying it is not found", d, err)
	}

	if err := h.Deploy("mallory", "v2"); err != nil {
		t.Fatal(err)
	}
	if d, err := h.Discount(context.Background(), "mallory", "m-1"); err == nil {
		t.Errorf("a hook importing acme's code ran and gave %+v", d)
	}
}

func TestCloseReleasesSandboxes(t *testing.T) {
	leakcheck.Check(t)
	code := testCode(t, map[string]string{"counter/v1/hook.js": counterHook})
	h := NewHooks(code, testShops(), 200*time.Millisecond)
	for tenant, v := range map[Tenant]Version{"acme": "v1", "counter": "v1", "globex": "v1"} {
		if err := h.Deploy(tenant, v); err != nil {
			t.Fatal(err)
		}
	}
	discount(t, h, "acme", "a-1")
	discount(t, h, "counter", "o-1")
	if _, err := h.Discount(context.Background(), "globex", "g-1"); !errors.Is(err, sandbox.ErrDeadline) {
		t.Fatalf("globex returned %v, want ErrDeadline", err)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := h.Discount(context.Background(), "acme", "a-1"); !errors.Is(err, ErrClosed) {
		t.Errorf("Discount after Close returned %v, want ErrClosed", err)
	}
	if err := h.Deploy("acme", "v2"); !errors.Is(err, ErrClosed) {
		t.Errorf("Deploy after Close returned %v, want ErrClosed", err)
	}
}
