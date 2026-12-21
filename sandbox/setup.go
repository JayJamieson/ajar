// SPDX-License-Identifier: MIT

package sandbox

import (
	"context"
	"fmt"

	"github.com/hajimehoshi/ekuma"
)

// setup builds the VM on the owner goroutine and runs Config.Globals.
func (s *sandbox) setup() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("sandbox: setup panicked: %v", p)
		}
	}()
	ctx := context.Background()
	vm := new(ekuma.VM)
	// Before the VM has the journal's clock, and before any installer
	// changes its time zone or locale.
	switch {
	case s.rec != nil:
		if err := s.rec.header(ctx, vm, s.cfg.Name, &s.cfg.Limits); err != nil {
			return err
		}
	case s.rep != nil:
		if err := s.rep.hostDefaults(vm); err != nil {
			return err
		}
	}
	vm.SetClock(s.cfg.Clock.Now)
	vm.SetRandomSource(randSource(s.cfg.Rand))
	vm.SetModuleLoader(s.loadImport)
	vm.SetUnhandledRejection(s.onUnhandledRejection)
	s.vm = vm

	// Keep the original JSON functions for Call, before any installer or
	// script can replace them.
	json, err := vm.Global().Get(ctx, "JSON")
	if err != nil {
		return err
	}
	if s.jsonParse, err = json.Get(ctx, "parse"); err != nil {
		return err
	}
	if s.jsonStr, err = json.Get(ctx, "stringify"); err != nil {
		return err
	}

	h := host{s}
	for i, g := range s.cfg.Globals {
		err := g.Install(h)
		if s.refusal != "" {
			verb := "recorded"
			if s.rep != nil {
				verb = "replayed"
			}
			return fmt.Errorf("sandbox: Globals[%d] cannot be %s: %s", i, verb, s.refusal)
		}
		if err != nil {
			return fmt.Errorf("sandbox: Globals[%d]: %w", i, err)
		}
	}
	switch {
	case s.rec != nil:
		s.rec.emit(event{K: kReady, Mods: moduleNames(s.hostModules)})
	case s.rep != nil:
		s.rep.ready(moduleNames(s.hostModules))
	}
	return nil
}
