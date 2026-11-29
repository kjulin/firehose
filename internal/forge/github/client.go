// Package github implements forge.Forge against the GitHub REST API, plus one
// GraphQL query for review threads (REST does not say whether a thread is
// resolved).
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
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
	apiVersion    = "2022-11-28"
)

// Client talks to github.com or one GitHub Enterprise Server with one token.
type Client struct {
	base, api, graphql, token string
	http                      *http.Client
	backoff                   time.Duration // first retry delay, doubled on each retry

	// StatusContext names firehose's own commit status: SetStatus writes it
	// and CIStatus leaves it out. New sets "firehose".
	StatusContext string
	// StatusAccounts are further accounts whose status under StatusContext
	// is firehose's own, besides the account of the token: the accounts
	// firehose runs under elsewhere on the same repository.
	StatusAccounts []string

	// OwnRunID and OwnWorkflow say that firehose itself runs as a GitHub
	// Actions job: the ID of its workflow run, and the path of its workflow
	// file, such as ".github/workflows/firehose.yml". CIStatus leaves out the
	// checks of that run and of other runs of that workflow; see
	// withoutOwnRuns. Set them only for the repository the job runs in.
	OwnRunID    int64
	OwnWorkflow string

	mu       sync.Mutex
	self     string
	workflow map[int64]workflowRun // by run ID; a run never changes its workflow
}

// New returns a client for the GitHub instance whose web address is baseURL:
// "https://github.com", or the address of a GitHub Enterprise Server. token is
// a personal access token or an app installation token. httpClient may be nil.
func New(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second, CheckRedirect: checkRedirect}
	}
	base := strings.TrimRight(baseURL, "/")
	c := &Client{base: base, api: base + "/api/v3", graphql: base + "/api/graphql", token: token, http: httpClient, backoff: 500 * time.Millisecond, StatusContext: "firehose"}
	if u, err := url.Parse(base); err == nil && strings.EqualFold(u.Host, "github.com") {
		c.api, c.graphql = "https://api.github.com", "https://api.github.com/graphql"
	}
	return c
}

// checkRedirect keeps the token from following a redirect to another host.
// Job logs, for one, redirect to a storage service.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Host != via[0].URL.Host {
		req.Header.Del("Authorization")
	}
	return nil
}

// APIError is a non-2xx response from GitHub.
type APIError struct {
	Status  int
	Method  string
	Path    string // API path without the query
	Message string
	// Throttled is set when a 403 or 429 is a primary or secondary rate
	// limit: the same request can succeed later.
	Throttled bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github: %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// do performs one API call. target is an API path, or a full URL (used for
// pagination and GraphQL). in, when set, is sent as JSON. out may be nil, an
// io.Writer that receives the raw body, or a value to decode JSON into. GETs
// are retried on 429/502/503/504; writes never are.
func (c *Client) do(ctx context.Context, method, target string, q url.Values, in, out any) (http.Header, error) {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	u, path := target, target
	if strings.HasPrefix(target, "/") {
		u = c.api + target
	} else if pu, err := url.Parse(target); err == nil {
		path = pu.Path
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", apiVersion)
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
				return nil, fmt.Errorf("github: %s %s: reading response: %w", method, path, err)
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
		ae := &APIError{Status: resp.StatusCode, Method: method, Path: path, Message: c.errMessage(resp.StatusCode, body)}
		ae.Throttled = throttled(resp, ae.Message)
		return nil, ae
	}
}

// throttled reports whether a response is one of GitHub's rate limits. Both
// kinds are answered with 403 or 429. A primary limit comes with
// X-RateLimit-Remaining: 0; a secondary limit has Retry-After when GitHub
// knows the wait, and otherwise only says so in its message.
func throttled(resp *http.Response, message string) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	return resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0" ||
		strings.Contains(strings.ToLower(message), "rate limit")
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

// errMessage extracts GitHub's "message" and "errors" fields and makes sure
// the token cannot leak through them.
func (c *Client) errMessage(status int, body []byte) string {
	var e struct {
		Message string          `json:"message"`
		Errors  json.RawMessage `json:"errors"`
	}
	msg := http.StatusText(status)
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		msg = e.Message
		if len(e.Errors) > 0 && string(e.Errors) != "null" {
			msg += " " + string(e.Errors)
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

var nextLinkRE = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// pages calls each for every page of a paginated collection. page is a fresh
// value to decode one page into.
func pages[P any](ctx context.Context, c *Client, path string, q url.Values, each func(P)) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("per_page", "100")
	target := path
	for target != "" {
		var page P
		h, err := c.do(ctx, http.MethodGet, target, q, nil, &page)
		if err != nil {
			return err
		}
		each(page)
		target, q = "", nil // the next link carries the query
		if m := nextLinkRE.FindStringSubmatch(h.Get("Link")); m != nil {
			target = m[1]
		}
	}
	return nil
}

// list fetches every page of a collection that is a plain JSON array.
func list[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	var all []T
	err := pages(ctx, c, path, q, func(p []T) { all = append(all, p...) })
	return all, err
}

// gql runs one GraphQL query.
func (c *Client) gql(ctx context.Context, query string, vars map[string]any, out any) error {
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.do(ctx, http.MethodPost, c.graphql, nil, map[string]any{"query": query, "variables": vars}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		return fmt.Errorf("github: graphql: %s", resp.Errors[0].Message)
	}
	return json.Unmarshal(resp.Data, out)
}

func repoPath(project string) string { return "/repos/" + project }

func prPath(ref forge.ChangeRef) string {
	return repoPath(ref.Project) + "/pulls/" + strconv.Itoa(ref.IID)
}

func issuePath(ref forge.ChangeRef) string {
	return repoPath(ref.Project) + "/issues/" + strconv.Itoa(ref.IID)
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ParseURL splits a pull request web URL such as
// https://github.com/owner/repo/pull/42 into the instance base URL and the
// change reference. Anything after the number (/files, a query, a fragment)
// is ignored.
func ParseURL(raw string) (baseURL string, ref forge.ChangeRef, err error) {
	fail := func(why string) (string, forge.ChangeRef, error) {
		return "", forge.ChangeRef{}, fmt.Errorf("github: %q is not a pull request URL: %s", raw, why)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fail("cannot parse")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fail("need an http(s) URL with a host")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "pull" {
		return fail("expected /owner/repo/pull/number")
	}
	if !nameRE.MatchString(parts[0]) || !nameRE.MatchString(parts[1]) {
		return fail("bad owner or repository name")
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return fail("bad pull request number")
	}
	return u.Scheme + "://" + u.Host, forge.ChangeRef{Project: parts[0] + "/" + parts[1], IID: n}, nil
}
