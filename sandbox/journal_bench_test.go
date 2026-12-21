// SPDX-License-Identifier: MIT

package sandbox_test

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/fstest"

	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// BenchmarkCall measures a Call that runs only JavaScript, one that reads the
// clock and random source, and one that awaits Go work, with and without a
// journal.
func BenchmarkCall(b *testing.B) {
	work := host.NewModule("app:work").Func("double", host.Fn(func(_ context.Context, n int) (int, error) { return 2 * n, nil }))
	src := source.FS(fstest.MapFS{"main.js": {Data: []byte(`
		import { double } from "app:work";
		export function pure(a, b) { return a + b; }
		export function reads(a, b) { return Date.now() + Math.random() + a + b; }
		export async function host(a, b) { return await double(a + b); }
	`)}})
	args := []json.RawMessage{json.RawMessage("1"), json.RawMessage("2")}
	for _, fn := range []string{"pure", "reads", "host"} {
		for _, j := range []struct {
			name string
			w    io.Writer
		}{{"nojournal", nil}, {"journal", io.Discard}} {
			b.Run(fn+"/"+j.name, func(b *testing.B) {
				sb, err := sandbox.New(sandbox.Config{Source: src, Globals: []sandbox.Installer{work}, Journal: j.w})
				if err != nil {
					b.Fatal(err)
				}
				defer sb.Close()
				ctx := context.Background()
				if err := sb.Load(ctx, "main.js"); err != nil {
					b.Fatal(err)
				}
				for b.Loop() {
					if _, err := sb.Call(ctx, fn, args...); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
