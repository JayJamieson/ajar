// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// Tenant names a customer of the platform. It is a directory name in the
// tenant code tree.
type Tenant string

// Version names one deployment of a tenant's hook code. It is a directory
// name under the tenant's directory.
type Version string

// Order and Customer are the consumer's records that hooks read through
// app:shop.
type Order struct {
	ID         string `json:"id"`
	CustomerID string `json:"customerId"`
	TotalCents int    `json:"totalCents"`
}

type Customer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Tier string `json:"tier"`
}

// Shop is one tenant's data.
type Shop struct {
	Orders    map[string]Order
	Customers map[string]Customer
}

// Discount is a validated hook result.
type Discount struct {
	Percent int
	Reason  string
}

// MaxPercent is the largest discount a hook may grant.
const MaxPercent = 50

var (
	// ErrInvalidOutput matches a hook result that Go rejected.
	ErrInvalidOutput = errors.New("invalid hook output")
	// ErrUnknownTenant matches a call for a tenant with no deployment.
	ErrUnknownTenant = errors.New("unknown tenant")
	// ErrClosed matches a call or deployment after Close.
	ErrClosed = errors.New("hooks: closed")
)

// Hooks runs each tenant's discount hook in a sandbox of its own, built from
// that tenant's deployed code version and given only that tenant's data.
type Hooks struct {
	code     fs.FS // <tenant>/<version>/hook.js
	shops    map[Tenant]Shop
	deadline time.Duration

	mu      sync.Mutex
	closed  bool
	tenants map[Tenant]*slot
}

// slot is one tenant's deployment. Its lock is held for a whole call, so a
// deployment waits for the tenant's call in flight instead of closing it.
type slot struct {
	mu      sync.Mutex
	closed  bool
	version Version
	sb      sandbox.Sandbox // nil until the next call builds it
}

// NewHooks returns a registry that reads tenant code from code and stops each
// hook call after deadline. shops must not change while the registry is open.
func NewHooks(code fs.FS, shops map[Tenant]Shop, deadline time.Duration) *Hooks {
	return &Hooks{code: code, shops: shops, deadline: deadline, tenants: map[Tenant]*slot{}}
}

// Deploy makes version the tenant's current code. A different version closes
// the tenant's sandbox, and its next call builds one at the new version.
// Deploying the current version again keeps the sandbox.
func (h *Hooks) Deploy(t Tenant, v Version) error {
	if !pathElem(string(t)) || !pathElem(string(v)) {
		return fmt.Errorf("hooks: deploy %q@%q: tenant and version must be single path elements", t, v)
	}
	if _, err := fs.Stat(h.code, path.Join(string(t), string(v), "hook.js")); err != nil {
		return fmt.Errorf("hooks: deploy %s@%s: %w", t, v, err)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrClosed
	}
	s := h.tenants[t]
	if s == nil {
		s = &slot{}
		h.tenants[t] = s
	}
	h.mu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.version != v {
		s.discard()
		s.version = v
	}
	return nil
}

// Discount runs the tenant's hook for orderID and returns its validated
// result. Any error means the order gets no discount.
func (h *Hooks) Discount(ctx context.Context, t Tenant, orderID string) (Discount, error) {
	h.mu.Lock()
	closed, s := h.closed, h.tenants[t]
	h.mu.Unlock()
	if closed {
		return Discount{}, ErrClosed
	}
	if s == nil {
		return Discount{}, fmt.Errorf("hooks: %s: %w", t, ErrUnknownTenant)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Discount{}, ErrClosed
	}
	if s.sb == nil {
		sb, err := h.build(ctx, t, s.version)
		if err != nil {
			return Discount{}, fmt.Errorf("hooks: %s@%s: %w", t, s.version, err)
		}
		s.sb = sb
	}
	args, err := json.Marshal(struct {
		OrderID string `json:"orderId"`
	}{orderID})
	if err != nil {
		return Discount{}, err
	}
	out, err := s.sb.Call(ctx, "discount", args)
	if s.sb.Poisoned() {
		s.discard()
	}
	if err != nil {
		return Discount{}, fmt.Errorf("hooks: %s@%s: %w", t, s.version, err)
	}
	d, err := parseDiscount(out)
	if err != nil {
		return Discount{}, fmt.Errorf("hooks: %s@%s: %w", t, s.version, err)
	}
	return d, nil
}

// Close closes every tenant's sandbox. Later calls and deployments return
// ErrClosed.
func (h *Hooks) Close() error {
	h.mu.Lock()
	h.closed = true
	slots := h.tenants
	h.tenants = map[Tenant]*slot{}
	h.mu.Unlock()
	for _, s := range slots {
		s.mu.Lock()
		s.closed = true
		s.discard()
		s.mu.Unlock()
	}
	return nil
}

func (s *slot) discard() {
	if s.sb != nil {
		s.sb.Close()
		s.sb = nil
	}
}

// build makes a sandbox that can import only the files of one tenant's code
// version and the app:shop module over that tenant's data.
func (h *Hooks) build(ctx context.Context, t Tenant, v Version) (sandbox.Sandbox, error) {
	code, err := fs.Sub(h.code, path.Join(string(t), string(v)))
	if err != nil {
		return nil, err
	}
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(code),
		Globals: []sandbox.Installer{platform.Core(), shopModule(h.shops[t])},
		Limits:  limits.Call{Deadline: h.deadline},
		Name:    string(t) + "@" + string(v),
	})
	if err != nil {
		return nil, err
	}
	if err := sb.Load(ctx, "hook.js"); err != nil {
		sb.Close()
		return nil, err
	}
	return sb, nil
}

// GetArgs names one record in the calling tenant's shop.
type GetArgs struct {
	ID string `json:"id"`
}

func shopModule(shop Shop) *host.Module {
	return host.NewModule("app:shop").
		Func("getOrder", host.Fn(func(_ context.Context, a GetArgs) (Order, error) {
			o, ok := shop.Orders[a.ID]
			if !ok {
				return Order{}, notFoundError{"order", a.ID}
			}
			return o, nil
		})).
		Func("getCustomer", host.Fn(func(_ context.Context, a GetArgs) (Customer, error) {
			c, ok := shop.Customers[a.ID]
			if !ok {
				return Customer{}, notFoundError{"customer", a.ID}
			}
			return c, nil
		}))
}

// notFoundError reaches JavaScript as a HostError with code ERR_NOT_FOUND.
type notFoundError struct{ kind, id string }

func (e notFoundError) Error() string { return e.kind + " " + e.id + " not found" }
func (e notFoundError) Code() string  { return "ERR_NOT_FOUND" }

// parseDiscount decodes a hook's result strictly: both fields present, no
// others, percent a whole number from 0 to MaxPercent and a non-blank reason.
func parseDiscount(raw json.RawMessage) (Discount, error) {
	if string(raw) == "null" {
		return Discount{}, fmt.Errorf("%w: the hook returned nothing", ErrInvalidOutput)
	}
	var out struct {
		Percent *int    `json:"percent"`
		Reason  *string `json:"reason"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return Discount{}, fmt.Errorf("%w: %v", ErrInvalidOutput, err)
	}
	switch {
	case out.Percent == nil:
		return Discount{}, fmt.Errorf("%w: percent is missing", ErrInvalidOutput)
	case *out.Percent < 0 || *out.Percent > MaxPercent:
		return Discount{}, fmt.Errorf("%w: percent %d is outside 0 to %d", ErrInvalidOutput, *out.Percent, MaxPercent)
	case out.Reason == nil || strings.TrimSpace(*out.Reason) == "":
		return Discount{}, fmt.Errorf("%w: reason is missing or blank", ErrInvalidOutput)
	}
	return Discount{Percent: *out.Percent, Reason: *out.Reason}, nil
}

// pathElem reports whether s names one entry of a directory, so that joining
// it to a path cannot climb out of or stay at that directory.
func pathElem(s string) bool {
	return fs.ValidPath(s) && s != "." && !strings.Contains(s, "/")
}
