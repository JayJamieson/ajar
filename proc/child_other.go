// SPDX-License-Identifier: MIT

//go:build !unix

package proc

// isolate does nothing: New cannot pass the pipes to a child here.
func isolate() {}
