// SPDX-License-Identifier: MIT

package cli_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
	"github.com/JayJamieson/ajar/internal/sbtest"
)

// fakeS3 serves path-style GetObject requests from objects (path to body),
// records each request's Authorization header, and answers NoSuchKey for
// anything else.
type fakeS3 struct {
	objects map[string]string
	mu      sync.Mutex
	auth    []string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	body, ok := f.objects[r.URL.Path]
	if r.Method != http.MethodGet || !ok {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
		return
	}
	w.Header().Set("ETag", `"etag-`+r.URL.Path+`"`)
	w.Write([]byte(body))
}

// offlineAWS gives the AWS SDK static test credentials and stops it from
// reading config files, profiles or the instance metadata service.
func offlineAWS(t *testing.T) {
	none := filepath.Join(t.TempDir(), "none")
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID":           "AKIATEST",
		"AWS_SECRET_ACCESS_KEY":       "secret",
		"AWS_REGION":                  "us-east-1",
		"AWS_CONFIG_FILE":             none,
		"AWS_SHARED_CREDENTIALS_FILE": none,
		"AWS_EC2_METADATA_DISABLED":   "true",
	} {
		t.Setenv(k, v)
	}
	for _, k := range []string{"AWS_PROFILE", "AWS_SESSION_TOKEN", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

func TestS3Source(t *testing.T) {
	leakcheck.Check(t)
	offlineAWS(t)
	store := &fakeS3{objects: map[string]string{
		"/code/v1/main.js":     `import { twice } from "./lib/util.js"; export function run(n) { return twice(n); }`,
		"/code/v1/lib/util.js": `export const twice = (n) => n * 2;`,
		"/code/v1/broken.js":   `import "./lib/absent.js";`,
	}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	dir := sbtest.WriteDir(t, map[string]string{"ajar.json": `{
		"source": { "s3": { "bucket": "code", "prefix": "v1", "endpoint": "` + srv.URL + `", "pathStyle": true } }
	}`})

	code, out, errOut := ajar(t, dir, nil, "call", "main.js", "run", "[21]")
	if code != 0 || out != "42\n" {
		t.Fatalf("call from S3: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, out, _ := ajar(t, dir, nil, "check"); code != 0 || !strings.Contains(out, "ok    main.js") {
		t.Fatalf("check from S3: exit %d\n%s", code, out)
	}
	code, out, _ = ajar(t, dir, nil, "run", "broken.js")
	if code != 1 {
		t.Fatalf("run broken.js: exit %d, want 1", code)
	}
	code, _, errOut = ajar(t, dir, nil, "run", "missing.js")
	if code != 1 || !strings.Contains(errOut, "file does not exist") {
		t.Fatalf("run missing.js: exit %d, stderr %q; want a not-exist error", code, errOut)
	}
	if code, _, errOut := ajar(t, dir, nil, "test"); code != 1 || !strings.Contains(errOut, "cannot be listed") {
		t.Fatalf("test from S3: exit %d, stderr %q", code, errOut)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.auth) == 0 {
		t.Fatal("the fake S3 received no requests")
	}
	for _, a := range store.auth {
		if !strings.HasPrefix(a, "AWS4-HMAC-SHA256 Credential=AKIATEST/") {
			t.Fatalf("a request was not signed with the test credentials: %q", a)
		}
	}

	bad := sbtest.WriteDir(t, map[string]string{"ajar.json": `{"source": {"s3": {"prefix": "v1"}}}`})
	if code, _, errOut := ajar(t, bad, nil, "run"); code != 1 || !strings.Contains(errOut, "needs a bucket") {
		t.Fatalf("an s3 source without a bucket: exit %d, stderr %q", code, errOut)
	}
}
