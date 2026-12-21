// SPDX-License-Identifier: MIT

// Package intl makes the ECMAScript Internationalization API (Intl) available
// to sandboxes. It is opt-in: no other ajar package imports it, so a program
// that does not import it has no Intl and links no locale data.
//
// Ekuma enables Intl when its package github.com/hajimehoshi/ekuma/intl is
// imported, and it has no per-VM switch. Importing this package therefore
// gives every VM in the program Intl, whether or not a sandbox lists Install
// in its Config.Globals. Install adds what can be chosen per sandbox: the
// default locale.
//
// A program that imports this package must distribute the data notices that
// Ekuma lists in
// https://github.com/hajimehoshi/ekuma/blob/v0.6.0/docs/distribution.md.
package intl

import (
	"fmt"

	"github.com/JayJamieson/ajar/sandbox"

	_ "github.com/hajimehoshi/ekuma/intl" // registers Intl with every VM
)

// Install returns an installer that sets the sandbox's default locale, a BCP 47
// tag such as "en-NZ". An unavailable locale falls back to its longest
// available prefix. An empty locale keeps Ekuma's default, which comes from
// the host (LC_ALL, LC_MESSAGES or LANG on Linux).
func Install(locale string) sandbox.Installer {
	return sandbox.InstallerFunc(func(h sandbox.Host) error {
		if locale == "" {
			return nil
		}
		if err := h.VM().SetLocale(locale); err != nil {
			return fmt.Errorf("intl: locale %q: %w", locale, err)
		}
		return nil
	})
}
