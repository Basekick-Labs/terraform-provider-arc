// Package client is a small HTTP client for the parts of Arc's API the
// Terraform provider manages. It classifies every answer into the outcome
// classes the provider acts on (see errors.go): a request that was refused
// before anything committed is retried here; everything else is returned to
// the resource, which knows how to resolve it.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config configures a Client.
type Config struct {
	Endpoint           string
	Token              string
	CACertPEM          string
	InsecureSkipVerify bool
	// RequestTimeout bounds one attempt of one request.
	RequestTimeout time.Duration
	// ConsistencyTimeout bounds every wait for the cluster to settle: retries
	// of refusals that committed nothing, and polls after a write.
	ConsistencyTimeout time.Duration
	UserAgent          string
}

// Client talks to one Arc node.
type Client struct {
	base               *url.URL
	token              string
	http               *http.Client
	userAgent          string
	consistencyTimeout time.Duration

	pinMu  sync.Mutex
	pinned string // node ID recorded at configure time ("" = standalone)

	clockMu     sync.Mutex
	clockOffset time.Duration
	clockKnown  bool

	// longHTTP has no per-request timeout: for operations bounded by their
	// own context (a database delete can outlast request_timeout).
	longHTTP *http.Client
}

// New builds a Client.
func New(cfg Config) (*Client, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("endpoint is required")
	}
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("endpoint %q is not an absolute URL (for example https://arc.example.com:8000)", cfg.Endpoint)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("endpoint scheme must be http or https, got %q", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("endpoint must not carry credentials; use token")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec // operator opt-in
	if cfg.CACertPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(cfg.CACertPEM)) {
			return nil, errors.New("ca_cert_pem holds no PEM certificate")
		}
		tlsCfg.RootCAs = pool
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 60 * time.Second
	}
	if cfg.ConsistencyTimeout <= 0 {
		cfg.ConsistencyTimeout = 30 * time.Second
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	tr := base.Clone()
	tr.TLSClientConfig = tlsCfg
	return &Client{
		base:  u,
		token: cfg.Token,
		http: &http.Client{
			Timeout:   cfg.RequestTimeout,
			Transport: tr,
			// Never follow a redirect: it would carry the admin token to
			// wherever the server points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		longHTTP: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		userAgent:          cfg.UserAgent,
		consistencyTimeout: cfg.ConsistencyTimeout,
	}, nil
}

// ConsistencyTimeout is the bound on waits for the cluster to settle.
func (c *Client) ConsistencyTimeout() time.Duration { return c.consistencyTimeout }

// Endpoint is the base URL, for messages.
func (c *Client) Endpoint() string { return c.base.String() }

// request is one API call.
type request struct {
	method string
	path   string // already escaped
	query  url.Values
	body   any
	// mutating requests have their failures after send classified as
	// ambiguous; reads are simply retried.
	mutating bool
	// noRetry skips the retry of refusals that committed nothing.
	noRetry bool
	// long requests are bounded by their context, not request_timeout.
	long bool
}

// response is a decoded successful answer.
type response struct {
	status int
	header http.Header
	body   []byte
}

// do sends r, retrying refusals that committed nothing until the
// consistency timeout, and decodes a 2xx body into out (when non-nil).
func (c *Client) do(ctx context.Context, r request, out any) (*response, error) {
	deadline := time.Now().Add(c.consistencyTimeout)
	backoff := 250 * time.Millisecond
	for {
		resp, err := c.once(ctx, r)
		if err == nil {
			if out != nil && len(resp.body) > 0 {
				if jerr := json.Unmarshal(resp.body, out); jerr != nil {
					return resp, fmt.Errorf("%s %s: decoding Arc's answer: %w", r.method, r.path, jerr)
				}
			}
			return resp, nil
		}
		if r.noRetry || !retryable(err) || time.Now().After(deadline) {
			return resp, err
		}
		wait := backoff
		var ae *APIError
		if errors.As(err, &ae) && ae.RetryAfter > 0 {
			wait = ae.RetryAfter
		}
		if rem := time.Until(deadline); wait > rem {
			wait = rem
		}
		if wait < 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return resp, err
		case <-time.After(wait):
		}
		if backoff < 4*time.Second {
			backoff *= 2
		}
	}
}

// once sends r a single time and classifies the outcome.
func (c *Client) once(ctx context.Context, r request) (*response, error) {
	u := *c.base
	// r.path is already escaped: keep it as the raw form, and give Path the
	// decoded form so the two agree (url.URL then sends RawPath as is).
	unescaped, err := url.PathUnescape(r.path)
	if err != nil {
		return nil, fmt.Errorf("invalid request path %q: %w", r.path, err)
	}
	u.Path = c.base.Path + unescaped
	u.RawPath = c.base.EscapedPath() + r.path
	if len(r.query) > 0 {
		u.RawQuery = r.query.Encode()
	}
	var body io.Reader
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, r.method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	hc := c.http
	if r.long {
		hc = c.longHTTP
	}
	hr, err := hc.Do(req)
	if err != nil {
		if r.mutating && sent.Load() {
			return nil, &AmbiguousError{Method: r.method, Path: r.path, Err: err}
		}
		return nil, &TransportError{Method: r.method, Path: r.path, Err: err, NotSent: !sent.Load()}
	}
	defer hr.Body.Close()
	b, err := io.ReadAll(io.LimitReader(hr.Body, 32<<20))
	if err != nil {
		if r.mutating {
			return nil, &AmbiguousError{Method: r.method, Path: r.path, Err: err}
		}
		return nil, &TransportError{Method: r.method, Path: r.path, Err: err}
	}
	resp := &response{status: hr.StatusCode, header: hr.Header, body: b}
	if hr.StatusCode >= 200 && hr.StatusCode < 300 {
		return resp, nil
	}
	ae := newAPIError(r.method, r.path, hr, b)
	if r.mutating && ae.ambiguousStatus() {
		return resp, &AmbiguousError{Method: r.method, Path: r.path, Err: ae, API: ae}
	}
	return resp, ae
}

// newAPIError decodes Arc's error body. Arc answers {"error": "..."} or
// {"error": "...", "message": "..."} or {"error": "...", "code": "..."}.
func newAPIError(method, path string, hr *http.Response, b []byte) *APIError {
	ae := &APIError{Method: method, Path: path, Status: hr.StatusCode, Body: string(b)}
	var m map[string]any
	if json.Unmarshal(b, &m) == nil {
		if s, ok := m["error"].(string); ok {
			ae.Message = s
		} else if obj, ok := m["error"].(map[string]any); ok {
			if s, ok := obj["message"].(string); ok {
				ae.Message = s
			}
		}
		if s, ok := m["message"].(string); ok {
			if ae.Message == "" {
				ae.Message = s
			} else {
				ae.Detail = s
			}
		}
		if s, ok := m["code"].(string); ok {
			ae.Code = s
		}
	}
	if ae.Message == "" {
		ae.Message = strings.TrimSpace(string(b))
	}
	if ra := hr.Header.Get("Retry-After"); ra != "" {
		if n, err := strconv.Atoi(ra); err == nil && n >= 0 {
			ae.RetryAfter = time.Duration(n) * time.Second
		}
	}
	return ae
}

// pathEscape escapes one path segment.
func pathEscape(s string) string { return url.PathEscape(s) }

func idPath(prefix string, id int64) string { return prefix + "/" + strconv.FormatInt(id, 10) }
