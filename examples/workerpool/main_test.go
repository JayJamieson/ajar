// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
)

func TestCrawlFetchesEachURLOnceFourAtATime(t *testing.T) {
	leakcheck.Check(t)
	urls := make([]string, 50)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://example.com/page/%d", i)
	}
	c, err := run(context.Background(), urls, 3*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if c.Count != len(urls) {
		t.Errorf("crawl returned %d, want %d", c.Count, len(urls))
	}
	if len(c.Fetched) != len(urls) {
		t.Errorf("fetched %d distinct URLs, want %d", len(c.Fetched), len(urls))
	}
	for _, u := range urls {
		if c.Fetched[u] != 1 {
			t.Errorf("%s fetched %d times, want 1", u, c.Fetched[u])
		}
	}
	if c.Peak > 4 || c.Peak < 2 {
		t.Errorf("at most %d fetches ran at once; want between 2 and the semaphore's 4", c.Peak)
	}
}
