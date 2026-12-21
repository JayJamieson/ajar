// SPDX-License-Identifier: MIT

//go:build linux

package proc_test

import (
	"context"
	"testing"

	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/proc"
	"github.com/JayJamieson/ajar/sandbox"
)

// BenchmarkStart measures New, Load and Close of a child with a memory limit.
func BenchmarkStart(b *testing.B) {
	p := params{Dir: writeScripts(b)}
	ctx := context.Background()
	opts := childOptions(b, p, proc.Options{MemoryLimit: 256 << 20})
	for b.Loop() {
		sb, err := proc.New(ctx, opts)
		if err != nil {
			b.Fatal(err)
		}
		if err := sb.Load(ctx, "main.js"); err != nil {
			b.Fatal(err)
		}
		sb.Close()
	}
}

// BenchmarkCall measures a Call round trip in-process and in a child.
func BenchmarkCall(b *testing.B) {
	p := params{Dir: writeScripts(b)}
	ctx := context.Background()
	for _, mode := range []struct {
		name string
		new  func() (sandbox.Sandbox, error)
	}{
		{"in-process", func() (sandbox.Sandbox, error) { return sandbox.New(p.config()) }},
		{"child", func() (sandbox.Sandbox, error) { return proc.New(ctx, childOptions(b, p, proc.Options{})) }},
	} {
		b.Run(mode.name, func(b *testing.B) {
			sb, err := mode.new()
			if err != nil {
				b.Fatal(err)
			}
			defer sb.Close()
			sbtest.Load(b, sb, "main.js")
			for b.Loop() {
				if _, err := sb.Call(ctx, "count"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
