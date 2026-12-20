// Package pco is a minimal, read-only client for the Planning Center Calendar
// API (https://developer.planning.center/docs/#/apps/calendar). It started as
// a copy of the planning-center-kiosk client.
//
// It authenticates with a Personal Access Token (application ID + secret sent
// as HTTP Basic auth). Personal Access Tokens do not expire, which suits an
// unattended service.
package pco

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the production Planning Center API.
const DefaultBaseURL = "https://api.planningcenteronline.com"

const (
	userAgent   = "planningbee"
	maxAttempts = 3
	// maxPages guards against a pagination loop caused by a misbehaving server.
	maxPages = 50
)

// Client talks to the Planning Center API. It is safe for concurrent use.
type Client struct {
	base       *url.URL
	appID      string
	secret     string
	httpClient *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at a different API host (used by tests).
func WithBaseURL(raw string) Option {
	return func(c *Client) {
		u, err := url.Parse(raw)
		if err == nil {
			c.base = u
		}
	}
}

// WithHTTPClient replaces the underlying HTTP client.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.httpClient = h }
}

// NewClient returns a client authenticated with a Personal Access Token.
func NewClient(appID, secret string, opts ...Option) *Client {
	base, _ := url.Parse(DefaultBaseURL)
	c := &Client{
		base:       base,
		appID:      appID,
		secret:     secret,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// APIError is returned when Planning Center responds with a non-2xx status.
type APIError struct {
	StatusCode int
	URL        string
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("pco: %s returned %d: %s", e.URL, e.StatusCode, e.Body)
}

// resource and document model the subset of JSON:API that we need.
type resource[A any] struct {
	Type          string                  `json:"type"`
	ID            string                  `json:"id"`
	Attributes    A                       `json:"attributes"`
	Relationships map[string]relationship `json:"relationships"`
}

// relationship is a to-one or to-many link; Data is an object or an array.
type relationship struct {
	Data json.RawMessage `json:"data"`
}

// ref is a JSON:API resource identifier.
type ref struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// refs returns the identifiers in a relationship, whether to-one or to-many.
func (r relationship) refs() []ref {
	var many []ref
	if json.Unmarshal(r.Data, &many) == nil {
		return many
	}
	var one ref
	if json.Unmarshal(r.Data, &one) == nil && one.ID != "" {
		return []ref{one}
	}
	return nil
}

// included is a sideloaded resource with attributes left raw.
type included = resource[json.RawMessage]

type document[A any] struct {
	Data     []resource[A] `json:"data"`
	Included []included    `json:"included"`
	Links    struct {
		Next string `json:"next"`
	} `json:"links"`
}

// listAll fetches every page by following links.next, returning the data and
// any sideloaded (included) resources.
func listAll[A any](ctx context.Context, c *Client, path string, query url.Values) ([]resource[A], []included, error) {
	var all []resource[A]
	var inc []included
	next := c.resolve(path, query)
	for range maxPages {
		doc, err := getDocument[A](ctx, c, next)
		if err != nil {
			return nil, nil, err
		}
		all = append(all, doc.Data...)
		inc = append(inc, doc.Included...)
		if doc.Links.Next == "" {
			return all, inc, nil
		}
		next, err = c.sameOrigin(doc.Links.Next)
		if err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, fmt.Errorf("pco: %s: more than %d pages", path, maxPages)
}

func (c *Client) resolve(path string, query url.Values) *url.URL {
	u := c.base.JoinPath(path)
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	u.RawQuery = query.Encode()
	return u
}

// sameOrigin parses a pagination link and refuses to follow it to another
// host, so credentials are never sent anywhere but the configured API.
func (c *Client) sameOrigin(raw string) (*url.URL, error) {
	u, err := c.base.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("pco: bad next link %q: %w", raw, err)
	}
	if u.Scheme != c.base.Scheme || u.Host != c.base.Host {
		return nil, fmt.Errorf("pco: refusing to follow next link to %s", u.Host)
	}
	return u, nil
}

func getDocument[A any](ctx context.Context, c *Client, u *url.URL) (*document[A], error) {
	body, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	var doc document[A]
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("pco: decoding %s: %w", u.Path, err)
	}
	return &doc, nil
}

// get performs an authenticated GET, retrying when rate limited (429).
func (c *Client) get(ctx context.Context, u *url.URL) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth(c.appID, c.secret)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", userAgent)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("pco: GET %s: %w", u.Path, err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("pco: reading %s: %w", u.Path, err)
		}

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return body, nil
		case resp.StatusCode == http.StatusTooManyRequests && attempt < maxAttempts:
			if err := sleep(ctx, retryAfter(resp.Header.Get("Retry-After"))); err != nil {
				return nil, err
			}
			continue
		default:
			return nil, &APIError{StatusCode: resp.StatusCode, URL: u.Path, Body: truncate(string(body), 200)}
		}
	}
}

func retryAfter(h string) time.Duration {
	if secs, err := strconv.Atoi(h); err == nil && secs >= 0 && secs <= 120 {
		return time.Duration(secs) * time.Second
	}
	return 5 * time.Second
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// IsAuthError reports whether err means the token was rejected.
func IsAuthError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		(apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden)
}
