package main

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/hajimehoshi/ekuma"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func heap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func main() {
	ctx := context.Background()

	// 1. Fresh VM plus a trivial evaluation.
	const N = 300
	t0 := time.Now()
	for i := 0; i < N; i++ {
		var vm ekuma.VM
		must(must(vm.ParseScript(ctx, "a.js", "1+1")).Evaluate(ctx))
	}
	fmt.Printf("fresh VM + eval(1+1):      %v\n", time.Since(t0)/N)

	// 2. Retained heap per idle VM.
	h0 := heap()
	vms := make([]*ekuma.VM, 100)
	for i := range vms {
		vm := new(ekuma.VM)
		must(must(vm.ParseScript(ctx, "a.js", "1")).Evaluate(ctx))
		vms[i] = vm
	}
	h1 := heap()
	fmt.Printf("retained heap / idle VM:   %d KiB\n", (h1-h0)/100/1024)
	runtime.KeepAlive(vms)

	// 3. Which web-platform globals exist?
	{
		var vm ekuma.VM
		s := must(vm.ParseScript(ctx, "g.js", `["setTimeout","queueMicrotask","console","URL","TextEncoder","structuredClone","fetch","atob","crypto","Temporal","Intl","Atomics","WebAssembly"].map(k => k + ":" + typeof globalThis[k]).join(" ")`))
		fmt.Println("globals:", must(s.Evaluate(ctx)).String())
	}

	// 4. Parse cost vs bind cost for a ~25 KB script.
	src := strings.Repeat("function f(a){ if (a > 1) { return a * 2 + 1 } return [a, {x: a}] }\n", 400)
	t0 = time.Now()
	for i := 0; i < 50; i++ {
		var vm ekuma.VM
		must(vm.ParseScript(ctx, "big.js", src))
	}
	fmt.Printf("parse %d KB per VM:        %v\n", len(src)/1024, time.Since(t0)/50)
	u := must(ekuma.ParseUnboundScript(ctx, "big.js", src))
	t0 = time.Now()
	for i := 0; i < 50; i++ {
		var vm ekuma.VM
		must(vm.BindScript(u).Evaluate(ctx))
	}
	fmt.Printf("bind prepared + run:       %v\n", time.Since(t0)/50)

	// 5. Call overhead in both directions.
	vm := new(ekuma.VM)
	fn := must(must(vm.ParseScript(ctx, "f.js", "(x) => x + 1")).Evaluate(ctx))
	const C = 200000
	t0 = time.Now()
	for i := 0; i < C; i++ {
		must(fn.Invoke(ctx, i))
	}
	fmt.Printf("Go->JS Invoke:             %v/call\n", time.Since(t0)/C)

	host := vm.FuncOf("host", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		return args[0].Int() + 1, nil
	})
	if err := vm.Global().Set(ctx, "host", host); err != nil {
		panic(err)
	}
	loop := must(must(vm.ParseScript(ctx, "l.js", "(n) => { let s = 0; for (let i = 0; i < n; i++) s = host(s); return s }")).Evaluate(ctx))
	t0 = time.Now()
	must(loop.Invoke(ctx, C))
	fmt.Printf("JS->Go host call:          %v/call\n", time.Since(t0)/C)

	// 6. Memory cost of plain objects (no limit exists, so measure it).
	{
		vm := new(ekuma.VM)
		before := heap()
		must(must(vm.ParseScript(ctx, "m.js", "globalThis.a = []; for (let i = 0; i < 1000000; i++) a.push({i})")).Evaluate(ctx))
		after := heap()
		fmt.Printf("heap per {i} object:       %d bytes\n", (after-before)/1000000)
		runtime.KeepAlive(vm)
	}

	// 7. Cancellation of a runaway script, and reuse afterwards.
	{
		vm := new(ekuma.VM)
		cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		s := must(vm.ParseScript(ctx, "spin.js", "while (true) {}"))
		t0 := time.Now()
		_, err := s.Evaluate(cctx)
		fmt.Printf("cancel: err=%v after %v\n", err, time.Since(t0).Round(time.Millisecond))
		func() {
			defer func() { fmt.Printf("reuse after cancel: panic=%v\n", recover()) }()
			vm.ParseScript(ctx, "x.js", "1")
		}()
	}
}
