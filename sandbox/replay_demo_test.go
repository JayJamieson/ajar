// SPDX-License-Identifier: MIT

package sandbox_test

// M5 demo criterion 2 from docs/M5.md: a recorded run replays identically.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

const demoJS = `
import { tick } from "app:env";
let calls = 0;
let stopBackground = false;
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

export async function step(label) {
	calls++;
	if (label === "during run") stopBackground = true;
	const t0 = Date.now();
	const p0 = performance.now();
	const r = Math.random();
	const id = crypto.randomUUID();
	// Which side wins depends on timing: a 1 ms timer against a host call
	// that takes 0 to 2 ms.
	const winner = await Promise.race([
		sleep(1).then(() => "timer"),
		tick().then((t) => "host " + t.n, () => "cancelled"),
	]);
	const second = await tick();
	console.log(label, calls, t0, p0.toFixed(3), r, id, winner, second.n, second.at);
	return { label, calls, t0, r, id, winner, n: second.n, at: second.at };
}

// background ticks every 2 ms, under Run, until a step runs "during run".
// A tick still running when Run ends is cancelled.
export function background() {
	let round = 0;
	const go = () => {
		const mine = ++round;
		tick().then((t) => console.log("bg", mine, t.n, t.at), () => console.log("bg", mine, "cancelled"));
		if (!stopBackground) setTimeout(go, 2);
	};
	setTimeout(go, 5);
}

export function spin() {
	console.log("spinning from", Date.now());
	let x = 0;
	for (;;) x++;
}
`

type tickResult struct {
	N  int64     `json:"n"`
	At time.Time `json:"at"`
}

// env is the app:env host module with tick's Go function.
func env(tick func(ctx context.Context, _ struct{}) (tickResult, error)) sandbox.Installer {
	return host.NewModule("app:env").Func("tick", host.Fn(tick))
}

// lines records log records as "LEVEL message".
type lines struct {
	mu sync.Mutex
	l  []string
}

func (c *lines) Enabled(context.Context, slog.Level) bool { return true }
func (c *lines) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.l = append(c.l, r.Level.String()+" "+r.Message)
	return nil
}
func (c *lines) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *lines) WithGroup(string) slog.Handler      { return c }

func (c *lines) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.l...)
}

func (c *lines) has(prefix string) bool {
	for _, l := range c.all() {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// outcome is what a request returned, as text.
type outcome struct{ method, name, result, err string }

func outcomeOf(method, name string, result json.RawMessage, err error) outcome {
	o := outcome{method: method, name: name, result: string(result)}
	if err != nil {
		o.err = err.Error()
	}
	return o
}

func TestDemoRecordedRunReplaysIdentically(t *testing.T) {
	leakcheck.Check(t)
	ctx := testContext(t)
	src := source.Dir(writeDir(t, map[string]string{"main.js": demoJS}))

	// tick returns a counter and the real time after a random delay of up
	// to 2 ms, so the races in step are decided by timing.
	var ticks atomic.Int64
	live := func(ctx context.Context, _ struct{}) (tickResult, error) {
		select {
		case <-time.After(time.Duration(rand.N(2000)) * time.Microsecond):
		case <-ctx.Done():
			return tickResult{}, ctx.Err()
		}
		return tickResult{N: ticks.Add(1), At: time.Now()}, nil
	}
	var journal bytes.Buffer
	recLog := &lines{}
	sb, err := sandbox.New(sandbox.Config{
		Source:  src,
		Globals: []sandbox.Installer{platform.Core(), env(live)},
		Log:     slog.New(recLog),
		Name:    "demo",
		Journal: &journal,
		// Clock and Rand are nil: the real clock and crypto/rand.
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })
	var recorded []outcome
	record := func(method, name string, result json.RawMessage, err error) {
		recorded = append(recorded, outcomeOf(method, name, result, err))
	}
	record("Load", "main.js", nil, sb.Load(ctx, "main.js"))
	for _, label := range []string{"a", "b", "c"} {
		out, err := sb.Call(ctx, "step", json.RawMessage(`"`+label+`"`))
		if err != nil {
			t.Fatalf("step %s: %v", label, err)
		}
		record("Call", "step", out, err)
	}
	out, err := sb.Call(ctx, "background")
	record("Call", "background", out, err)

	// Run drives background's timers and ticks, which go on until the
	// "during run" step, so that step is served between Run's events.
	runDone := make(chan error, 1)
	go func() { runDone <- sb.Run(ctx) }()
	waitFor(t, "the first background tick", func() bool { return recLog.has("INFO bg 1 ") })
	out, err = sb.Call(ctx, "step", json.RawMessage(`"during run"`))
	if err != nil {
		t.Fatalf("step during run: %v", err)
	}
	record("Call", "step", out, err) // it returns inside Run, so before Run
	runErr := <-runDone
	if runErr != nil {
		t.Fatalf("Run: %v", runErr)
	}
	record("Run", "", nil, runErr)

	deadline, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	out, spinErr := sb.Call(deadline, "spin")
	cancel()
	if !errors.Is(spinErr, sandbox.ErrDeadline) || !errors.Is(spinErr, sandbox.ErrPoisoned) {
		t.Fatalf("spin: %v; want ErrDeadline and ErrPoisoned", spinErr)
	}
	record("Call", "spin", out, spinErr)
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !slicesHasPrefixBefore(recLog.all(), "INFO bg ", "INFO during run ") {
		t.Fatalf("no background tick was logged before the step during Run:\n%s", strings.Join(recLog.all(), "\n"))
	}
	t.Logf("journal: %d lines, %d bytes; tick ran %d times", bytes.Count(journal.Bytes(), []byte("\n")), journal.Len(), ticks.Load())

	// Replay with tick unavailable.
	saved := bytes.Clone(journal.Bytes())
	dead := func(context.Context, struct{}) (tickResult, error) {
		t.Error("tick's Go function ran during the replay")
		return tickResult{}, errors.New("unavailable")
	}
	replayCfg := func(log *lines) sandbox.Config {
		return sandbox.Config{Source: src, Globals: []sandbox.Installer{platform.Core(), env(dead)}, Log: slog.New(log)}
	}
	repLog := &lines{}
	outcomes, err := sandbox.Replay(ctx, replayCfg(repLog), bytes.NewReader(saved))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	var replayed []outcome
	for _, o := range outcomes {
		replayed = append(replayed, outcomeOf(o.Method, o.Name, o.Result, o.Err))
	}
	if !equalOutcomes(recorded, replayed) {
		t.Errorf("outcomes differ:\nrecorded: %q\nreplayed: %q", recorded, replayed)
	}
	if !errors.Is(outcomes[len(outcomes)-1].Err, sandbox.ErrPoisoned) {
		t.Errorf("replayed spin: %v; want an error matching ErrPoisoned", outcomes[len(outcomes)-1].Err)
	}
	rec, rep := recLog.all(), repLog.all()
	if strings.Join(rec, "\n") != strings.Join(rep, "\n") {
		t.Errorf("log lines differ:\nrecorded:\n%s\nreplayed:\n%s", strings.Join(rec, "\n"), strings.Join(rep, "\n"))
	}
	t.Logf("log lines, identical in both runs (%d):\n%s", len(rec), strings.Join(rec, "\n"))
	for _, o := range replayed {
		t.Logf("replayed %s %s -> %s %s", o.method, o.name, o.result, o.err)
	}

	// Edit the journal so that the last background tick returns another
	// counter. The replay cannot know until the script shows the value: the
	// line that logs it.
	edited, opLine, showLine := editLastBackgroundTick(t, saved)
	_, err = sandbox.Replay(ctx, replayCfg(&lines{}), bytes.NewReader(edited))
	var d *sandbox.Divergence
	if !errors.As(err, &d) {
		t.Fatalf("Replay of the edited journal: %v; want a *Divergence", err)
	}
	if d.Line != showLine || !strings.Contains(d.Got, " 4242 ") {
		t.Errorf("divergence at line %d, got %q; want line %d (the edited op is line %d), with the edited counter", d.Line, d.Got, showLine, opLine)
	}
	t.Logf("edited op at line %d: %v", opLine, err)
}

// slicesHasPrefixBefore reports whether a line starting with first comes
// before one starting with second.
func slicesHasPrefixBefore(l []string, first, second string) bool {
	seen := false
	for _, s := range l {
		if strings.HasPrefix(s, first) {
			seen = true
		}
		if strings.HasPrefix(s, second) {
			return seen
		}
	}
	return false
}

func equalOutcomes(a, b []outcome) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

var bgLine = regexp.MustCompile(`"data":"bg \d+ (\d+) ([^"]+)"`)

// editLastBackgroundTick changes the counter of the tick that the last "bg"
// console line shows, in the journal line of the Go result that carried it.
// Both lines are found by the tick's counter and time together, so that
// another tick at the same time cannot match.
// It returns the edited journal, that line, and the line that shows it.
func editLastBackgroundTick(t *testing.T, journal []byte) (edited []byte, opLine, showLine int) {
	t.Helper()
	ls := strings.Split(string(journal), "\n")
	var counter, at string
	for _, l := range ls {
		if m := bgLine.FindStringSubmatch(l); m != nil {
			counter, at = m[1], m[2]
		}
	}
	if at == "" {
		t.Fatal("the journal has no background console line")
	}
	old := `\"n\":` + counter + `,`
	for i, l := range ls {
		if strings.Contains(l, `"k":"op"`) && strings.Contains(l, at) && strings.Contains(l, old) {
			ls[i] = strings.Replace(l, old, `\"n\":4242,`, 1)
			opLine = i + 1
			break
		}
	}
	for i := opLine; i < len(ls); i++ {
		if strings.Contains(ls[i], " "+counter+" "+at) {
			showLine = i + 1
			break
		}
	}
	if opLine == 0 || showLine == 0 {
		t.Fatalf("found the tick at %s at op line %d, shown at line %d", at, opLine, showLine)
	}
	return []byte(strings.Join(ls, "\n")), opLine, showLine
}
