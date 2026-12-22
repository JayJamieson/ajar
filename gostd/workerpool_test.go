// SPDX-License-Identifier: MIT

package gostd_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

// crawlJS fetches URLs with 8 workers and at most 4 fetches in flight.
const crawlJS = `import * as go from "ajar:go";
import { fetchPage } from "app:pages";

export async function crawl(urls) {
  const jobs = go.chan({ cap: 16 });
  const results = go.map();
  const gate = go.semaphore(4);

  async function worker() {
    for await (const url of jobs) {
      const release = await gate.acquire();
      try { results.set(url, await fetchPage({ url })); }
      finally { release(); }
    }
  }

  const workers = Array.from({ length: 8 }, worker);
  for (const url of urls) await jobs.send(url);
  jobs.close();
  await Promise.all(workers);
  return results.size;
}
`

// The worker pool fetches every URL, and the semaphore keeps at most 4
// fetches running at once.
func TestWorkerPool(t *testing.T) {
	leakcheck.Check(t)
	var running, peak, calls atomic.Int32
	type page struct {
		URL string `json:"url"`
	}
	pages := host.NewModule("app:pages").Func("fetchPage", host.Fn(func(ctx context.Context, p page) (string, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		calls.Add(1)
		select {
		case <-time.After(3 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "<html>" + p.URL + "</html>", nil
	}))
	dir := sbtest.WriteDir(t, map[string]string{"crawl.js": crawlJS})
	sb := sbtest.New(t, sandbox.Config{
		Source:  source.Dir(dir),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{}), pages},
	})
	sbtest.Load(t, sb, "crawl.js")
	urls := make([]string, 50)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://example.com/%d", i)
	}
	if got := sbtest.Call(t, sb, "crawl", urls); got != "50" {
		t.Fatalf("crawl returned %s, want 50", got)
	}
	if calls.Load() != 50 {
		t.Fatalf("fetchPage ran %d times, want 50", calls.Load())
	}
	if p := peak.Load(); p > 4 || p < 2 {
		t.Fatalf("at most %d fetches ran at once; want between 2 and the semaphore's 4", p)
	}
	t.Logf("50 pages crawled by 8 workers, at most %d fetches at once", peak.Load())
}
