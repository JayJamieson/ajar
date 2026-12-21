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
// sandbox as Ekuma's loader contract requires.
func (s *sandbox) module(ctx context.Context, name string) (*ekuma.Module, error) {
	if m, ok := s.modules[name]; ok {
		return m, nil
	}
	if s.cfg.Source == nil {
		return nil, errors.New("sandbox: Config.Source is nil")
	}
	if path.Ext(name) == "" {
		return nil, fmt.Errorf("sandbox: module %q has no extension; import specifiers need one", name)
	}
	code, version, err := s.cfg.Source.Open(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("sandbox: module %q: %w", name, err)
	}
	switch {
	case s.rec != nil:
		s.rec.emit(event{K: kMod, Name: name, Data: version})
	case s.rep != nil:
		s.rep.module(name, version)
	}
	var m *ekuma.Module
	if path.Ext(name) == ".json" {
		m, err = s.vm.ParseJSONModule(ctx, name, string(code))
	} else {
		var u *ekuma.UnboundModule
		u, err = s.cfg.Cache.module(ctx, name, version, code)
		if err == nil {
			m = s.vm.BindModule(u)
		}
	}
	if err != nil {
		return nil, err
	}
	s.modules[name] = m
	return m, nil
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
	m, err := s.module(ctx, entry)
	if err != nil {
		return s.jsErr(ctx, err)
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
