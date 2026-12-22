// SPDX-License-Identifier: MIT

package host_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type DistanceArgs struct{ A, B Point }

// haversine is the great-circle distance in kilometres.
func haversine(a, b Point) float64 {
	const r = 6371.0
	rad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat, dLon := rad(b.Lat-a.Lat), rad(b.Lon-a.Lon)
	h := math.Pow(math.Sin(dLat/2), 2) + math.Cos(rad(a.Lat))*math.Cos(rad(b.Lat))*math.Pow(math.Sin(dLon/2), 2)
	return 2 * r * math.Asin(math.Sqrt(h))
}

type codeErr struct{ code, msg string }

func (e codeErr) Error() string { return e.msg }
func (e codeErr) Code() string  { return e.code }

// geoModule is the package doc's example module, plus error paths.
func geoModule() *host.Module {
	return host.NewModule("app:geo").
		Func("distance", host.Fn(func(_ context.Context, a DistanceArgs) (float64, error) {
			return haversine(a.A, a.B), nil
		})).
		Func("locate", host.Fn(func(_ context.Context, name string) (Point, error) {
			if name == "atlantis" {
				return Point{}, fmt.Errorf("lookup failed: %w", codeErr{"ERR_NOT_FOUND", "no place called atlantis"})
			}
			return Point{Lat: -41.29, Lon: 174.78}, nil
		})).
		Func("plain", host.Fn(func(context.Context, struct{}) (struct{}, error) {
			return struct{}{}, errors.New("open /srv/secret/config.yaml: permission denied")
		})).
		Const("earthRadiusKm", 6371.0)
}

func newGeo(t *testing.T, cfg sandbox.Config, mainJS string) sandbox.Sandbox {
	t.Helper()
	cfg.Source = source.Dir(sbtest.WriteDir(t, map[string]string{"main.js": mainJS}))
	cfg.Globals = append([]sandbox.Installer{geoModule()}, cfg.Globals...)
	sb := sbtest.New(t, cfg)
	sbtest.Load(t, sb, "main.js")
	return sb
}

func TestModuleFunctionsConstantsAndErrors(t *testing.T) {
	leakcheck.Check(t)
	sb := newGeo(t, sandbox.Config{}, `
		import { distance, locate, plain, earthRadiusKm } from "app:geo";
		import { HostError } from "ajar:host";
		export async function km() {
			return Math.round(await distance({ A: { lat: -36.85, lon: 174.76 }, B: await locate("wellington") }));
		}
		export const radius = () => earthRadiusKm;
		export async function errors() {
			const out = [];
			for (const f of [() => locate("atlantis"), () => plain(), () => locate(42), () => locate("a", "b"),
				() => distance({ A: { lat: "north" } })]) {
				try { await f(); out.push("resolved"); }
				catch (e) { out.push([e.name, e instanceof HostError, e.code ?? null, e.message].join("|")); }
			}
			return out;
		}
		export const kinds = () => [typeof distance, distance.name, distance(
			{ A: { lat: 0, lon: 0 }, B: { lat: 0, lon: 0 } }) instanceof Promise];
	`)
	if got := sbtest.Call(t, sb, "km"); got != "494" {
		t.Errorf("km() = %s, want 494 (Auckland to Wellington)", got)
	}
	if got := sbtest.Call(t, sb, "radius"); got != "6371" {
		t.Errorf("radius() = %s", got)
	}
	want := `["HostError|true|ERR_NOT_FOUND|lookup failed: no place called atlantis",` +
		`"HostError|true|ERR_HOST|host function failed",` +
		`"TypeError|false||invalid argument: expected Go string, got JSON number",` +
		`"TypeError|false||locate takes one argument",` +
		`"TypeError|false||invalid argument at /A/lat: expected Go float64, got JSON string"]`
	if got := sbtest.Call(t, sb, "errors"); got != want {
		t.Errorf("errors() =\n%s\nwant\n%s", got, want)
	}
	if got := sbtest.Call(t, sb, "kinds"); got != `["function","distance",true]` {
		t.Errorf("kinds() = %s", got)
	}
	if sb.Poisoned() {
		t.Fatal("host errors poisoned the sandbox")
	}
}

// Wide has a field of each type the bridge treats specially.
type Wide struct {
	I64  int64
	U64  uint64
	Big  *big.Int
	When time.Time
	Dur  time.Duration
	Raw  []byte
	Any  map[string]any
	Opt  *int  `json:"opt,omitempty"`
	Tag  int64 `json:"tag,string"`
}

func echo[T any]() host.Binding {
	return host.Fn(func(_ context.Context, v T) (T, error) { return v, nil })
}

func TestBridgeContract(t *testing.T) {
	leakcheck.Check(t)
	var seen Wide
	var mu sync.Mutex
	mod := host.NewModule("app:bridge").
		Func("wide", host.Fn(func(_ context.Context, w Wide) (Wide, error) {
			mu.Lock()
			seen = w
			mu.Unlock()
			return w, nil
		})).
		Func("any", echo[any]()).
		Func("ptr", echo[*Point]()).
		Func("bytes", echo[[]byte]()).
		Func("ints", echo[[]int]()).
		Func("big", host.Fn(func(context.Context, struct{}) (map[string]any, error) {
			return map[string]any{
				"safe":   int64(1<<53 - 1),
				"unsafe": int64(1<<53 + 1),
				"neg":    int64(-(1 << 60)),
				"u":      uint64(math.MaxUint64),
				"int":    int(1<<53 + 1),
				"intS":   int(-7),
				"uint":   uint(1 << 60),
				"bigS":   big.NewInt(42),
				"bigL":   new(big.Int).Lsh(big.NewInt(1), 100),
				"f":      1.5,
			}, nil
		}))
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		import * as b from "app:bridge";
		export const wide = () => b.wide({
			I64: 9007199254740993n, U64: 18446744073709551615n, Big: 2n ** 100n,
			When: new Date(Date.UTC(2026, 11, 21, 1, 2, 3, 456)), Dur: "1m30s",
			Raw: new Uint8Array([1, 2, 255]), Any: { keep: 1, gone: undefined, fn() {} }, tag: "77",
		});
		export const bytesFromString = () => b.bytes("AQL/");
		export const ints = () => b.ints([1, 9007199254740993n, -9007199254740993n]);
		export const big = () => b.big();
		export const topUndefined = async () => [await b.ptr(undefined), await b.ptr()];
		export async function rejects() {
			const cyclic = {}; cyclic.self = cyclic;
			const out = [];
			for (const v of [new Map(), new Set([1]), Symbol("s"), { s: Symbol("t") }, cyclic, 1n << 70n]) {
				try { await b.any(v); out.push("ok"); } catch (e) { out.push(e.name); }
			}
			return out;
		}
	`})
	sb := sbtest.New(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{mod}})
	sbtest.Load(t, sb, "main.js")

	got := sbtest.Call(t, sb, "wide")
	want := `{"I64":"9007199254740993","U64":"18446744073709551615","Big":"1267650600228229401496703205376",` +
		`"When":"2026-12-21T01:02:03.456Z","Dur":"1m30s","Raw":"AQL/","Any":{"keep":1},"tag":"77"}`
	if got != want {
		t.Errorf("wide() =\n%s\nwant\n%s", got, want)
	}
	mu.Lock()
	w := seen
	mu.Unlock()
	if w.I64 != 1<<53+1 || w.U64 != math.MaxUint64 || w.Big.Cmp(new(big.Int).Lsh(big.NewInt(1), 100)) != 0 ||
		!w.When.Equal(time.Date(2026, 12, 21, 1, 2, 3, 456e6, time.UTC)) || w.Dur != 90*time.Second ||
		string(w.Raw) != "\x01\x02\xff" || len(w.Any) != 1 || w.Tag != 77 || w.Opt != nil {
		t.Errorf("Go saw %+v", w)
	}

	if got := sbtest.Call(t, sb, "ints"); got != `[1,"9007199254740993","-9007199254740993"]` {
		t.Errorf("ints = %s", got)
	}
	if got := sbtest.Call(t, sb, "bytesFromString"); got != `"AQL/"` {
		t.Errorf("bytes = %s", got)
	}
	want = `{"bigL":"1267650600228229401496703205376","bigS":42,"f":1.5,"int":"9007199254740993","intS":-7,` +
		`"neg":"-1152921504606846976","safe":9007199254740991,"u":"18446744073709551615","uint":"1152921504606846976",` +
		`"unsafe":"9007199254740993"}`
	if got := sbtest.Call(t, sb, "big"); got != want {
		t.Errorf("big() =\n%s\nwant\n%s", got, want)
	}
	if got := sbtest.Call(t, sb, "topUndefined"); got != "[null,null]" {
		t.Errorf("topUndefined() = %s", got)
	}
	if got := sbtest.Call(t, sb, "rejects"); got != `["TypeError","TypeError","TypeError","TypeError","TypeError","ok"]` {
		t.Errorf("rejects() = %s", got)
	}
}

func TestLimits(t *testing.T) {
	leakcheck.Check(t)
	mod := host.NewModule("app:lim").
		Func("echo", echo[string]()).
		Func("blow", host.Fn(func(context.Context, struct{}) (string, error) { return strings.Repeat("x", 200), nil }))
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		import { echo, blow } from "app:lim";
		async function attempt(f) { try { await f(); return "ok"; } catch (e) { return e.name + ":" + e.code; } }
		export async function calls() {
			const out = [];
			for (let i = 0; i < 4; i++) out.push(await attempt(() => echo("hi")));
			return out;
		}
		export const bigArg = () => attempt(() => echo("y".repeat(200)));
		export const bigResult = () => attempt(() => blow());
	`})
	sb := sbtest.New(t, sandbox.Config{
		Source:  source.Dir(dir),
		Globals: []sandbox.Installer{mod},
		Limits:  limits.Call{MaxHostCalls: 3, MaxBridgeBytes: 100},
	})
	sbtest.Load(t, sb, "main.js")
	if got := sbtest.Call(t, sb, "calls"); got != `["ok","ok","ok","HostError:ERR_LIMIT_HOST_CALLS"]` {
		t.Errorf("calls() = %s", got)
	}
	if got := sbtest.Call(t, sb, "bigArg"); got != `"HostError:ERR_LIMIT_BRIDGE_BYTES"` {
		t.Errorf("bigArg() = %s", got)
	}
	if got := sbtest.Call(t, sb, "bigResult"); got != `"HostError:ERR_LIMIT_BRIDGE_BYTES"` {
		t.Errorf("bigResult() = %s", got)
	}
	if sb.Poisoned() {
		t.Fatal("limits poisoned the sandbox")
	}
}

type ctxKey struct{}

func TestCallContextAndConcurrency(t *testing.T) {
	leakcheck.Check(t)
	mod := host.NewModule("app:ctx").
		Func("whoami", host.Fn(func(ctx context.Context, _ struct{}) (string, error) {
			_, hasDeadline := ctx.Deadline()
			return fmt.Sprintf("%v %v", ctx.Value(ctxKey{}), hasDeadline), nil
		})).
		Func("wait", host.Fn(func(ctx context.Context, _ struct{}) (string, error) {
			<-ctx.Done()
			return "", context.Cause(ctx)
		})).
		Func("boom", host.Fn(func(context.Context, struct{}) (int, error) { panic("binding bug") }))
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		import { whoami, wait, boom } from "app:ctx";
		export const who = () => whoami();
		export const stuck = () => wait();
		export const explode = () => boom();
	`})
	cfg := sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{mod}, Limits: limits.Call{Deadline: 5 * time.Second}}

	// One module installed in several sandboxes at once.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			sb, err := sandbox.New(cfg)
			if err != nil {
				t.Error(err)
				return
			}
			defer sb.Close()
			ctx := context.WithValue(context.Background(), ctxKey{}, fmt.Sprint("caller", i))
			if err := sb.Load(ctx, "main.js"); err != nil {
				t.Error(err)
				return
			}
			out, err := sb.Call(ctx, "who")
			if want := fmt.Sprintf(`"caller%d true"`, i); err != nil || string(out) != want {
				t.Errorf("who() = %s, %v; want %s", out, err, want)
			}
		})
	}
	wg.Wait()

	sb := sbtest.New(t, cfg)
	sbtest.Load(t, sb, "main.js")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := sb.Call(ctx, "stuck"); !errors.Is(err, sandbox.ErrDeadline) {
		t.Fatalf("stuck(): err = %v; the binding's ctx should end with the call", err)
	}

	sb = sbtest.New(t, cfg)
	sbtest.Load(t, sb, "main.js")
	if _, err := sb.Call(context.Background(), "explode"); !errors.Is(err, sandbox.ErrPoisoned) || !strings.Contains(err.Error(), "binding bug") {
		t.Fatalf("explode(): err = %v, want ErrPoisoned", err)
	}
}

// A host call that its Call does not await is cancelled when that Call
// returns. Its result still reaches the script, and the sandbox stays usable.
func TestUnawaitedCallEndsWithItsCall(t *testing.T) {
	leakcheck.Check(t)
	mod := host.NewModule("app:wait").Func("wait", host.Fn(func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return context.Cause(ctx).Error(), nil
	}))
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		import { wait } from "app:wait";
		let p;
		export function start() { p = wait(); }
		export async function result() { return await p; }
	`})
	sb := sbtest.New(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{mod}})
	sbtest.Load(t, sb, "main.js")
	sbtest.Call(t, sb, "start")
	if got := sbtest.Call(t, sb, "result"); got != `"context canceled"` {
		t.Fatalf("result() = %s; want the host function's context cancelled when start() returned", got)
	}
	if sb.Poisoned() {
		t.Fatal("the cancelled host call poisoned the sandbox")
	}
}

func TestInstallTwiceFails(t *testing.T) {
	leakcheck.Check(t)
	m := geoModule()
	if sb, err := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{m, m}}); err == nil {
		sb.Close()
		t.Fatal("installing app:geo twice succeeded")
	}
	other := host.NewModule("app:other").Func("f", echo[int]())
	sb, err := sandbox.New(sandbox.Config{Globals: []sandbox.Installer{m, other}})
	if err != nil {
		t.Fatalf("two modules sharing ajar:host: %v", err)
	}
	sb.Close()
}

func TestBuilderPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"bad name":      func() { host.NewModule("app:x").Func("not-ident", echo[int]()) },
		"reserved name": func() { host.NewModule("app:x").Const("delete", 1) },
		"duplicate":     func() { host.NewModule("app:x").Const("a", 1).Const("a", 2) },
		"chan argument": func() { host.Fn(func(context.Context, chan int) (int, error) { return 0, nil }) },
		"func in result": func() {
			host.Fn(func(context.Context, int) (struct{ F func() }, error) { return struct{ F func() }{}, nil })
		},
		"bad const": func() { host.NewModule("app:x").Const("c", make(chan int)) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}

func TestBridgeValueErrors(t *testing.T) {
	leakcheck.Check(t)
	mod := host.NewModule("app:v").
		Func("dur", echo[time.Duration]()).
		Func("i8", echo[int8]())
	dir := sbtest.WriteDir(t, map[string]string{"main.js": `
		import { dur, i8 } from "app:v";
		const msg = async (f) => { try { await f(); return "ok"; } catch (e) { return e.name + ": " + e.message; } };
		export const run = async () => [await msg(() => dur("soon")), await msg(() => i8("300")), await msg(() => i8(5n))];
	`})
	sb := sbtest.New(t, sandbox.Config{Source: source.Dir(dir), Globals: []sandbox.Installer{mod}})
	sbtest.Load(t, sb, "main.js")
	want := `["TypeError: invalid argument: invalid duration \"soon\"","TypeError: invalid argument: invalid int8 \"300\"","ok"]`
	if got := sbtest.Call(t, sb, "run"); got != want {
		t.Errorf("run() =\n%s\nwant\n%s", got, want)
	}
}
