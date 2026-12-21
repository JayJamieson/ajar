// SPDX-License-Identifier: MIT

// Command hooks runs tenant-supplied discount hooks. Each tenant's code runs
// in a sandbox of its own, built from the tenant's deployed code version, that
// can read only that tenant's orders and customers through the app:shop host
// module. Every call has a deadline, and Go validates each result before an
// order gets a discount. A hook that loops is stopped and its sandbox
// replaced, and a hook that returns an invalid result is rejected.
//
//	go run ./examples/hooks -deadline 100ms
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"time"
)

//go:embed tenants
var tenantFiles embed.FS

// demoShops is each tenant's data, as the consumer's database would hold it.
var demoShops = map[Tenant]Shop{
	"acme": {
		Orders: map[string]Order{
			"a-1": {ID: "a-1", CustomerID: "c-1", TotalCents: 12000},
			"a-2": {ID: "a-2", CustomerID: "c-2", TotalCents: 4000},
		},
		Customers: map[string]Customer{
			"c-1": {ID: "c-1", Name: "Ada", Tier: "gold"},
			"c-2": {ID: "c-2", Name: "Grace", Tier: "standard"},
		},
	},
	"globex": {
		Orders:    map[string]Order{"g-1": {ID: "g-1", CustomerID: "c-1", TotalCents: 5000}},
		Customers: map[string]Customer{"c-1": {ID: "c-1", Name: "Hank", Tier: "standard"}},
	},
	"initech": {
		Orders:    map[string]Order{"i-1": {ID: "i-1", CustomerID: "c-1", TotalCents: 7500}},
		Customers: map[string]Customer{"c-1": {ID: "c-1", Name: "Peter", Tier: "gold"}},
	},
}

// Outcome is one hook call: the discount Go accepted, or why the order got
// none.
type Outcome struct {
	Tenant   Tenant
	Version  Version
	Order    Order
	Discount Discount
	Err      error
}

// tenantCode returns the embedded tree of <tenant>/<version>/hook.js.
func tenantCode() fs.FS {
	code, err := fs.Sub(tenantFiles, "tenants")
	if err != nil {
		panic(err)
	}
	return code
}

// run calls each tenant's hook once, deploys acme's second version and calls
// acme again.
func run(ctx context.Context, deadline time.Duration) ([]Outcome, error) {
	h := NewHooks(tenantCode(), demoShops, deadline)
	defer h.Close()
	plan := []struct {
		tenant  Tenant
		version Version
		order   string
	}{
		{"acme", "v1", "a-1"},
		{"globex", "v1", "g-1"},
		{"initech", "v1", "i-1"},
		{"acme", "v2", "a-1"},
	}
	var outcomes []Outcome
	for _, p := range plan {
		if err := h.Deploy(p.tenant, p.version); err != nil {
			return nil, err
		}
		d, err := h.Discount(ctx, p.tenant, p.order)
		outcomes = append(outcomes, Outcome{
			Tenant:   p.tenant,
			Version:  p.version,
			Order:    demoShops[p.tenant].Orders[p.order],
			Discount: d,
			Err:      err,
		})
	}
	return outcomes, nil
}

func main() {
	deadline := flag.Duration("deadline", 100*time.Millisecond, "wall time allowed for each hook call")
	flag.Parse()
	outcomes, err := run(context.Background(), *deadline)
	if err != nil {
		log.Fatal(err)
	}
	applied := 0
	for _, o := range outcomes {
		total := o.Order.TotalCents
		label := fmt.Sprintf("%s@%s", o.Tenant, o.Version)
		if o.Err != nil {
			fmt.Printf("%-11s order %s  %s, no discount: %v\n", label, o.Order.ID, dollars(total), o.Err)
			continue
		}
		applied++
		fmt.Printf("%-11s order %s  %s -> %s  %d%% off: %s\n", label, o.Order.ID,
			dollars(total), dollars(total*(100-o.Discount.Percent)/100), o.Discount.Percent, o.Discount.Reason)
	}
	fmt.Printf("hooks: %d calls, %d accepted, %d rejected\n", len(outcomes), applied, len(outcomes)-applied)
}

func dollars(cents int) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) }
