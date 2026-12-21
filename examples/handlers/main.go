// SPDX-License-Identifier: MIT

// Command handlers serves HTTP requests with Workers-style JavaScript
// handlers: a pool of sandboxes runs the script's exported fetch once per
// request, and a sandbox is replaced after its call limit or any error.
//
// By default it serves a few requests on a test server and exits:
//
//	go run ./examples/handlers
//
// With -listen it serves until interrupted:
//
//	go run ./examples/handlers -listen localhost:8080
//	curl -d hello localhost:8080/echo
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/JayJamieson/ajar/limits"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed worker
var worker embed.FS

// Request is what the script's fetch receives.
type Request struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// Response is what the script's fetch returns.
type Response struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

const maxBody = 1 << 20

// newPool returns a pool of size sandboxes running the embedded worker, each
// call stopped after deadline.
func newPool(size int, deadline time.Duration) (*Pool, error) {
	scripts, err := fs.Sub(worker, "worker")
	if err != nil {
		return nil, err
	}
	cfg := sandbox.Config{
		Source:  source.FS(scripts),
		Globals: []sandbox.Installer{platform.Core()},
		Limits:  limits.Call{Deadline: deadline},
	}
	return NewPool(cfg, "main.js", size), nil
}

// handler serves each request with one call to the script's fetch. A failed
// call is logged and answered with a bare status, so script and sandbox errors
// stay on the server.
func handler(pool *Pool, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			http.Error(w, "cannot read request body", http.StatusBadRequest)
			return
		}
		res, err := fetch(r.Context(), pool, toRequest(r, body))
		if err != nil {
			logger.Error("fetch failed", "method", r.Method, "path", r.URL.Path, "err", err)
			status := http.StatusInternalServerError
			if errors.Is(err, errPoolClosed) {
				status = http.StatusServiceUnavailable
			}
			http.Error(w, http.StatusText(status), status)
			return
		}
		for k, v := range res.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.Status)
		io.WriteString(w, res.Body)
	})
}

func toRequest(r *http.Request, body []byte) Request {
	headers := make(map[string]string, len(r.Header))
	for k, v := range r.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ", ")
	}
	return Request{
		Method:  r.Method,
		URL:     "http://" + r.Host + r.URL.RequestURI(),
		Headers: headers,
		Body:    string(body),
	}
}

func fetch(ctx context.Context, pool *Pool, req Request) (Response, error) {
	in, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	out, err := pool.Call(ctx, "fetch", in)
	if err != nil {
		return Response{}, err
	}
	var res Response
	if err := json.Unmarshal(out, &res); err != nil {
		return Response{}, fmt.Errorf("fetch returned %s: %w", out, err)
	}
	if res.Status < 100 || res.Status > 599 {
		return Response{}, fmt.Errorf("fetch returned status %d", res.Status)
	}
	return res, nil
}

func main() {
	listen := flag.String("listen", "", "serve on this address until interrupted, instead of the demo")
	size := flag.Int("size", 2, "sandboxes in the pool")
	deadline := flag.Duration("deadline", 250*time.Millisecond, "wall time per request")
	flag.Parse()
	pool, err := newPool(*size, *deadline)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	h := handler(pool, slog.Default())
	if *listen != "" {
		if err := serve(*listen, h); err != nil {
			log.Fatal(err)
		}
		return
	}
	n, err := demo(h)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("handlers: %d requests served by a pool of %d sandboxes\n", n, *size)
}

// demo sends a few requests to h on a test server and prints the responses.
func demo(h http.Handler) (int, error) {
	srv := httptest.NewServer(h)
	defer srv.Close()
	requests := []struct{ method, path, body string }{
		{"GET", "/count", ""},
		{"GET", "/count", ""},
		{"GET", "/count", ""},
		{"POST", "/echo", "hello from Go"},
		{"GET", "/throw", ""},
		{"GET", "/count", ""},
		{"GET", "/count", ""},
		{"GET", "/loop", ""},
		{"GET", "/missing", ""},
		{"GET", "/count", ""},
	}
	for _, rq := range requests {
		req, err := http.NewRequest(rq.method, srv.URL+rq.path, strings.NewReader(rq.body))
		if err != nil {
			return 0, err
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			return 0, err
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return 0, err
		}
		fmt.Printf("%-4s %-8s -> %d %s\n", rq.method, rq.path, res.StatusCode, strings.TrimSpace(string(body)))
	}
	return len(requests), nil
}

func serve(addr string, h http.Handler) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	srv := &http.Server{Addr: addr, Handler: h}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("handlers: serving on %s", addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
