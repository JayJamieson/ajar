// SPDX-License-Identifier: MIT

package platform_test

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/clock"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
)

func TestPerformance(t *testing.T) {
	leakcheck.Check(t)
	clk := clock.NewFake(time.UnixMilli(1_700_000_000_000))
	sb := load(t, `export const read = () => [performance.now(), performance.timeOrigin, typeof performance.toJSON()];`,
		sandbox.Config{Clock: clk, Globals: []sandbox.Installer{platform.Performance()}})
	if got := call(t, sb, "read"); got != `[0,1700000000000,"object"]` {
		t.Fatalf("at start: %s", got)
	}
	clk.Advance(1500*time.Millisecond + 250*time.Microsecond)
	if got := call(t, sb, "read"); got != `[1500.25,1700000000000,"object"]` {
		t.Fatalf("after 1.50025s: %s", got)
	}
}

func TestCrypto(t *testing.T) {
	leakcheck.Check(t)
	checks(t, []sandbox.Installer{platform.Crypto()}, map[string]string{
		`(() => { const a = new Uint8Array(16); return crypto.getRandomValues(a) === a; })()`:               `{"ok":true}`,
		`crypto.getRandomValues(new BigInt64Array(2)).length`:                                               `{"ok":2}`,
		`crypto.getRandomValues(new Float64Array(2))`:                                                       `{"threw":"TypeMismatchError: getRandomValues: Float64Array is not an integer typed array"}`,
		`crypto.getRandomValues(new Uint8Array(65537))`:                                                     `{"threw":"QuotaExceededError: getRandomValues: more than 65536 bytes requested"}`,
		`crypto.getRandomValues([1, 2])`:                                                                    `{"threw":"TypeError: getRandomValues: argument must be an integer typed array"}`,
		`/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(crypto.randomUUID())`: `{"ok":true}`,
	})

	// A seeded Rand makes the output reproducible.
	sample := func() string {
		sb := load(t, `export const s = () => [crypto.randomUUID(), [...crypto.getRandomValues(new Uint8Array(4))]];`,
			sandbox.Config{Rand: rand.NewChaCha8([32]byte{7}), Globals: []sandbox.Installer{platform.Crypto()}})
		return call(t, sb, "s")
	}
	a, b := sample(), sample()
	if a != b || !regexp.MustCompile(`^\["[0-9a-f-]{36}",\[\d+,\d+,\d+,\d+\]\]$`).MatchString(a) {
		t.Fatalf("seeded samples differ or are malformed:\n%s\n%s", a, b)
	}
	// A view into a larger buffer fills only its own bytes.
	sb := load(t, `export const v = () => { const b = new Uint8Array(8); crypto.getRandomValues(new Uint8Array(b.buffer, 2, 4)); return [b[0], b[1], b[6], b[7]]; };`,
		sandbox.Config{Globals: []sandbox.Installer{platform.Crypto()}})
	if got := call(t, sb, "v"); !strings.HasPrefix(got, "[0,0,0,0]") {
		t.Fatalf("bytes outside the view changed: %s", got)
	}
}
