// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"

	"github.com/JayJamieson/ajar/limits"
	"github.com/hajimehoshi/ekuma"
)

// Cache holds compiled, unbound modules keyed by module name and source
// version. It is safe for concurrent use, and any number of sandboxes may
// share one.
type Cache struct {
	mu sync.Mutex
	m  map[cacheKey]*ekuma.UnboundModule
}

type cacheKey struct{ name, version string }

// NewCache returns an empty cache.
func NewCache() *Cache { return &Cache{m: map[cacheKey]*ekuma.UnboundModule{}} }

// Len returns the number of compiled modules in the cache.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

var defaultCache = NewCache()

func (c *Cache) module(ctx context.Context, name, version string, code []byte) (*ekuma.UnboundModule, error) {
	k := cacheKey{name, version}
	c.mu.Lock()
	u, ok := c.m[k]
	c.mu.Unlock()
	if ok {
		return u, nil
	}
	// Parse outside the lock; a concurrent miss on the same key parses twice
	// and keeps the first result.
	u, err := ekuma.ParseUnboundModule(ctx, name, string(code))
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.m[k]; ok {
		return prev, nil
	}
	c.m[k] = u
	return u, nil
}

// module returns the module record for a source path, creating it once per
// sandbox as Ekuma's loader contract requires. It reads the source on the
// owner goroutine; Load fetches the entry module off it (see entryModule).
func (s *sandbox) module(ctx context.Context, name string) (*ekuma.Module, error) {
	if m, ok := s.modules[name]; ok {
		return m, nil
	}
	if err := s.checkModule(name); err != nil {
		return nil, err
	}
	f, err := s.fetch(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.bind(ctx, f)
}

// checkModule rejects a module name before anything is read.
func (s *sandbox) checkModule(name string) error {
	if s.cfg.Source == nil {
		return errors.New("sandbox: Config.Source is nil")
	}
	if path.Ext(name) == "" {
		return fmt.Errorf("sandbox: module %q has no extension; import specifiers need one", name)
	}
	return nil
}

// fetched is a module read from the source and, unless it is JSON,
// compiled: the part of loading a module that needs no VM.
type fetched struct {
	name, version string
	json          []byte               // a JSON module's text
	u             *ekuma.UnboundModule // a JavaScript module, compiled or from the cache
}

// fetch reads and compiles a module. It touches no VM, so it may run on any
// goroutine.
func (s *sandbox) fetch(ctx context.Context, name string) (*fetched, error) {
	code, version, err := s.cfg.Source.Open(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("sandbox: module %q: %w", name, err)
	}
	f := &fetched{name: name, version: version}
	if path.Ext(name) == ".json" {
		f.json = code
		return f, nil
	}
	f.u, err = s.cfg.Cache.module(ctx, name, version, code)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// bind makes a fetched module a module record of this sandbox's VM, on the
// owner goroutine.
func (s *sandbox) bind(ctx context.Context, f *fetched) (*ekuma.Module, error) {
	if m, ok := s.modules[f.name]; ok {
		return m, nil
	}
	switch {
	case s.rec != nil:
		s.rec.emit(event{K: kMod, Name: f.name, Data: f.version})
	case s.rep != nil:
		s.rep.module(f.name, f.version)
	}
	var m *ekuma.Module
	if f.u == nil {
		var err error
		if m, err = s.vm.ParseJSONModule(ctx, f.name, string(f.json)); err != nil {
			return nil, err
		}
	} else {
		m = s.vm.BindModule(f.u)
	}
	s.modules[f.name] = m
	return m, nil
}

// entryModule returns the module record for Load's entry. Reading and
// compiling it, which for a remote source is a network round trip, runs as
// Go work off the owner goroutine, which meanwhile fires timers and settles
// other Go work as it does while a call awaits. Only binding it runs on the
// owner. The modules it imports statically are read when it is evaluated,
// through the loader, on the owner goroutine.
//
// The fetch is a Go operation, so a journal records where it settled and a
// replay settles it there too. A replay runs no Go work: once the fetch has
// settled it reads the entry on the owner goroutine, and the journal's
// module line checks its version.
func (s *sandbox) entryModule(ctx context.Context, name string) (*ekuma.Module, error) {
	if m, ok := s.modules[name]; ok {
		return m, nil
	}
	if err := s.checkModule(name); err != nil {
		return nil, err
	}
	var (
		f    *fetched
		ferr error
	)
	p := s.goAsync(func(context.Context) (any, error) {
		// ctx is Load's: it ends with Load, Close or poisoning.
		f, ferr = s.fetch(ctx, name)
		return nil, nil
	}, nil)
	if err := s.awaitFetch(ctx, p); err != nil {
		return nil, err
	}
	// The fetch settled, but Load's context may have ended with it. No
	// JavaScript has run, so that ends Load without poisoning. A replay
	// ends here where the journal says.
	if s.rep != nil {
		s.rep.observe(atOp)
	}
	if ctx.Err() != nil {
		defer func(was bool) { s.fetching = was }(s.fetching)
		s.fetching = true
		return nil, s.ended(ctx, false, atOp)
	}
	var m *ekuma.Module
	var err error
	switch {
	case s.rep != nil:
		m, err = s.module(ctx, name)
	case ferr != nil:
		err = ferr
	default:
		m, err = s.bind(ctx, f)
	}
	if err != nil {
		return nil, s.jsErr(ctx, err)
	}
	return m, nil
}

// awaitFetch waits for the entry module's fetch, running timers and Go
// completions meanwhile. A context or Close that ends the wait leaves the
// sandbox usable, because no JavaScript of the Load has run.
func (s *sandbox) awaitFetch(ctx context.Context, p ekuma.Value) error {
	defer func(was bool) { s.fetching = was }(s.fetching)
	s.fetching = true
	for {
		if st, _ := p.PromiseState(); st != ekuma.PromisePending {
			return nil
		}
		if _, err := s.step(ctx, false); err != nil {
			return err
		}
	}
}

// resolve maps a relative or absolute import specifier to a source path.
// Relative specifiers resolve against the importing module.
func resolve(referrer, spec string) (string, error) {
	if strings.HasPrefix(spec, "/") {
		return "", fmt.Errorf("sandbox: absolute import %q is not allowed", spec)
	}
	name := path.Join(path.Dir(referrer), spec)
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("sandbox: import %q from %q escapes the source root", spec, referrer)
	}
	return name, nil
}

// isBare reports whether spec is a bare specifier: one that names a host
// module rather than a path.
func isBare(spec string) bool {
	return !strings.HasPrefix(spec, "./") && !strings.HasPrefix(spec, "../") && !strings.HasPrefix(spec, "/")
}

// defineModule makes m importable under the bare specifier name.
func (s *sandbox) defineModule(name string, m *ekuma.Module) error {
	switch {
	case name == "" || !isBare(name):
		return fmt.Errorf("sandbox: host module name %q must be a bare specifier", name)
	case m == nil:
		return fmt.Errorf("sandbox: host module %q is nil", name)
	case s.hostModules[name] != nil:
		return fmt.Errorf("sandbox: host module %q is already defined", name)
	}
	s.hostModules[name] = m
	return nil
}

// loadImport is the VM's module loader. Bare specifiers name host modules;
// the rest are paths in the source.
func (s *sandbox) loadImport(ctx context.Context, req ekuma.ModuleRequest) (*ekuma.Module, error) {
	if isBare(req.Specifier) {
		if m := s.hostModules[req.Specifier]; m != nil {
			return m, nil
		}
		return nil, fmt.Errorf("sandbox: no host module %q", req.Specifier)
	}
	name, err := resolve(req.ReferrerName, req.Specifier)
	if err != nil {
		return nil, err
	}
	return s.module(ctx, name)
}

// load is Load on the owner goroutine.
func (s *sandbox) load(ctx context.Context, entry string) error {
	if !fs.ValidPath(entry) {
		return fmt.Errorf("sandbox: invalid entry module name %q", entry)
	}
	m, err := s.entryModule(ctx, entry) // classifies its own errors
	if err != nil {
		return err
	}
	p, err := m.Evaluate(ctx)
	if err != nil {
		return s.jsErr(ctx, err)
	}
	if _, err := s.settle(ctx, p); err != nil {
		return err
	}
	ns, err := m.Namespace(ctx)
	if err != nil {
		return s.jsErr(ctx, err)
	}
	s.entry, s.loaded = ns, true
	return nil
}

// call is Call on the owner goroutine.
func (s *sandbox) call(ctx context.Context, name string, args []json.RawMessage) (json.RawMessage, error) {
	if !s.loaded {
		return nil, errors.New("sandbox: Call before Load")
	}
	if _, err := s.fireDue(ctx); err != nil {
		return nil, err
	}
	fn, err := s.entry.Get(ctx, name)
	if err != nil {
		return nil, s.jsErr(ctx, err)
	}
	if fn.Type() != ekuma.TypeFunction {
		return nil, fmt.Errorf("sandbox: entry module has no exported function %q", name)
	}
	budget := limits.FromContext(ctx)
	jsArgs := make([]any, len(args))
	for i, raw := range args {
		if err := budget.Bridge(len(raw)); err != nil {
			return nil, err
		}
		v, err := s.jsonParse.Invoke(ctx, string(raw))
		if err != nil {
			return nil, fmt.Errorf("sandbox: argument %d: %w", i, s.jsErr(ctx, err))
		}
		jsArgs[i] = v
	}
	res, err := fn.Invoke(ctx, jsArgs...)
	if err != nil {
		return nil, s.jsErr(ctx, err)
	}
	if res.IsPromise() {
		if res, err = s.settle(ctx, res); err != nil {
			return nil, err
		}
	}
	if _, err := s.fireDue(ctx); err != nil {
		return nil, err
	}
	if err := s.flushRejections(ctx); err != nil {
		return nil, err
	}
	out, err := s.jsonStr.Invoke(ctx, res)
	if err != nil {
		return nil, s.jsErr(ctx, err)
	}
	result := json.RawMessage("null")
	if out.Type() == ekuma.TypeString {
		result = json.RawMessage(out.String())
	}
	if err := budget.Bridge(len(result)); err != nil {
		return nil, err
	}
	return result, nil
}
