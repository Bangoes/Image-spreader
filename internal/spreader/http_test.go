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
