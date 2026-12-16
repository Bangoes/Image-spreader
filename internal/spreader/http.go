// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Client is the part of the Kubernetes API the spreader uses. It is an
// interface so that tests can run Run without a cluster.
type Client interface {
	// Get decodes the JSON response of GET path into out.
	Get(path string, out any) error
	// Post sends body as JSON.
	Post(path string, body any) error
	// List returns the items of a (paginated) list.
	List(path string) ([]json.RawMessage, error)
}

// HTTPError is returned for non-2xx responses.
type HTTPError struct {
	Code int
	URL  string
	Body string
	// RetryAfter is the server's Retry-After delay, 0 when absent.
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d from %s: %s", e.Code, e.URL, strings.TrimSpace(e.Body))
}

// Retry policy of the Kubernetes client. The API server answers 429 with a
// Retry-After while a resource's watch cache is (re)initializing ("storage is
// (re)initializing", e.g. after an apiserver restart or an etcd hiccup), and
// 5xx during brief control-plane disruptions. client-go retries these; a
// one-shot scheduled run must too, or the whole run is lost.
const (
	maxAttempts   = 5
	baseBackoff   = 500 * time.Millisecond
	maxRetryDelay = 10 * time.Second
)

// sleep is a variable so tests do not wait.
var sleep = time.Sleep

// retryable says whether a failed request may be sent again. Reads are
// idempotent: any 429, 5xx gateway/availability error or transport error is
// retried. Writes are retried only on 429, which guarantees the server did
// not process the request (no risk of creating an object twice).
func retryable(err error, idempotent bool) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		switch he.Code {
		case http.StatusTooManyRequests:
			return true
		case http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return idempotent
		}
		return false
	}
	return idempotent // transport error (connection reset, timeout...)
}

// retryDelay is the server's Retry-After when given, else exponential
// backoff, capped either way.
func retryDelay(err error, attempt int) time.Duration {
	d := baseBackoff << attempt
	var he *HTTPError
	if errors.As(err, &he) && he.RetryAfter > 0 {
		d = he.RetryAfter
	}
	return min(d, maxRetryDelay)
}

// withRetry runs do until it succeeds, fails for good, or maxAttempts is
// reached; it returns the last error.
func withRetry(idempotent bool, do func() error) error {
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err = do(); err == nil || !retryable(err, idempotent) {
			return err
		}
		if attempt < maxAttempts-1 {
			d := retryDelay(err, attempt)
			Logf("WARN API request failed (attempt %d/%d), retrying in %s: %v", attempt+1, maxAttempts, d, err)
			sleep(d)
		}
	}
	return err
}

func parseRetryAfter(v string) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

func doJSON(c *http.Client, method, u string, body io.Reader, headers map[string]string, out any) error {
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if len(raw) > 512 {
			raw = raw[:512]
		}
		return &HTTPError{Code: resp.StatusCode, URL: u, Body: string(raw),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// Kube is the in-cluster Kubernetes API client (service account token and
// CA, standard library only).
type Kube struct {
	base      string
	tokenFile string
	client    *http.Client
	// No overall timeout: watch streams stay open for minutes. They are
	// bounded by the server-side timeoutSeconds and the context.
	watchClient *http.Client
}

func NewInClusterKube() (*Kube, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	if host == "" {
		host = "kubernetes.default.svc"
	}
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if port == "" {
		port = "443"
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca, err := os.ReadFile(serviceAccountDir + "/ca.crt"); err == nil {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("no certificate found in %s/ca.crt", serviceAccountDir)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	return &Kube{
		base:        "https://" + net.JoinHostPort(host, port),
		tokenFile:   serviceAccountDir + "/token",
		client:      &http.Client{Transport: tr, Timeout: 30 * time.Second},
		watchClient: &http.Client{Transport: tr},
	}, nil
}

func (k *Kube) headers(withBody bool) (map[string]string, error) {
	// Re-read on every call: projected tokens are rotated by the kubelet.
	tok, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return nil, err
	}
	h := map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(string(tok)),
		"Accept":        "application/json",
	}
	if withBody {
		h["Content-Type"] = "application/json"
	}
	return h, nil
}

func (k *Kube) Get(path string, out any) error {
	return withRetry(true, func() error {
		h, err := k.headers(false)
		if err != nil {
			return err
		}
		return doJSON(k.client, http.MethodGet, k.base+path, nil, h, out)
	})
}

func (k *Kube) Post(path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return withRetry(false, func() error {
		h, err := k.headers(true)
		if err != nil {
			return err
		}
		return doJSON(k.client, http.MethodPost, k.base+path, bytes.NewReader(b), h, nil)
	})
}

func (k *Kube) List(path string) ([]json.RawMessage, error) {
	items := []json.RawMessage{}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	cont := ""
	for {
		q := path + sep + "limit=500"
		if cont != "" {
			q += "&continue=" + url.QueryEscape(cont)
		}
		var page struct {
			Items    []json.RawMessage `json:"items"`
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
		}
		if err := k.Get(q, &page); err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		if cont = page.Metadata.Continue; cont == "" {
			return items, nil
		}
	}
}

// WatchEvent is one event of a Kubernetes watch stream.
type WatchEvent struct {
	Type   string          `json:"type"` // ADDED, MODIFIED, DELETED, BOOKMARK, ERROR
	Object json.RawMessage `json:"object"`
}

// Watcher streams watch events. Watch returns when the server ends the
// stream (normal, every few minutes), on error, or when ctx is done. It
// returns the last resourceVersion seen, to resume from. rv "" starts with a
// synthetic ADDED event for every existing object.
type Watcher interface {
	Watch(ctx context.Context, path, rv string, fn func(WatchEvent)) (string, error)
}

// ErrWatchExpired means the resourceVersion is too old (HTTP 410 Gone):
// restart the watch from "".
var ErrWatchExpired = errors.New("watch resourceVersion expired")

func (k *Kube) Watch(ctx context.Context, path, rv string, fn func(WatchEvent)) (string, error) {
	h, err := k.headers(false)
	if err != nil {
		return rv, err
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	u := k.base + path + sep + "watch=1&allowWatchBookmarks=true&timeoutSeconds=300"
	if rv != "" {
		u += "&resourceVersion=" + url.QueryEscape(rv)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return rv, err
	}
	for key, v := range h {
		req.Header.Set(key, v)
	}
	resp, err := k.watchClient.Do(req)
	if err != nil {
		return rv, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return "", ErrWatchExpired
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return rv, &HTTPError{Code: resp.StatusCode, URL: u, Body: string(b)}
	}
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var ev WatchEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return rv, nil
			}
			return rv, err
		}
		if ev.Type == "ERROR" {
			var st struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(ev.Object, &st)
			if st.Code == http.StatusGone {
				return "", ErrWatchExpired
			}
			return rv, fmt.Errorf("watch error %d: %s", st.Code, st.Message)
		}
		var obj struct {
			Metadata ObjectMeta `json:"metadata"`
		}
		if json.Unmarshal(ev.Object, &obj) == nil && obj.Metadata.ResourceVersion != "" {
			rv = obj.Metadata.ResourceVersion
		}
		if ev.Type != "BOOKMARK" {
			fn(ev)
		}
	}
}

// listAs lists path and decodes every item into T. The result is never nil.
func listAs[T any](c Client, path string) ([]T, error) {
	raw, err := c.List(path)
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(raw))
	for _, r := range raw {
		var v T
		if err := json.Unmarshal(r, &v); err != nil {
			return nil, fmt.Errorf("decoding item of %s: %w", path, err)
		}
		out = append(out, v)
	}
	return out, nil
}

// promQuery runs an instant query. It is a variable so tests can stub it.
var promQuery = func(cfg *Config, query string) ([]PromSample, error) {
	p := cfg.Prometheus
	u := strings.TrimRight(p.URL, "/") + "/api/v1/query?query=" + url.QueryEscape(query)
	h := map[string]string{"Accept": "application/json"}
	if tok := os.Getenv("PROMETHEUS_BEARER_TOKEN"); tok != "" {
		h["Authorization"] = "Bearer " + tok
	}
	var res struct {
		Status string `json:"status"`
		Data   struct {
			Result []PromSample `json:"result"`
		} `json:"data"`
	}
	c := &http.Client{Timeout: time.Duration(p.TimeoutSeconds) * time.Second}
	if err := doJSON(c, http.MethodGet, u, nil, h, &res); err != nil {
		return nil, err
	}
	if res.Status != "success" {
		return nil, fmt.Errorf("prometheus query failed: %s", query)
	}
	return res.Data.Result, nil
}

// PushMetrics sends the metrics text to the Pushgateway, if configured.
// Failures are logged, never fatal.
func PushMetrics(cfg *Config, text string) {
	m := cfg.Metrics
	if m.PushgatewayURL == "" {
		return
	}
	path := "/metrics/job/" + url.PathEscape(m.PushgatewayJob)
	keys := make([]string, 0, len(m.GroupingLabels))
	for k := range m.GroupingLabels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		path += "/" + url.PathEscape(k) + "/" + url.PathEscape(m.GroupingLabels[k])
	}
	c := &http.Client{Timeout: 30 * time.Second}
	err := doJSON(c, http.MethodPut, strings.TrimRight(m.PushgatewayURL, "/")+path, strings.NewReader(text),
		map[string]string{"Content-Type": "text/plain; version=0.0.4"}, nil)
	if err != nil {
		Logf("WARN pushing metrics to Pushgateway failed: %v", err)
	}
}
