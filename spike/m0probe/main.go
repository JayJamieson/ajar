// SPDX-License-Identifier: MIT

// Command m0probe measures and checks the Ekuma behaviour ajar depends on, one
// itemN function per assumption. Rerun it after moving the Ekuma pin:
//
//	go run ./spike/m0probe -esbuild=/path/to/esbuild
//
// The esbuild flag is optional. Without it, item 10 checks only hand-written
// syntax.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func heap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func eval(ctx context.Context, vm *ekuma.VM, name, src string) ekuma.Value {
	return must(must(vm.ParseScript(ctx, name, src)).Evaluate(ctx))
}

// evalModule evaluates src as a module and settles its evaluation promise.
func evalModule(ctx context.Context, vm *ekuma.VM, name, src string) (ekuma.Value, error) {
	m, err := vm.ParseModule(ctx, name, src)
	if err != nil {
		return ekuma.Value{}, err
	}
	p, err := m.Evaluate(ctx)
	if err != nil {
		return ekuma.Value{}, err
	}
	if st, reason := p.PromiseState(); st != ekuma.PromiseFulfilled {
		return ekuma.Value{}, fmt.Errorf("module %v: %s", st, (&ekuma.ScriptError{Value: reason}).Error())
	}
	return m.Namespace(ctx)
}

func section(s string) { fmt.Printf("\n== %s\n", s) }

func main() {
	esbuild := flag.String("esbuild", "", "path to an esbuild binary for item 10")
	flag.Parse()
	ctx := context.Background()
	fmt.Printf("go %s, GOMAXPROCS %d\n", runtime.Version(), runtime.GOMAXPROCS(0))

	item1(ctx)
	item2(ctx)
	item3(ctx)
	item4(ctx)
	item5(ctx)
	item6(ctx)
	item7(ctx)
	item8(ctx)
	item9(ctx)
	item10(ctx, *esbuild)
	extras(ctx)
}

// 1. Idle heap per VM, and the cost of a fresh VM plus first eval.
func item1(ctx context.Context) {
	section("1 fresh VM and idle heap")
	const N = 300
	t0 := time.Now()
	for range N {
		var vm ekuma.VM
		eval(ctx, &vm, "a.js", "1+1")
	}
	fmt.Printf("fresh VM + eval(1+1):        %v\n", time.Since(t0)/N)

	h0 := heap()
	vms := make([]*ekuma.VM, 100)
	for i := range vms {
		vm := new(ekuma.VM)
		eval(ctx, vm, "a.js", "1")
		vms[i] = vm
	}
	h1 := heap()
	fmt.Printf("retained heap / idle VM:     %d KiB\n", (h1-h0)/100/1024)
	runtime.KeepAlive(vms)

	h0 = heap()
	empty := make([]*ekuma.VM, 100)
	for i := range empty {
		empty[i] = new(ekuma.VM)
	}
	h1 = heap()
	fmt.Printf("zero VM, never used:         %d B\n", (h1-h0)/100)
	runtime.KeepAlive(empty)

	vm := new(ekuma.VM)
	eval(ctx, vm, "w.js", "1")
	h0 = heap()
	eval(ctx, vm, "m.js", "globalThis.a = []; for (let i = 0; i < 1000000; i++) a.push({i})")
	h1 = heap()
	fmt.Printf("heap per {i} object:         %d B\n", (h1-h0)/1000000)
	runtime.KeepAlive(vm)
}

// 2. Bind cost versus a full parse for a ~25 KB script and module.
func item2(ctx context.Context) {
	section("2 parse versus bind, ~25 KB")
	var sb strings.Builder
	for i := range 330 {
		fmt.Fprintf(&sb, "function f%d(a){ if (a > 1) { return a * 2 + 1 } return [a, {x: a}] }\n", i)
	}
	body := sb.String()
	fmt.Printf("source size:                 %d KB\n", len(body)/1024)
	const N = 50

	t0 := time.Now()
	for range N {
		var vm ekuma.VM
		eval(ctx, &vm, "big.js", body)
	}
	full := time.Since(t0) / N
	fmt.Printf("script: new VM+parse+eval:   %v\n", full)

	t0 = time.Now()
	u := must(ekuma.ParseUnboundScript(ctx, "big.js", body))
	fmt.Printf("script: ParseUnboundScript:  %v (once)\n", time.Since(t0))
	t0 = time.Now()
	for range N {
		var vm ekuma.VM
		must(vm.BindScript(u).Evaluate(ctx))
	}
	bound := time.Since(t0) / N
	fmt.Printf("script: new VM+bind+eval:    %v (%.1fx faster)\n", bound, float64(full)/float64(bound))

	mod := body + "export const done = true;\n"
	t0 = time.Now()
	for range N {
		var vm ekuma.VM
		must(evalModule(ctx, &vm, "big.mjs", mod))
	}
	fullM := time.Since(t0) / N
	fmt.Printf("module: new VM+parse+eval:   %v\n", fullM)
	um := must(ekuma.ParseUnboundModule(ctx, "big.mjs", mod))
	t0 = time.Now()
	for range N {
		var vm ekuma.VM
		m := vm.BindModule(um)
		p := must(m.Evaluate(ctx))
		if st, _ := p.PromiseState(); st != ekuma.PromiseFulfilled {
			panic(st)
		}
	}
	boundM := time.Since(t0) / N
	fmt.Printf("module: new VM+bind+eval:    %v (%.1fx faster)\n", boundM, float64(fullM)/float64(boundM))

	// Bind alone, on a warm VM, to separate VM construction from binding.
	vm := new(ekuma.VM)
	eval(ctx, vm, "warm.js", "1")
	t0 = time.Now()
	for range N {
		vm.BindModule(um)
	}
	fmt.Printf("module: BindModule alone:    %v\n", time.Since(t0)/N)
}

// 3. Go-to-JS Invoke and JS-to-Go host-call overhead over 200,000 calls.
func item3(ctx context.Context) {
	section("3 call overhead, 200,000 calls")
	vm := new(ekuma.VM)
	fn := eval(ctx, vm, "f.js", "(x) => x + 1")
	const C = 200000
	t0 := time.Now()
	for i := range C {
		must(fn.Invoke(ctx, i))
	}
	fmt.Printf("Go->JS Invoke:               %v/call\n", time.Since(t0)/C)

	host := vm.FuncOf("host", func(_ context.Context, _ ekuma.Value, args []ekuma.Value) (any, error) {
		return args[0].Int() + 1, nil
	})
	check(vm.Global().Set(ctx, "host", host))
	loop := eval(ctx, vm, "l.js", "(n) => { let s = 0; for (let i = 0; i < n; i++) s = host(s); return s }")
	t0 = time.Now()
	r := must(loop.Invoke(ctx, C))
	el := time.Since(t0)
	base := eval(ctx, vm, "b.js", "(n) => { let s = 0; for (let i = 0; i < n; i++) s = s + 1; return s }")
	t1 := time.Now()
	must(base.Invoke(ctx, C))
	bl := time.Since(t1)
	fmt.Printf("JS->Go host call:            %v/call (loop alone %v/iter), result %d\n", el/C, bl/C, r.Int())
}

// 4. Resolving a promise from our own loop, then AwaitJobs.
func item4(ctx context.Context) {
	section("4 promise resolved from our loop")
	vm := new(ekuma.VM)
	p, res := vm.NewPromise()
	check(vm.Global().Set(ctx, "p", p))
	chain := eval(ctx, vm, "c.js", `globalThis.log = []; (async () => { const v = await p; log.push("await:" + v); const w = await Promise.resolve(v + 1); log.push("chain:" + w); return w * 2 })()`)

	// Simulate a Go goroutine finishing work and posting back to the owner goroutine.
	done := make(chan int)
	go func() { time.Sleep(5 * time.Millisecond); done <- 20 }()
	v := <-done
	check(res.Resolve(ctx, v))
	st, val := chain.PromiseState()
	fmt.Printf("after Resolve (no AwaitJobs): state=%v value=%s log=%s\n", st, val.String(), eval(ctx, vm, "l.js", "log.join(',')").String())
	ran, err := vm.AwaitJobs(ctx)
	fmt.Printf("AwaitJobs afterwards:        ran=%v err=%v\n", ran, err)

	// Resolving from inside a host callback defers the jobs to the end of the outermost call.
	p2, res2 := vm.NewPromise()
	check(vm.Global().Set(ctx, "p2", p2))
	check(vm.Global().Set(ctx, "resolveP2", vm.FuncOf("resolveP2", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
		return nil, res2.Resolve(ctx, "inner")
	})))
	out := eval(ctx, vm, "h.js", `globalThis.seen = "none"; p2.then(v => { seen = v }); resolveP2(); seen`)
	fmt.Printf("inside host callback:        seen during call=%q, after call=%q\n", out.String(), eval(ctx, vm, "s.js", "seen").String())

	// Rejection from our loop, and the unhandled-rejection report.
	var reports []string
	vm.SetUnhandledRejection(func(_ context.Context, _, reason ekuma.Value) {
		reports = append(reports, (&ekuma.ScriptError{Value: reason}).Error())
	})
	p3, res3 := vm.NewPromise()
	check(res3.Reject(ctx, errors.New("boom")))
	st3, r3 := p3.PromiseState()
	fmt.Printf("Reject(Go error):            state=%v reason=%q unhandled reports=%q\n", st3, (&ekuma.ScriptError{Value: r3}).Error(), reports)
}

// 5. A retained callback Value keeps its closure alive; measure the cost.
func item5(ctx context.Context) {
	section("5 retained callback Values")
	vm := new(ekuma.VM)
	mk := eval(ctx, vm, "mk.js", `(i) => { const data = new Array(16).fill(i); return () => data[0] + data.length }`)
	const N = 10000
	h0 := heap()
	cbs := make([]ekuma.Value, N)
	for i := range cbs {
		cbs[i] = must(mk.Invoke(ctx, i))
	}
	h1 := heap()
	fmt.Printf("retained closure (16-elem):  %d B each\n", (h1-h0)/N)
	// No JS reference to the closures exists; only Go holds them.
	eval(ctx, vm, "gc.js", "for (let i = 0; i < 200000; i++) ({x: i})")
	runtime.GC()
	got := must(cbs[N-1].Invoke(ctx))
	fmt.Printf("invoke after GC:             %d (want %d)\n", got.Int(), N-1+16)
	runtime.KeepAlive(cbs)
	cbs = nil
	h2 := heap()
	fmt.Printf("heap after dropping Values:  %+d KiB versus before retaining\n", (int64(h2)-int64(h0))/1024)
}

// 6. A cancelled context stops while(true){}; the VM is poisoned; replacement works.
func item6(ctx context.Context) {
	section("6 cancellation and poison")
	bystander := new(ekuma.VM)
	bfn := eval(ctx, bystander, "b.js", "(x) => x * 2")

	vm := new(ekuma.VM)
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	s := must(vm.ParseScript(ctx, "spin.js", "while (true) {}"))
	t0 := time.Now()
	_, err := s.Evaluate(cctx)
	fmt.Printf("cancel: err=%v (Is DeadlineExceeded=%v) after %v\n", err, errors.Is(err, context.DeadlineExceeded), time.Since(t0).Round(time.Millisecond))

	cause := errors.New("custom cause")
	vm2 := new(ekuma.VM)
	c2, cancel2 := context.WithDeadlineCause(ctx, time.Now().Add(20*time.Millisecond), cause)
	defer cancel2()
	_, err = must(vm2.ParseScript(ctx, "spin.js", "for(;;){}")).Evaluate(c2)
	fmt.Printf("cancel with cause: err=%v (Is cause=%v)\n", err, errors.Is(err, cause))

	func() {
		defer func() { fmt.Printf("reuse after cancel: panic=%v\n", recover()) }()
		vm.ParseScript(ctx, "x.js", "1")
	}()
	func() {
		defer func() { fmt.Printf("vm.Global() on poisoned VM: panic=%v\n", recover()) }()
		vm.Global()
	}()
	fmt.Printf("bystander VM still works:    %d\n", must(bfn.Invoke(ctx, 21)).Int())
	fresh := new(ekuma.VM)
	fmt.Printf("replacement VM works:        %d\n", eval(ctx, fresh, "r.js", "40+2").Int())

	// Cancellation while awaiting jobs inside an async function that spins in a microtask.
	vm3 := new(ekuma.VM)
	c3, cancel3 := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel3()
	_, err = must(vm3.ParseScript(ctx, "j.js", "Promise.resolve().then(() => { for(;;){} }); 1")).Evaluate(c3)
	fmt.Printf("spin inside a promise job:   err=%v\n", err)

	// Host panic poisons the VM.
	vm4 := new(ekuma.VM)
	check(vm4.Global().Set(ctx, "bad", vm4.FuncOf("bad", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) {
		panic("host bug")
	})))
	func() {
		defer func() { fmt.Printf("host panic propagates:       %v\n", recover()) }()
		eval(ctx, vm4, "p.js", "try { bad() } catch (e) { 'caught' }")
	}()
	func() {
		defer func() { fmt.Printf("VM after host panic:         panic=%v\n", recover()) }()
		eval(ctx, vm4, "q.js", "1")
	}()
}

// 7. SetHostData lets a host function recover its Go value; what a Proxy does to it.
func item7(ctx context.Context) {
	section("7 SetHostData and Proxy")
	vm := new(ekuma.VM)
	type handle struct{ n int }
	obj := eval(ctx, vm, "o.js", "({})")
	obj.SetHostData(&handle{n: 7})
	get := vm.FuncOf("get", func(_ context.Context, this ekuma.Value, _ []ekuma.Value) (any, error) {
		h, ok := this.HostData().(*handle)
		if !ok {
			return "no host data", nil
		}
		return h.n, nil
	})
	check(obj.Set(ctx, "get", get))
	check(vm.Global().Set(ctx, "h", obj))
	fmt.Printf("method on handle:            %s\n", eval(ctx, vm, "a.js", "String(h.get())").String())
	fmt.Printf("method through Proxy:        %s\n", eval(ctx, vm, "b.js", "String(new Proxy(h, {}).get())").String())
	fmt.Printf("Proxy, traps unwrap target:  %s\n", eval(ctx, vm, "c.js",
		`String(new Proxy(h, { get(t, k) { const v = t[k]; return typeof v === "function" ? v.bind(t) : v } }).get())`).String())
	fmt.Printf("HostData of Proxy Value:     %v\n", eval(ctx, vm, "d.js", "new Proxy(h, {})").HostData())
	fmt.Printf("HostData invisible to JS:    keys=%s\n", eval(ctx, vm, "e.js", "JSON.stringify(Reflect.ownKeys(h))").String())
	fn := vm.FuncOf("f", func(context.Context, ekuma.Value, []ekuma.Value) (any, error) { return nil, nil })
	fn.SetHostData("on a function")
	fmt.Printf("HostData on a function:      %v\n", fn.HostData())
}

// 8. using and Symbol.dispose; for await over a host async iterator; FinalizationRegistry.
func item8(ctx context.Context) {
	section("8 using, for await, FinalizationRegistry")
	vm := new(ekuma.VM)
	ns, err := evalModule(ctx, vm, "u.mjs", `
		export const log = [];
		class H { constructor(n) { this.n = n } [Symbol.dispose]() { log.push("dispose " + this.n) } }
		{
			using a = new H(1);
			using b = new H(2);
			log.push("body");
		}
		export const result = log.join(",");`)
	if err != nil {
		fmt.Printf("using:                       error %v\n", err)
	} else {
		fmt.Printf("using:                       %s\n", must(ns.Get(ctx, "result")).String())
	}
	ns, err = evalModule(ctx, vm, "au.mjs", `
		export const log = [];
		class A { async [Symbol.asyncDispose]() { log.push("asyncDispose") } }
		{ await using a = new A(); log.push("body") }
		export const result = log.join(",");`)
	if err != nil {
		fmt.Printf("await using:                 error %v\n", err)
	} else {
		fmt.Printf("await using:                 %s\n", must(ns.Get(ctx, "result")).String())
	}

	// A host-provided async iterator whose next() returns promises settled by Go.
	var pending []*ekuma.PromiseResolver
	next := vm.FuncOf("next", func(_ context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
		p, r := vm.NewPromise()
		pending = append(pending, r)
		return p, nil
	})
	iter := eval(ctx, vm, "it.js", "({})")
	check(iter.Set(ctx, "next", next))
	check(vm.Global().Set(ctx, "hostIter", iter))
	run := eval(ctx, vm, "fa.js", `
		hostIter[Symbol.asyncIterator] = function () { return this };
		globalThis.got = [];
		(async () => { for await (const v of hostIter) got.push(v); return got.join(",") })()`)
	for i := 1; i <= 3; i++ {
		if len(pending) != 1 {
			fmt.Printf("for await: expected one pending next(), got %d\n", len(pending))
			return
		}
		r := pending[0]
		pending = pending[:0]
		check(r.Resolve(ctx, map[string]any{"value": i, "done": false}))
	}
	check(pending[0].Resolve(ctx, map[string]any{"done": true}))
	st, v := run.PromiseState()
	fmt.Printf("for await over host iter:    %v %s\n", st, v.String())

	// FinalizationRegistry: drop a registered object, run the Go GC, then AwaitJobs.
	eval(ctx, vm, "fr.js", `
		globalThis.cleaned = [];
		globalThis.reg = new FinalizationRegistry(h => cleaned.push(h));
		(() => { for (let i = 0; i < 5; i++) reg.register({ big: new Array(1000).fill(i) }, "h" + i) })();`)
	var ran bool
	for range 5 {
		runtime.GC()
		r, err := vm.AwaitJobs(ctx)
		check(err)
		ran = ran || r
	}
	fmt.Printf("FinalizationRegistry:        AwaitJobs ran=%v cleaned=%s\n", ran, eval(ctx, vm, "c.js", "JSON.stringify(cleaned)").String())
	eval(ctx, vm, "n.js", "1")
	fmt.Printf("  after one more eval:       cleaned=%s\n", eval(ctx, vm, "c.js", "JSON.stringify(cleaned)").String())
	// The same without AwaitJobs: do cleanups run at the end of an ordinary call?
	vm2 := new(ekuma.VM)
	eval(ctx, vm2, "fr.js", `
		globalThis.cleaned = [];
		globalThis.reg = new FinalizationRegistry(h => cleaned.push(h));
		(() => { for (let i = 0; i < 5; i++) reg.register({ big: new Array(1000).fill(i) }, "h" + i) })();`)
	for range 5 {
		runtime.GC()
		eval(ctx, vm2, "n.js", "1")
	}
	fmt.Printf("  GC + plain eval, no AwaitJobs: cleaned=%s\n", eval(ctx, vm2, "c.js", "JSON.stringify(cleaned)").String())
	fmt.Printf("WeakRef/FinalizationRegistry typeof: %s\n", eval(ctx, vm, "w.js", "typeof WeakRef + ' ' + typeof FinalizationRegistry").String())
}

// 9. Which web globals exist in a bare VM.
func item9(ctx context.Context) {
	section("9 globals in a bare VM")
	var vm ekuma.VM
	fmt.Println(eval(ctx, &vm, "g.js", `["setTimeout","setInterval","queueMicrotask","console","URL","URLSearchParams","TextEncoder","TextDecoder","structuredClone","fetch","atob","btoa","crypto","performance","Temporal","Intl","Atomics","WebAssembly","SharedArrayBuffer","Proxy","Reflect","FinalizationRegistry","Iterator","AsyncDisposableStack","globalThis"].map(k => k + ":" + typeof globalThis[k]).join("\n")`).String())
}

// 10. TypeScript-stripped syntax under the esbuild flags ajar recommends.
func item10(ctx context.Context, esbuild string) {
	section("10 syntax after TypeScript stripping")
	features := map[string]string{
		"class fields and #private":      "class A { x = 1; #y = 2; static z = 3; get y() { return this.#y } static { A.w = 4 } } export const r = new A().y + A.z + A.w;",
		"accessor keyword":               "class A { accessor x = 1 } export const r = new A().x;",
		"logical assignment, ?. ??":      "let a = null; a ??= {b: 1}; a.c ||= 2; export const r = a?.b ?? 0;",
		"top-level await":                "export const r = await Promise.resolve(1);",
		"import attributes (parse)":      `import j from "./x.json" with { type: "json" }; export const r = j;`,
		"regex v flag and modifiers":     `export const r = [/[\p{L}--[a-z]]/v.test("A"), /(?i:a)b/.test("Ab")];`,
		"using declarations":             "class D { [Symbol.dispose]() {} } { using d = new D() } export const r = 1;",
		"decorators (stage 3)":           "function dec(v, c) { return v } @dec class A { @dec m() {} } export const r = 1;",
		"hashbang":                       "#!/usr/bin/env ajar\nexport const r = 1;",
		"bigint, numeric separators":     "export const r = 1_000n * 2n;",
		"array grouping, findLast":       "export const r = [Object.groupBy([1,2,3], x => x % 2 ? 'odd' : 'even'), [1,2].findLast(x => x)];",
		"Promise.withResolvers":          "export const r = typeof Promise.withResolvers;",
		"Set methods, Iterator helpers":  "export const r = [new Set([1,2]).union(new Set([3])).size, [1,2,3].values().map(x => x * 2).toArray()];",
		"Error.isError, Array.fromAsync": "export const r = [typeof Error.isError, typeof Array.fromAsync];",
		"RegExp.escape, Math.sumPrecise": "export const r = [typeof RegExp.escape, typeof Math.sumPrecise];",
		"Temporal":                       "export const r = typeof Temporal;",
	}
	names := make([]string, 0, len(features))
	for k := range features {
		names = append(names, k)
	}
	sortStrings(names)
	for _, name := range names {
		_, err := ekuma.ParseUnboundModule(ctx, "f.mjs", features[name])
		status := "parses"
		if err != nil {
			status = "PARSE ERROR: " + err.Error()
		} else if !strings.Contains(name, "(parse)") {
			vm := new(ekuma.VM)
			if _, err := evalModule(ctx, vm, "f.mjs", features[name]); err != nil {
				status = "parses, RUN ERROR: " + err.Error()
			} else {
				status = "parses and runs"
			}
		}
		fmt.Printf("%-32s %s\n", name+":", status)
	}

	if esbuild == "" {
		fmt.Println("esbuild: skipped (no -esbuild flag)")
		return
	}
	dir := must(os.MkdirTemp("", "m0probe-ts"))
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "main.ts")
	out := filepath.Join(dir, "main.js")
	check(os.WriteFile(in, []byte(tsSample), 0o644))
	cmd := exec.Command(esbuild, in, "--bundle", "--format=esm", "--platform=neutral", "--target=esnext",
		"--external:ajar:*", "--external:app:*", "--outfile="+out, "--log-level=warning")
	if b, err := cmd.CombinedOutput(); err != nil {
		fmt.Printf("esbuild failed: %v\n%s\n", err, b)
		return
	}
	js := string(must(os.ReadFile(out)))
	fmt.Printf("esbuild %s output: %d bytes\n", strings.TrimSpace(string(must(exec.Command(esbuild, "--version").Output()))), len(js))
	vm := new(ekuma.VM)
	ns, err := evalModule(ctx, vm, "main.js", js)
	if err != nil {
		fmt.Printf("esbuild output: ERROR %v\n--- output ---\n%s\n", err, js)
		return
	}
	fmt.Printf("esbuild output runs:         %s\n", must(ns.Get(ctx, "summary")).String())
}

const tsSample = `
import type { Thing } from "./types";
interface Point { x: number; y: number }
type Pair<T> = [T, T];
enum Color { Red, Green = "green" }
namespace Geo { export const origin: Point = { x: 0, y: 0 }; }
abstract class Shape { abstract area(): number }
class Circle extends Shape {
  static count = 0;
  #secret = 1;
  accessor label: string = "c";
  constructor(public readonly r: number, private tag?: string) { super(); Circle.count++; }
  area(): number { return Math.PI * this.r ** 2 }
  get secret() { return this.#secret }
}
function first<T>(p: Pair<T>): T { return p[0] }
function logged(v: any, c: ClassMethodDecoratorContext) { return v }
class Svc { @logged run() { return "ran" } }
const pt = { x: 1, y: 2 } satisfies Point;
const n = (pt as Point).x;
class Res { [Symbol.dispose]() { disposed = true } }
let disposed = false;
{ using r = new Res(); }
const t: Thing | undefined = undefined;
export const summary = JSON.stringify({
  enum: [Color.Red, Color.Green], ns: Geo.origin, area: Math.round(new Circle(2).area()),
  count: Circle.count, secret: new Circle(1).secret, first: first<number>([5, 6]), n,
  dec: new Svc().run(), disposed, t: t ?? null, label: new Circle(1).label,
  awaited: await Promise.resolve("tla"),
});
`

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// extras checks facts the sandbox depends on beyond the ten items.
func extras(ctx context.Context) {
	section("extras for the sandbox design")
	vm := new(ekuma.VM)
	_, err := must(vm.ParseScript(ctx, "thrower.js", "function inner() { throw new TypeError('bad input') }\nfunction outer() { inner() }\nouter()")).Evaluate(ctx)
	se, ok := errors.AsType[*ekuma.ScriptError](err)
	fmt.Printf("ScriptError: ok=%v\n  Error(): %q\n", ok, err)
	if ok {
		name := must(se.Value.Get(ctx, "name"))
		msg := must(se.Value.Get(ctx, "message"))
		stack := must(se.Value.Get(ctx, "stack"))
		fmt.Printf("  name=%q message=%q\n  stack=%q\n", name.String(), msg.String(), stack.String())
	}
	_, err = vm.ParseScript(ctx, "syn.js", "let = ;")
	var syn *ekuma.SyntaxError
	fmt.Printf("SyntaxError: as=%v %v\n", errors.As(err, &syn), err)

	var fakeNow = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	vm.SetClock(func() time.Time { return fakeNow })
	fmt.Printf("SetClock -> Date.now():      %s\n", eval(ctx, vm, "d.js", "new Date(Date.now()).toISOString()").String())

	// AwaitJobs inside an evaluation, and Evaluate during a host callback.
	check(vm.Global().Set(ctx, "reenter", vm.FuncOf("reenter", func(ctx context.Context, _ ekuma.Value, _ []ekuma.Value) (any, error) {
		_, err := vm.AwaitJobs(ctx)
		return fmt.Sprint(err), nil
	})))
	fmt.Printf("AwaitJobs from host fn:      %s\n", eval(ctx, vm, "r.js", "reenter()").String())

	// Promise returned by an async function that never settles.
	p := eval(ctx, vm, "n.js", "(async () => { await new Promise(() => {}) })()")
	st, _ := p.PromiseState()
	ran, err := vm.AwaitJobs(ctx)
	fmt.Printf("never-settling promise:      state=%v AwaitJobs ran=%v err=%v\n", st, ran, err)

	// Call stack depth.
	_, err = must(vm.ParseScript(ctx, "deep.js", "function r(n) { return r(n + 1) } r(0)")).Evaluate(ctx)
	fmt.Printf("unbounded recursion:         %v\n", firstLine(err))
	depth := eval(ctx, vm, "depth.js", "let d = 0; function r() { d++; r(); } try { r() } catch {} d")
	fmt.Printf("non-tail call depth:         %d frames\n", depth.Int())
	tail := eval(ctx, vm, "tail.js", `"use strict"; function t(n) { return n === 0 ? "ok" : t(n - 1) } t(1e6)`)
	fmt.Printf("strict tail calls, 1e6 deep: %s (proper tail calls)\n", tail.String())
	_, err = must(vm.ParseScript(ctx, "ptc.js", `"use strict"; function c() { throw new Error("x") } function f() { return c() } f()`)).Evaluate(ctx)
	fmt.Printf("stack through a tail call:   %q\n", err.Error())
}

func firstLine(err error) string {
	if err == nil {
		return "<nil>"
	}
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
