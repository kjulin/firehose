// Package gitlab implements forge.Forge against the GitLab REST API v4.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

var _ forge.Forge = (*Client)(nil)

const (
	maxRetries    = 3
	maxRetryDelay = 10 * time.Second
)

// Client talks to one GitLab instance with one access token.
type Client struct {
	base, api, token string
	http             *http.Client
	backoff          time.Duration // first retry delay, doubled on each retry

	mu   sync.Mutex
	self string
}

// New returns a client for the GitLab instance at baseURL, such as
// "https://gitlab.example.com". token is a personal, project or group access
// token. httpClient may be nil.
func New(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second, CheckRedirect: checkRedirect}
	}
	base := strings.TrimRight(baseURL, "/")
	return &Client{base: base, api: base + "/api/v4", token: token, http: httpClient, backoff: 500 * time.Millisecond}
}

// checkRedirect keeps the token from following a redirect to another host;
// net/http only strips its own well-known credential headers.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Host != via[0].URL.Host {
		req.Header.Del("PRIVATE-TOKEN")
	}
	return nil
}

// APIError is a non-2xx response from GitLab.
type APIError struct {
	Status  int
	Method  string
	Path    string // API path without the query
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gitlab: %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// do performs one API call. in, when set, is sent as JSON. out may be nil, an
// io.Writer that receives the raw body, or a value to decode JSON into. GETs
// are retried on 429/502/503/504; writes never are.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any) (http.Header, error) {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	u := c.api + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		if c.token != "" {
			req.Header.Set("PRIVATE-TOKEN", c.token)
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			defer resp.Body.Close()
			switch o := out.(type) {
			case nil:
			case io.Writer:
				_, err = io.Copy(o, resp.Body)
			default:
				err = json.NewDecoder(resp.Body).Decode(out)
			}
			if err != nil {
				return nil, fmt.Errorf("gitlab: %s %s: reading response: %w", method, path, err)
			}
			return resp.Header, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if method == http.MethodGet && attempt < maxRetries && retryable(resp.StatusCode) {
			if err := sleep(ctx, c.retryDelay(resp.Header.Get("Retry-After"), attempt)); err != nil {
				return nil, err
			}
			continue
		}
		return nil, &APIError{Status: resp.StatusCode, Method: method, Path: path, Message: c.errMessage(resp.StatusCode, body)}
	}
}

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (c *Client) retryDelay(retryAfter string, attempt int) time.Duration {
	d := c.backoff << attempt
	if s, err := strconv.Atoi(retryAfter); err == nil && s >= 0 {
		d = time.Duration(s) * time.Second
	}
	return min(d, maxRetryDelay)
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

// errMessage extracts GitLab's "message" or "error" field, which may be a
// string or a structure, and makes sure the token cannot leak through it.
func (c *Client) errMessage(status int, body []byte) string {
	var e struct {
		Message json.RawMessage `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	msg := http.StatusText(status)
	if json.Unmarshal(body, &e) == nil {
		raw := e.Message
		if len(raw) == 0 {
			raw = e.Error
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			msg = s
		} else if len(raw) > 0 {
			msg = string(raw)
		}
	}
	if c.token != "" {
		msg = strings.ReplaceAll(msg, c.token, "[redacted]")
	}
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	return msg
}

// list fetches every page of a paginated collection.
func list[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("per_page", "100")
	var all []T
	for page := "1"; page != ""; {
		q.Set("page", page)
		var items []T
		h, err := c.do(ctx, http.MethodGet, path, q, nil, &items)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		page = h.Get("X-Next-Page")
	}
	return all, nil
}

func projectPath(project string) string { return "/projects/" + url.PathEscape(project) }

func mrPath(ref forge.ChangeRef) string {
	return projectPath(ref.Project) + "/merge_requests/" + strconv.Itoa(ref.IID)
}

// ParseURL splits a merge request web URL such as
// https://gitlab.example.com/group/sub/proj/-/merge_requests/42 into the
// instance base URL and the change reference. Anything after the number
// (/diffs, a query, a fragment) is ignored. GitLab installed under a relative
// URL root is not supported.
func ParseURL(raw string) (baseURL string, ref forge.ChangeRef, err error) {
	fail := func(why string) (string, forge.ChangeRef, error) {
		return "", forge.ChangeRef{}, fmt.Errorf("gitlab: %q is not a merge request URL: %s", raw, why)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fail("cannot parse")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fail("need an http(s) URL with a host")
	}
	project, rest, ok := strings.Cut(u.Path, "/merge_requests/")
	if !ok {
		return fail("no /merge_requests/ segment")
	}
	project = strings.Trim(strings.TrimSuffix(project, "/-"), "/")
	if !strings.Contains(project, "/") {
		return fail("no project path")
	}
	num, _, _ := strings.Cut(rest, "/")
	iid, err := strconv.Atoi(num)
	if err != nil || iid <= 0 {
		return fail("bad merge request number")
	}
	return u.Scheme + "://" + u.Host, forge.ChangeRef{Project: project, IID: iid}, nil
}
