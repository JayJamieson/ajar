// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JayJamieson/ajar/internal/leakcheck"
)

func serveTest(t *testing.T, size, maxUses int, deadline time.Duration) (*httptest.Server, *Pool) {
	t.Helper()
	pool, err := newPool(size, deadline)
	if err != nil {
		t.Fatal(err)
	}
	pool.MaxUses = maxUses
	t.Cleanup(func() { pool.Close() })
	srv := httptest.NewServer(handler(pool, slog.New(slog.DiscardHandler)))
	t.Cleanup(srv.Close)
	return srv, pool
}

func send(t *testing.T, srv *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Error(err)
	}
	return res.StatusCode, string(b)
}

type counted struct {
	Sandbox string `json:"sandbox"`
	Calls   int    `json:"calls"`
}

func count(t *testing.T, srv *httptest.Server) counted {
	t.Helper()
	status, body := send(t, srv, "GET", "/count", "")
	var c counted
	if status != http.StatusOK || json.Unmarshal([]byte(body), &c) != nil {
		t.Fatalf("GET /count = %d %q", status, body)
	}
	return c
}

func TestConcurrentRequests(t *testing.T) {
	leakcheck.Check(t)
	srv, _ := serveTest(t, 4, 1000, time.Second)
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			want := fmt.Sprintf("request %d", i)
			if status, body := send(t, srv, "POST", "/echo", want); status != http.StatusOK || body != want {
				t.Errorf("POST /echo %q = %d %q", want, status, body)
			}
		})
	}
	wg.Wait()
}

func TestSandboxReplacedAfterMaxUses(t *testing.T) {
	leakcheck.Check(t)
	srv, _ := serveTest(t, 1, 3, time.Second)
	var got []counted
	for range 7 {
		got = append(got, count(t, srv))
	}
	for i, c := range got {
		if want := (counted{got[i-i%3].Sandbox, i%3 + 1}); c != want {
			t.Errorf("call %d = %+v, want %+v", i+1, c, want)
		}
	}
	if got[0].Sandbox == got[3].Sandbox || got[3].Sandbox == got[6].Sandbox {
		t.Errorf("a sandbox served more than 3 calls: %+v", got)
	}
}

func TestSandboxReplacedAfterError(t *testing.T) {
	leakcheck.Check(t)
	srv, _ := serveTest(t, 1, 1000, time.Second)
	before := count(t, srv)
	if again := count(t, srv); again != (counted{before.Sandbox, 2}) {
		t.Fatalf("second call = %+v, want sandbox %s with calls 2", again, before.Sandbox)
	}
	status, body := send(t, srv, "GET", "/throw", "")
	if status != http.StatusInternalServerError || strings.Contains(body, "throws") {
		t.Fatalf("GET /throw = %d %q, want 500 without the script's message", status, body)
	}
	if after := count(t, srv); after.Sandbox == before.Sandbox || after.Calls != 1 {
		t.Fatalf("after /throw got %+v, want a new sandbox with calls 1 (old one was %s)", after, before.Sandbox)
	}
}

func TestLoopStoppedAtDeadline(t *testing.T) {
	leakcheck.Check(t)
	const deadline = 200 * time.Millisecond
	srv, _ := serveTest(t, 1, 1000, deadline)
	before := count(t, srv)
	start := time.Now()
	status, body := send(t, srv, "GET", "/loop", "")
	elapsed := time.Since(start)
	if status != http.StatusInternalServerError || strings.Contains(body, "deadline") {
		t.Fatalf("GET /loop = %d %q, want 500 without the sandbox error", status, body)
	}
	if elapsed < deadline || elapsed > deadline+time.Second {
		t.Errorf("GET /loop took %v, want about %v", elapsed, deadline)
	}
	for range 3 {
		if after := count(t, srv); after.Sandbox == before.Sandbox {
			t.Fatalf("after /loop got %+v, want a new sandbox", after)
		}
	}
}

func TestCloseWithWaitingRequests(t *testing.T) {
	leakcheck.Check(t)
	const deadline = 500 * time.Millisecond
	srv, pool := serveTest(t, 1, 1000, deadline)
	count(t, srv)

	var wg sync.WaitGroup
	wg.Go(func() {
		if status, _ := send(t, srv, "GET", "/loop", ""); status != http.StatusInternalServerError {
			t.Errorf("GET /loop = %d, want 500", status)
		}
	})
	time.Sleep(50 * time.Millisecond)
	for range 3 {
		wg.Go(func() {
			if status, body := send(t, srv, "GET", "/count", ""); status != http.StatusServiceUnavailable {
				t.Errorf("GET /count waiting through Close = %d %q, want 503", status, body)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	pool.Close()
	if elapsed := time.Since(start); elapsed > deadline+time.Second {
		t.Errorf("Close took %v, want at most about the %v deadline", elapsed, deadline)
	}
	wg.Wait()
	if status, _ := send(t, srv, "GET", "/count", ""); status != http.StatusServiceUnavailable {
		t.Errorf("GET /count after Close = %d, want 503", status)
	}
}
