// SPDX-License-Identifier: MIT

// Command workerpool runs the design's crawler: eight JavaScript workers pull
// URLs from a go.chan, a go.semaphore lets four of them fetch at once, and the
// pages go into a go.map. fetchPage is a Go host function that returns fake
// page text after a short delay, so the example needs no network.
//
//	go run ./examples/workerpool -pages 50
package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"sync"
	"time"

	"github.com/JayJamieson/ajar/gostd"
	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed scripts
var scripts embed.FS

// Page is fetchPage's argument.
type Page struct {
	URL string `json:"url"`
}

// pages is the app:pages host module's state: how often each URL was fetched,
// and how many fetches were running at once.
type pages struct {
	delay   time.Duration
	mu      sync.Mutex
	fetched map[string]int
	running int
	peak    int
}

func (p *pages) module() *host.Module {
	return host.NewModule("app:pages").Func("fetchPage", host.Fn(func(ctx context.Context, pg Page) (string, error) {
		p.mu.Lock()
		p.fetched[pg.URL]++
		p.running++
		p.peak = max(p.peak, p.running)
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			p.running--
			p.mu.Unlock()
		}()
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "<html><title>" + pg.URL + "</title><body>fake page</body></html>", nil
	}))
}

// Crawl is what a crawl did.
type Crawl struct {
	Count   int            // what the script's crawl returned
	Fetched map[string]int // fetches per URL
	Peak    int            // most fetches running at once
}

// run crawls urls in a fresh sandbox, with each fetch taking delay.
func run(ctx context.Context, urls []string, delay time.Duration) (Crawl, error) {
	sub, err := fs.Sub(scripts, "scripts")
	if err != nil {
		return Crawl{}, err
	}
	p := &pages{delay: delay, fetched: map[string]int{}}
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(sub),
		Globals: []sandbox.Installer{platform.Core(), gostd.Install(gostd.Options{}), p.module()},
	})
	if err != nil {
		return Crawl{}, err
	}
	defer sb.Close()
	if err := sb.Load(ctx, "crawl.js"); err != nil {
		return Crawl{}, err
	}
	arg, err := json.Marshal(urls)
	if err != nil {
		return Crawl{}, err
	}
	res, err := sb.Call(ctx, "crawl", arg)
	if err != nil {
		return Crawl{}, err
	}
	var c Crawl
	if err := json.Unmarshal(res, &c.Count); err != nil {
		return Crawl{}, fmt.Errorf("crawl returned %s: %w", res, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c.Fetched, c.Peak = p.fetched, p.peak
	return c, nil
}

func main() {
	n := flag.Int("pages", 50, "number of URLs to crawl")
	delay := flag.Duration("delay", 5*time.Millisecond, "simulated time per fetch")
	flag.Parse()
	urls := make([]string, *n)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://example.com/page/%d", i)
	}
	start := time.Now()
	c, err := run(context.Background(), urls, *delay)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("crawl returned %d in %v\n", c.Count, time.Since(start).Round(time.Millisecond))
	fmt.Printf("workerpool: %d pages crawled by 8 workers, at most %d fetches at once\n", len(c.Fetched), c.Peak)
}
