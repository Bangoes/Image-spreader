// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestKubeClientPaginationAuthAndErrors(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/nodes" && r.URL.Query().Get("continue") == "":
			eq(t, r.URL.Query().Get("limit"), "500")
			_, _ = io.WriteString(w, `{"metadata":{"continue":"p2"},"items":[{"metadata":{"name":"a"}}]}`)
		case r.URL.Path == "/api/v1/nodes":
			eq(t, r.URL.Query().Get("continue"), "p2")
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"b"}}]}`)
		case r.Method == http.MethodPost:
			eq(t, r.Header.Get("Content-Type"), "application/json")
			_ = json.NewDecoder(r.Body).Decode(&posted)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status"}`)
		}
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tok, []byte("tok\n"), 0o600)
	k := &Kube{base: srv.URL, tokenFile: tok, client: srv.Client()}

	nodes, err := listAs[Node](k, "/api/v1/nodes")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, []string{nodes[0].Metadata.Name, nodes[1].Metadata.Name}, []string{"a", "b"})

	if err := k.Post("/apis/x", map[string]any{"kind": "ImagePullJob"}); err != nil {
		t.Fatal(err)
	}
	eq(t, posted["kind"], "ImagePullJob")

	v, err := KruiseVersion(k, Defaults()) // 404 -> OpenKruise not installed
	eq(t, v, "")
	if err != nil {
		t.Fatal(err)
	}
	var he *HTTPError
	if err := k.Get("/missing", nil); !errors.As(err, &he) || he.Code != 404 {
		t.Fatalf("want HTTPError 404, got %v", err)
	}
}

func TestKubeRetriesTransientErrors(t *testing.T) {
	var delays []time.Duration
	sleep = func(d time.Duration) { delays = append(delays, d) }
	defer func() { sleep = time.Sleep }()

	var gets, posts int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/flaky": // 429 with Retry-After, then 503, then OK
			gets++
			switch gets {
			case 1:
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"kind":"Status","message":"storage is (re)initializing","code":429}`)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"a"}}]}`)
			}
		case r.URL.Path == "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPost && r.URL.Path == "/post429":
			posts++
			if posts == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost:
			posts++
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tok, []byte("tok"), 0o600)
	k := &Kube{base: srv.URL, tokenFile: tok, client: srv.Client()}

	// Read: 429 then 503 are retried, Retry-After is honoured.
	nodes, err := listAs[Node](k, "/flaky")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, len(nodes), 1)
	eq(t, gets, 3)
	eq(t, delays, []time.Duration{time.Second, 2 * baseBackoff})

	// Persistent failure: gives up after maxAttempts.
	delays = nil
	var he *HTTPError
	if err := k.Get("/down", nil); !errors.As(err, &he) || he.Code != 503 {
		t.Fatalf("want HTTPError 503, got %v", err)
	}
	eq(t, len(delays), maxAttempts-1)

	// Non-transient errors are not retried.
	delays = nil
	if err := k.Get("/forbidden", nil); !errors.As(err, &he) || he.Code != 403 {
		t.Fatalf("want HTTPError 403, got %v", err)
	}
	eq(t, len(delays), 0)

	// Write: 429 is retried (not processed by the server)...
	posts = 0
	if err := k.Post("/post429", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	eq(t, posts, 2)
	// ...but 503 is not (the object may have been created).
	posts = 0
	if err := k.Post("/post503", map[string]any{}); !errors.As(err, &he) || he.Code != 503 {
		t.Fatalf("want HTTPError 503, got %v", err)
	}
	eq(t, posts, 1)
}

func TestRetryDelayCap(t *testing.T) {
	eq(t, retryDelay(&HTTPError{Code: 429, RetryAfter: time.Hour}, 0), maxRetryDelay)
	eq(t, retryDelay(errors.New("conn reset"), 10), maxRetryDelay)
	eq(t, retryDelay(errors.New("conn reset"), 0), baseBackoff)
}

func TestKubeWatchStreamAndExpiry(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eq(t, r.URL.Query().Get("watch"), "1")
		if r.URL.Query().Get("resourceVersion") == "old" {
			_, _ = io.WriteString(w, `{"type":"ERROR","object":{"kind":"Status","code":410,"message":"too old"}}`+"\n")
			return
		}
		_, _ = io.WriteString(w, `{"type":"ADDED","object":{"metadata":{"name":"a","uid":"1","resourceVersion":"10"}}}`+"\n")
		_, _ = io.WriteString(w, `{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"12"}}}`+"\n")
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tok, []byte("tok"), 0o600)
	k := &Kube{base: srv.URL, tokenFile: tok, client: srv.Client(), watchClient: srv.Client()}

	var types []string
	rv, err := k.Watch(context.Background(), "/api/v1/nodes", "", func(ev WatchEvent) { types = append(types, ev.Type) })
	if err != nil {
		t.Fatal(err)
	}
	eq(t, types, []string{"ADDED"}) // bookmarks are not passed on
	eq(t, rv, "12")                 // but they advance the resourceVersion

	rv, err = k.Watch(context.Background(), "/api/v1/nodes", "old", func(WatchEvent) {})
	if !errors.Is(err, ErrWatchExpired) || rv != "" {
		t.Fatalf("want ErrWatchExpired and rv reset, got %q %v", rv, err)
	}
}
