// Package client calls the AGIdock REST API (https://agidock.cloud/llms.txt).
//
// It owns the transport rules every caller needs: bearer auth, the project
// header for admin keys, an Idempotency-Key on every mutating call, the retry
// policy from /docs/api.md, a client-side rate limit, and one lock per VM so
// that operations on the same machine never race each other.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultEndpoint is the public API base URL. Paths below already carry /v1.
const DefaultEndpoint = "https://api.agidock.cloud"

// Config configures a Client.
type Config struct {
	Endpoint  string
	APIKey    string
	Project   string // AGIdock-Project header; only admin keys need it
	UserAgent string

	// HTTPClient defaults to a client with a 5-minute timeout: creates and
	// actions block until the hypervisor answers.
	HTTPClient *http.Client
	// MaxAttempts bounds retries of one logical call. Zero means 30.
	MaxAttempts int
	// RequestsPerMinute is the client-side rate limit. Zero means 100, below
	// the platform default of 120 per key.
	RequestsPerMinute int
	// Sleep waits between attempts; tests replace it. It must honour ctx.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Client is safe for concurrent use.
type Client struct {
	cfg     Config
	limiter *limiter
	vmLocks sync.Map // vm id -> *sync.Mutex
}

// New returns a Client. The API key is required.
func New(cfg Config) (*Client, error) {
	// Both go out as headers. file() keeps a file's final newline, and
	// net/http refuses any line break in a header before sending, which do
	// would retry for minutes as a transport error.
	cfg.APIKey = strings.TrimRight(cfg.APIKey, "\r\n")
	cfg.Project = strings.TrimRight(cfg.Project, "\r\n")
	if cfg.APIKey == "" {
		return nil, ErrNoAPIKey
	}
	if strings.ContainsAny(cfg.APIKey, "\r\n") {
		return nil, ErrBadAPIKey
	}
	if strings.ContainsAny(cfg.Project, "\r\n") {
		return nil, ErrBadProject
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	cfg.Endpoint = strings.TrimRight(cfg.Endpoint, "/")
	if err := checkEndpoint(cfg.Endpoint); err != nil {
		return nil, err
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout: 5 * time.Minute,
			// The API never redirects. Following one could turn a DELETE
			// into a GET whose body reads as success, so a redirect is an
			// error (see once).
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 30
	}
	if cfg.RequestsPerMinute == 0 {
		cfg.RequestsPerMinute = 100
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "terraform-provider-agidock"
	}
	return &Client{cfg: cfg, limiter: newLimiter(cfg.RequestsPerMinute, cfg.Sleep)}, nil
}

// permanentError marks a failure no retry can fix: a request that cannot be
// built, or a 2xx body that is not the API's JSON (an endpoint pointing at a
// website, say).
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

// ErrNoAPIKey is returned by New when Config.APIKey is empty.
var ErrNoAPIKey = errors.New("agidock: an API key is required")

// ErrBadAPIKey and ErrBadProject are returned by New when a value that is
// sent as a header contains a line break.
var (
	ErrBadAPIKey  = errors.New("agidock: the API key contains a line break")
	ErrBadProject = errors.New("agidock: the project id contains a line break")
)

// checkEndpoint refuses an endpoint that would send the bearer key in clear
// text: https only, except plain http to a loopback host (a local fake).
func checkEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("agidock: endpoint %q is not an absolute URL", endpoint)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("agidock: endpoint %q must use https; the API key would otherwise cross the network in clear text", endpoint)
}

// LockVM serialises every multi-step operation on one VM inside this process.
// The API refuses a second concurrent call on a resource with
// operation_in_progress; holding the lock keeps a stop/resize/start sequence
// from interleaving with an attach or another resize.
func (c *Client) LockVM(id string) func() {
	m, _ := c.vmLocks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Problem is an RFC 7807 error body. Code is stable; Detail states the fix.
type Problem struct {
	Status     int
	Code       string `json:"code"`
	Title      string `json:"title"`
	Detail     string `json:"detail"`
	Snapshots  []string
	Volumes    []string
	RetryAfter time.Duration
}

func (p *Problem) Error() string {
	return fmt.Sprintf("agidock: %d %s: %s", p.Status, p.Code, p.Detail)
}

// HasCode reports whether err is a Problem with one of the given codes.
func HasCode(err error, codes ...string) bool {
	var p *Problem
	if !errors.As(err, &p) {
		return false
	}
	for _, c := range codes {
		if p.Code == c {
			return true
		}
	}
	return false
}

// IsNotFound reports that the API looked for a VM or volume and found none.
// Other 404s (route_unknown from an endpoint with an extra /v1, say) say
// nothing about the resource and must not drop it from state.
func IsNotFound(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Status == http.StatusNotFound &&
		(p.Code == "vm_not_found" || p.Code == "volume_not_found")
}

// retryClass says what a failed attempt means for the next one.
type retryClass int

const (
	noRetry retryClass = iota
	// retryFreshKey: the API states nothing was applied, so a new
	// Idempotency-Key is safe and avoids replaying a stored refusal.
	retryFreshKey
	// retrySameKey: the outcome is unknown (or still running); only the
	// same key can collect it without running the operation twice.
	retrySameKey
)

func classify(p *Problem) retryClass {
	switch {
	case p.Status == http.StatusTooManyRequests:
		return retryFreshKey
	case p.Code == "service_saturated":
		return retryFreshKey
	case p.Code == "operation_in_progress", p.Code == "volume_busy", p.Code == "storage_busy":
		return retryFreshKey
	case p.Code == "idempotency_in_progress":
		return retrySameKey
	case p.Status >= 500:
		return retrySameKey
	}
	return noRetry
}

// do sends one logical call, retrying per the API's rules. out may be nil.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	mutating := method != http.MethodGet
	key := ""
	if mutating {
		key = newKey()
	}
	var lastErr error
	// Once an attempt may have reached the server (a transport error, a 5xx
	// or idempotency_in_progress), later attempts keep its key: a fresh key
	// could create a second VM beside the one that attempt started.
	outcomeUnknown := false
	for attempt := 1; attempt <= c.cfg.MaxAttempts; attempt++ {
		if attempt > 1 {
			wait := backoff(attempt)
			var p *Problem
			if errors.As(lastErr, &p) && p.RetryAfter > 0 {
				wait = p.RetryAfter
			}
			if err := c.cfg.Sleep(ctx, wait); err != nil {
				return fmt.Errorf("%w (last error: %v)", err, lastErr)
			}
		}
		if err := c.limiter.wait(ctx); err != nil {
			return err
		}
		err := c.once(ctx, method, path, key, body, out)
		if err == nil {
			return nil
		}
		lastErr = err
		var perm permanentError
		if errors.As(err, &perm) {
			return err
		}
		var p *Problem
		if !errors.As(err, &p) {
			// Transport error: the request may or may not have arrived.
			if ctx.Err() != nil {
				return err
			}
			outcomeUnknown = true
			continue
		}
		switch classify(p) {
		case noRetry:
			return err
		case retryFreshKey:
			if mutating && !outcomeUnknown {
				key = newKey()
			}
		case retrySameKey:
			outcomeUnknown = true
		}
	}
	return fmt.Errorf("agidock: %s %s gave up after %d attempts: %w", method, path, c.cfg.MaxAttempts, lastErr)
}

func (c *Client) once(ctx context.Context, method, path, key string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.Endpoint+path, rd)
	if err != nil {
		return permanentError{err}
	}
	// net/http replays a request that carries Idempotency-Key when a reused
	// connection drops before the response. That hides a possibly applied
	// first attempt from the loop in do, which could then retry with a new
	// key and create the resource twice. Without GetBody the transport
	// reports the error and do keeps the key.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if c.cfg.Project != "" {
		req.Header.Set("AGIdock-Project", c.cfg.Project)
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || len(raw) == 0 {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return permanentError{fmt.Errorf("agidock: decode %s %s (is the endpoint the API?): %w", method, path, err)}
		}
		return nil
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &Problem{Status: resp.StatusCode, Code: "redirected",
			Title:  "endpoint redirects",
			Detail: fmt.Sprintf("%s %s was redirected to %q; set endpoint to the API's own URL (default %s)", method, path, resp.Header.Get("Location"), DefaultEndpoint)}
	}
	return parseProblem(resp, raw)
}

func parseProblem(resp *http.Response, raw []byte) *Problem {
	var body struct {
		Code      string   `json:"code"`
		Title     string   `json:"title"`
		Detail    string   `json:"detail"`
		Snapshots []string `json:"snapshots"`
		Volumes   []string `json:"volumes"`
	}
	_ = json.Unmarshal(raw, &body)
	p := &Problem{
		Status:    resp.StatusCode,
		Code:      body.Code,
		Title:     body.Title,
		Detail:    body.Detail,
		Snapshots: body.Snapshots,
		Volumes:   body.Volumes,
	}
	if p.Code == "" {
		p.Code = "http_" + strconv.Itoa(resp.StatusCode)
	}
	if p.Detail == "" {
		p.Detail = strings.TrimSpace(string(raw))
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			p.RetryAfter = time.Duration(n) * time.Second
		} else if t, err := http.ParseTime(s); err == nil && time.Until(t) > 0 {
			p.RetryAfter = time.Until(t)
		}
	}
	return p
}

func backoff(attempt int) time.Duration {
	d := time.Second << min(attempt-2, 4) // 1s, 2s, 4s, 8s, 16s, 16s...
	return min(d, 15*time.Second)
}

func newKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "tf-" + hex.EncodeToString(b[:])
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// limiter is a token bucket refilled continuously at perMinute/60 per second.
type limiter struct {
	mu       sync.Mutex
	tokens   float64
	capacity float64
	rate     float64 // tokens per second
	last     time.Time
	sleep    func(context.Context, time.Duration) error
}

func newLimiter(perMinute int, sleep func(context.Context, time.Duration) error) *limiter {
	// A full bucket plus a minute of refill must stay under the API's 120
	// requests a minute: at the default 100, 16 + 100 = 116.
	capacity := float64(perMinute) / 6
	if capacity < 1 {
		capacity = 1
	}
	return &limiter{tokens: capacity, capacity: capacity, rate: float64(perMinute) / 60, last: time.Now(), sleep: sleep}
}

func (l *limiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := time.Now()
		l.tokens = min(l.capacity, l.tokens+now.Sub(l.last).Seconds()*l.rate)
		l.last = now
		if l.tokens >= 1 {
			l.tokens--
			l.mu.Unlock()
			return nil
		}
		need := time.Duration((1 - l.tokens) / l.rate * float64(time.Second))
		l.mu.Unlock()
		if err := l.sleep(ctx, need); err != nil {
			return err
		}
	}
}
