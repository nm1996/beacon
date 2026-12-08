// Package client is the Go client for Beacon's HTTP API v1.
//
// Use Client to call the API directly: Register, Heartbeat, Discover,
// Unregister and Health map one to one onto its endpoints. Most services
// only need Announce, which registers an instance and keeps it alive in the
// background until the returned Lease is closed.
//
// The package uses only the standard library and does not depend on any
// other part of Beacon, so importing it adds nothing else to a build.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// defaultTimeout bounds every request when the caller does not supply
	// its own http.Client.
	defaultTimeout = 10 * time.Second

	// maxResponseBytes caps how much of a response body is read, so a
	// misbehaving server cannot make the client buffer without limit.
	maxResponseBytes = 16 << 20

	// userAgent identifies the client in Beacon's logs and in proxies.
	userAgent = "beacon-go-client"

	// servicesPath is the API collection every service call goes to.
	servicesPath = "/api/v1/services"

	// registerAttempts is how many times Register tries before giving up on
	// a Beacon it cannot reach.
	registerAttempts = 3

	// registerRetryDelay is how long Register waits before its first retry;
	// each further retry waits twice as long.
	registerRetryDelay = 200 * time.Millisecond

	// discoverPageSize is how many instances Discover asks for per request.
	discoverPageSize = 500

	// maxDiscoverPages bounds how many pages one Discover call follows, so a
	// faulty server or proxy that keeps handing out new cursors cannot keep
	// it busy forever. At discoverPageSize it allows five million instances.
	maxDiscoverPages = 10_000
)

// Client calls a Beacon server. It is safe for concurrent use.
//
// With WithFailoverURLs it knows several Beacon nodes and sends every
// request to one of them, moving to the next when that one cannot be
// reached.
type Client struct {
	// endpoints are the base URLs of the Beacon nodes, the one given to New
	// first. current is the index of the one requests go to.
	endpoints []*url.URL
	current   atomic.Int64

	httpClient *http.Client
	logger     *slog.Logger
	token      string

	// failoverURLs are WithFailoverURLs' arguments, parsed by New.
	failoverURLs []string
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient makes the client send requests through httpClient, for
// example to set a different timeout, a proxy or TLS settings. By default
// requests use an http.Client with a 10 second timeout. A nil httpClient
// keeps that default.
func WithHTTPClient(httpClient *http.Client) Option {
	return func(client *Client) {
		if httpClient != nil {
			client.httpClient = httpClient
		}
	}
}

// WithLogger makes the client report background events, such as a Lease
// registering again after Beacon restarted, to logger. By default nothing
// is logged, and a nil logger keeps it that way.
func WithLogger(logger *slog.Logger) Option {
	return func(client *Client) {
		if logger != nil {
			client.logger = logger
		}
	}
}

// WithToken makes the client send token as a bearer token on every request,
// for a Beacon that has authentication turned on. Use an https:// base URL
// with it, or the token crosses the network in plain text.
func WithToken(token string) Option {
	return func(client *Client) {
		client.token = token
	}
}

// WithFailoverURLs gives the client more Beacon nodes to use when the one
// it is using cannot be reached, for Beacon nodes that share PostgreSQL but
// have no load balancer in front of them. Each URL follows the rules of
// New's baseURL.
//
// Requests go to one node at a time, starting with New's baseURL. When a
// node cannot be reached, or answers 502, 503 or 504, the same request is
// sent to the next node in order, until one answers or every node has been
// tried; later requests then stay with the node that answered. Every node
// is tried at most once per request. A definite answer, such as 404 or 429,
// is never sent to another node.
//
// Resending is safe for every request the client makes: Register sends the
// same Idempotency-Key to each node, heartbeats and lookups can be
// repeated, and Unregister reports ErrNotFound if a node that could not
// answer had already removed the instance, which a Lease ignores.
func WithFailoverURLs(urls ...string) Option {
	return func(client *Client) {
		client.failoverURLs = append(client.failoverURLs, urls...)
	}
}

// New returns a client for the Beacon server at baseURL, such as
// "http://beacon:8080". baseURL may include a path prefix when Beacon is
// served behind a proxy, as in "https://example.com/beacon".
func New(baseURL string, options ...Option) (*Client, error) {
	parsed, err := parseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}

	client := &Client{
		endpoints:  []*url.URL{parsed},
		httpClient: &http.Client{Timeout: defaultTimeout},
		logger:     slog.New(slog.DiscardHandler),
	}

	for _, option := range options {
		option(client)
	}

	for _, raw := range client.failoverURLs {
		parsed, err := parseBaseURL(raw)
		if err != nil {
			return nil, err
		}

		client.endpoints = append(client.endpoints, parsed)
	}

	return client, nil
}

// parseBaseURL checks and normalizes the base URL of one Beacon node.
func parseBaseURL(baseURL string) (*url.URL, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("beacon: parse base URL: %w", err)
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("beacon: base URL %q must start with http:// or https://", baseURL)
	}

	if parsed.Host == "" {
		return nil, fmt.Errorf("beacon: base URL %q has no host", baseURL)
	}

	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return parsed, nil
}

// Register adds an instance and returns its ID and TTL.
//
// It is safe to retry, and retries on its own: without registration.ID it
// sends a random Idempotency-Key, the same on every attempt, so Beacon
// finds the instance a lost response created instead of adding another.
// It makes up to registerAttempts attempts when Beacon cannot be reached
// or answers 502, 503 or 504, and never retries a definite answer.
//
// With registration.ID, registering again returns the same instance, as
// long as it has the same name, address and port; another caller's ID, or
// the same ID with other values, fails with an error matching ErrConflict.
func (client *Client) Register(ctx context.Context, registration Registration) (Registered, error) {
	header := http.Header{}
	if registration.ID == "" {
		header.Set("Idempotency-Key", rand.Text())
	}

	var (
		response registerResponse
		err      error
	)

	for attempt := range registerAttempts {
		if attempt > 0 {
			if waitErr := sleep(ctx, registerRetryDelay<<(attempt-1)); waitErr != nil {
				return Registered{}, fmt.Errorf("%w; gave up retrying: %w", err, waitErr)
			}
		}

		_, err = client.send(ctx, http.MethodPost, servicesPath, nil, header, registerRequest(registration), &response,
			http.StatusCreated, http.StatusOK)
		if err == nil {
			return Registered{
				ID:  response.ID,
				TTL: time.Duration(response.TTLSeconds) * time.Second,
			}, nil
		}

		if !retryable(ctx, err) {
			return Registered{}, err
		}
	}

	return Registered{}, err
}

// retryable reports whether a request that failed with err may succeed if
// sent again: Beacon could not be reached, or a proxy in front of it
// reported it unavailable. A cancelled ctx is never retried.
func retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}

	var apiError *Error
	if errors.As(err, &apiError) {
		return unavailableStatus(err)
	}

	return true
}

// sleep waits for delay, or returns ctx's error if ctx ends first.
func sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Heartbeat tells Beacon the instance with id is still alive. It returns an
// error matching ErrNotFound if Beacon does not know the instance, for
// example because it expired or Beacon restarted; register again then.
func (client *Client) Heartbeat(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}

	return client.do(ctx, http.MethodPost, servicesPath+"/"+url.PathEscape(id)+"/heartbeat", nil, nil, http.StatusNoContent)
}

// Discover returns the instances registered under name, or every instance
// when name is empty, sorted by ID.
//
// It fetches them discoverPageSize at a time, following the server's next
// page links, so a large registry never has to fit in one response. A
// server without paging returns everything at once, which also works.
//
// Pages are a live view, not a snapshot: an instance registered or removed
// while Discover runs may or may not be included.
//
// Discover fails rather than return a partial list when the paging goes
// wrong: a next link without a cursor, a cursor seen before, or more than
// maxDiscoverPages pages.
func (client *Client) Discover(ctx context.Context, name string) ([]Instance, error) {
	query := url.Values{"limit": {strconv.Itoa(discoverPageSize)}}
	if name != "" {
		query.Set("name", name)
	}

	var instances []Instance

	seen := make(map[string]struct{})

	for pages := 1; ; pages++ {
		var page []instanceResponse

		header, err := client.send(ctx, http.MethodGet, servicesPath, query, nil, nil, &page, http.StatusOK)
		if err != nil {
			return nil, err
		}

		for _, item := range page {
			instances = append(instances, Instance(item))
		}

		cursor, more, err := nextCursor(header)
		if err != nil {
			return nil, err
		}

		if !more {
			break
		}

		if _, repeated := seen[cursor]; repeated {
			return nil, fmt.Errorf("beacon: server returned page cursor %q twice", cursor)
		}

		if pages == maxDiscoverPages {
			return nil, fmt.Errorf("beacon: discovery did not finish within %d pages", maxDiscoverPages)
		}

		seen[cursor] = struct{}{}
		query.Set("cursor", cursor)
	}

	if instances == nil {
		instances = []Instance{}
	}

	return instances, nil
}

// nextCursor returns the cursor of the rel="next" Link in header, and
// whether there is such a link. A next link without a usable cursor is an
// error, so a broken response is never mistaken for the last page. Only the
// cursor is taken from the link: its path is the server's own and would miss
// any prefix in front of it, such as a proxy's.
func nextCursor(header http.Header) (cursor string, more bool, err error) {
	for _, value := range header.Values("Link") {
		for link := range strings.SplitSeq(value, ",") {
			target, params, found := strings.Cut(strings.TrimSpace(link), ";")
			if !found || !strings.Contains(params, `rel="next"`) {
				continue
			}

			parsed, err := url.Parse(strings.Trim(strings.TrimSpace(target), "<>"))
			if err != nil {
				return "", false, fmt.Errorf("beacon: unreadable next page link %q: %w", target, err)
			}

			cursor := parsed.Query().Get("cursor")
			if cursor == "" {
				return "", false, fmt.Errorf("beacon: next page link %q has no cursor", target)
			}

			return cursor, true, nil
		}
	}

	return "", false, nil
}

// Unregister removes the instance with id. It returns an error matching
// ErrNotFound if Beacon does not know the instance.
func (client *Client) Unregister(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}

	return client.do(ctx, http.MethodDelete, servicesPath+"/"+url.PathEscape(id), nil, nil, http.StatusNoContent)
}

// Health reports whether Beacon is serving requests, and which version.
func (client *Client) Health(ctx context.Context) (Health, error) {
	var response Health
	if err := client.do(ctx, http.MethodGet, "/health", nil, &response, http.StatusOK); err != nil {
		return Health{}, err
	}

	return response, nil
}

// do sends one request without a body and decodes the response into out,
// if not nil, when the status is want. Any other status becomes an *Error.
func (client *Client) do(ctx context.Context, method, path string, query url.Values, out any, want int) error {
	_, err := client.send(ctx, method, path, query, nil, nil, out, want)

	return err
}

// send sends one request with the extra header and body, if not nil, and
// decodes the response into out, if not nil, when its status is one of
// wants. A 304 Not Modified has no body and leaves out alone. Any other
// status becomes an *Error. It returns the response headers.
//
// With several endpoints it starts with the current one and moves to the
// next whenever unavailable says the answer came from no node, returning
// the last error once every node has been tried.
func (client *Client) send(ctx context.Context, method, path string, query url.Values, header http.Header, body any, out any, wants ...int) (http.Header, error) {
	var encoded []byte

	if body != nil {
		var err error

		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("beacon: encode request: %w", err)
		}
	}

	count := int64(len(client.endpoints))
	start := client.current.Load()

	var (
		responseHeader http.Header
		err            error
	)

	for offset := range count {
		index := (start + offset) % count

		var answered bool

		responseHeader, answered, err = client.sendTo(ctx, client.endpoints[index], method, path, query, header, encoded, out, wants)

		moveOn := ctx.Err() == nil && (!answered || unavailableStatus(err))
		if !moveOn || offset+1 == count {
			if offset > 0 && !moveOn && client.current.CompareAndSwap(start, index) {
				client.logger.InfoContext(ctx, "beacon: switched to another node",
					slog.String("from", client.endpoints[start].Redacted()),
					slog.String("to", client.endpoints[index].Redacted()),
				)
			}

			return responseHeader, err
		}
	}

	return responseHeader, err
}

// unavailableStatus reports whether err is a 502, 503 or 504 response: a
// proxy, or Beacon itself, saying the node cannot serve the request now.
func unavailableStatus(err error) bool {
	var apiError *Error
	if !errors.As(err, &apiError) {
		return false
	}

	switch apiError.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// sendTo sends one request to the node at base; see send. answered is
// whether a response arrived, as opposed to the request failing to be sent
// or its response to be received.
func (client *Client) sendTo(ctx context.Context, base *url.URL, method, path string, query url.Values, header http.Header, encoded []byte, out any, wants []int) (responseHeader http.Header, answered bool, err error) {
	target := *base
	target.Path += path
	target.RawQuery = query.Encode()

	var reader io.Reader
	if encoded != nil {
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, false, fmt.Errorf("beacon: build request: %w", err)
	}

	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/json")

	if client.token != "" {
		request.Header.Set("Authorization", "Bearer "+client.token)
	}

	if encoded != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	for key, values := range header {
		request.Header[key] = values
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, false, fmt.Errorf("beacon: %s %s: %w", method, path, err)
	}
	defer response.Body.Close()

	limited := io.LimitReader(response.Body, maxResponseBytes)

	if !slices.Contains(wants, response.StatusCode) {
		return response.Header, true, decodeError(response.StatusCode, limited)
	}

	if out == nil || response.StatusCode == http.StatusNotModified {
		return response.Header, true, nil
	}

	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return response.Header, true, fmt.Errorf("beacon: decode %s %s response: %w", method, path, err)
	}

	return response.Header, true, nil
}

// decodeError turns an unexpected response into an *Error. Bodies that are
// not Beacon's JSON error format, such as an HTML page from a proxy, keep
// the status code and fall back to the status text as the message.
func decodeError(status int, body io.Reader) error {
	apiError := &Error{StatusCode: status, Message: http.StatusText(status)}

	var response struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	if err := json.NewDecoder(body).Decode(&response); err == nil && response.Error.Code != "" {
		apiError.Code = response.Error.Code
		apiError.Message = response.Error.Message
	}

	return apiError
}
