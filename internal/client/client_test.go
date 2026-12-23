package client_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
	"github.com/agidock-cloud/terraform-provider-agidock/internal/fakeapi"
)

const key = "agd_test"

type sleeps struct{ got []time.Duration }

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.got = append(s.got, d)
	return nil
}

func newClient(t *testing.T, endpoint string, s *sleeps) *client.Client {
	t.Helper()
	c, err := client.New(client.Config{Endpoint: endpoint, APIKey: key, Sleep: s.sleep, RequestsPerMinute: 1 << 20, MaxAttempts: 5})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func posts(calls []fakeapi.Call, path string) []fakeapi.Call {
	var out []fakeapi.Call
	for _, c := range calls {
		if c.Method == http.MethodPost && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

// A refusal that states nothing was applied is retried with a new key, so a
// stored refusal is never replayed back at the client.
func TestRetryAfterNothingAppliedUsesFreshKey(t *testing.T) {
	for _, code := range []string{"operation_in_progress", "volume_busy", "storage_busy"} {
		t.Run(code, func(t *testing.T) {
			f := fakeapi.New(key)
			defer f.Close()
			f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: "/v1/volumes", Status: 409, Code: code, Times: 2})
			c := newClient(t, f.URL, &sleeps{})
			id, err := c.CreateVolume(context.Background(), "data", 250)
			if err != nil || id == "" {
				t.Fatalf("CreateVolume = %q, %v", id, err)
			}
			got := posts(f.Calls(), "/v1/volumes")
			if len(got) != 3 {
				t.Fatalf("want 3 attempts, got %+v", got)
			}
			seen := map[string]bool{}
			for _, c := range got {
				if c.Key == "" || seen[c.Key] {
					t.Fatalf("want a distinct key per attempt, got %+v", got)
				}
				seen[c.Key] = true
			}
			if _, vols := f.Counts(); vols != 1 {
				t.Fatalf("want exactly one volume, got %d", vols)
			}
		})
	}
}

// An unknown outcome (5xx) or a still-running first attempt must reuse the
// key: only the same key can collect the result without a second create.
func TestRetryWithUnknownOutcomeReusesKey(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{{502, "bad_gateway"}, {409, "idempotency_in_progress"}} {
		t.Run(tc.code, func(t *testing.T) {
			f := fakeapi.New(key)
			defer f.Close()
			f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: "/v1/volumes", Status: tc.status, Code: tc.code, Times: 1})
			c := newClient(t, f.URL, &sleeps{})
			if _, err := c.CreateVolume(context.Background(), "data", 250); err != nil {
				t.Fatal(err)
			}
			got := posts(f.Calls(), "/v1/volumes")
			if len(got) != 2 || got[0].Key != got[1].Key {
				t.Fatalf("want two attempts with one key, got %+v", got)
			}
		})
	}
}

// After an unknown outcome, a later "nothing applied" refusal still keeps
// the key: that refusal speaks for the retry, not for the first attempt,
// which may have created the volume.
func TestUnknownOutcomeKeepsKeyThroughLaterRefusals(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: "/v1/volumes", Status: 502, Code: "bad_gateway", Times: 1})
	f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: "/v1/volumes", Status: 503, Code: "service_saturated", Times: 1})
	c := newClient(t, f.URL, &sleeps{})
	if _, err := c.CreateVolume(context.Background(), "data", 250); err != nil {
		t.Fatal(err)
	}
	got := posts(f.Calls(), "/v1/volumes")
	if len(got) != 3 || got[0].Key != got[1].Key || got[1].Key != got[2].Key {
		t.Fatalf("want three attempts with one key, got %+v", got)
	}
}

// Only a resource lookup's 404 means the resource is gone. An endpoint
// that already ends in /v1 reaches route_unknown, which must surface as an
// error instead of dropping live resources from state.
func TestNotFoundMeansTheResourceIsGone(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	c := newClient(t, f.URL, &sleeps{})
	if _, err := c.GetVM(context.Background(), "vm_missing"); !client.IsNotFound(err) {
		t.Fatalf("missing VM: want IsNotFound, got %v", err)
	}
	if _, err := c.GetVolume(context.Background(), "vol_missing"); !client.IsNotFound(err) {
		t.Fatalf("missing volume: want IsNotFound, got %v", err)
	}
	wrong := newClient(t, f.URL+"/v1", &sleeps{})
	if _, err := wrong.GetVM(context.Background(), "vm_missing"); err == nil || client.IsNotFound(err) {
		t.Fatalf("unknown route: want an error that is not IsNotFound, got %v", err)
	}
}

// A redirecting endpoint (http:// instead of https://, say) is an error, not
// a request replayed elsewhere, possibly as a GET that reads as success.
func TestRedirectsAreRefused(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	hops := 0
	r := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hops++
		http.Redirect(w, req, f.URL+req.URL.Path, http.StatusFound)
	}))
	defer r.Close()
	c, err := client.New(client.Config{Endpoint: r.URL, APIKey: key, Sleep: (&sleeps{}).sleep, RequestsPerMinute: 1 << 20, MaxAttempts: 5})
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.CreateVolume(context.Background(), "data", 250)
	if err == nil || !client.HasCode(err, "redirected") || hops != 1 {
		t.Fatalf("want one refused redirect, got id=%q err=%v hops=%d", id, err, hops)
	}
	if _, vols := f.Counts(); vols != 0 {
		t.Fatalf("the redirect target created %d volumes", vols)
	}
}

// A 2xx that does not describe the requested resource is an error, never a
// zero-valued record that would blank state and plan a replacement.
func TestBodiesWithoutTheRequestedIDAreRejected(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "empty object": "{}", "other id": `{"id":"vm_other"}`} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c := newClient(t, srv.URL, &sleeps{})
			if vm, err := c.GetVM(context.Background(), "vm_1"); err == nil {
				t.Fatalf("GetVM accepted %q as %+v", body, vm)
			}
			if v, err := c.GetVolume(context.Background(), "vol_1"); err == nil {
				t.Fatalf("GetVolume accepted %q as %+v", body, v)
			}
			if body != `{"id":"vm_other"}` {
				if id, err := c.CreateVolume(context.Background(), "data", 250); err == nil {
					t.Fatalf("CreateVolume accepted %q as id %q", body, id)
				}
			}
		})
	}
}

func TestRetryAfterHeaderIsHonoured(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	f.Inject(fakeapi.Fault{Method: "GET", PathPrefix: "/v1/images", Status: 429, Code: "rate_limited", RetryAfter: 7, Times: 1})
	s := &sleeps{}
	c := newClient(t, f.URL, s)
	if _, err := c.ListImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(s.got) != 1 || s.got[0] != 7*time.Second {
		t.Fatalf("want one 7s wait, got %v", s.got)
	}
}

// Retry-After may also be an HTTP date (RFC 9110); the wait runs until then.
func TestRetryAfterDateIsHonoured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", time.Now().Add(90*time.Second).UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	s := &sleeps{}
	c, err := client.New(client.Config{Endpoint: srv.URL, APIKey: key, Sleep: s.sleep, RequestsPerMinute: 1 << 20, MaxAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.ListImages(context.Background())
	if len(s.got) != 1 || s.got[0] < 80*time.Second || s.got[0] > 90*time.Second {
		t.Fatalf("want one wait of about 90s, got %v", s.got)
	}
}

func TestOtherRefusalsAreNotRetried(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	c := newClient(t, f.URL, &sleeps{})
	_, err := c.CreateVolume(context.Background(), "data", 100)
	if !client.HasCode(err, "volume_size_invalid") {
		t.Fatalf("want volume_size_invalid, got %v", err)
	}
	if n := len(posts(f.Calls(), "/v1/volumes")); n != 1 {
		t.Fatalf("want one attempt, got %d", n)
	}
	_, err = c.GetVM(context.Background(), "vm_missing")
	if !client.IsNotFound(err) || !client.HasCode(err, "vm_not_found") {
		t.Fatalf("want vm_not_found 404, got %v", err)
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: "/v1/volumes", Status: 503, Code: "service_saturated", Times: 100})
	c := newClient(t, f.URL, &sleeps{})
	_, err := c.CreateVolume(context.Background(), "data", 250)
	if !client.HasCode(err, "service_saturated") {
		t.Fatalf("want the last refusal wrapped, got %v", err)
	}
	if n := len(posts(f.Calls(), "/v1/volumes")); n != 5 {
		t.Fatalf("want 5 attempts, got %d", n)
	}
}

func TestHeaders(t *testing.T) {
	type seen struct{ auth, project, idem, ctype string }
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, seen{r.Header.Get("Authorization"), r.Header.Get("AGIdock-Project"), r.Header.Get("Idempotency-Key"), r.Header.Get("Content-Type")})
		_, _ = w.Write([]byte(`{"id":"vol_1","images":[]}`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{Endpoint: srv.URL + "/", APIKey: key, Project: "proj_1", RequestsPerMinute: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateVolume(context.Background(), "d", 250); err != nil {
		t.Fatal(err)
	}
	if got[0] != (seen{"Bearer " + key, "proj_1", "", ""}) {
		t.Fatalf("GET headers: %+v", got[0])
	}
	if got[1].auth != "Bearer "+key || got[1].project != "proj_1" || got[1].idem == "" || got[1].ctype != "application/json" {
		t.Fatalf("POST headers: %+v", got[1])
	}
}

// The bearer key never goes out over plain http, except to a local fake.
func TestEndpointMustBeHTTPS(t *testing.T) {
	for endpoint, ok := range map[string]bool{
		"https://api.agidock.cloud":  true,
		"http://127.0.0.1:8080":      true,
		"http://localhost:8080":      true,
		"http://[::1]:8080":          true,
		"http://api.agidock.cloud":   false,
		"http://10.0.0.5":            false,
		"api.agidock.cloud":          false,
		"ftp://api.agidock.cloud/v1": false,
	} {
		_, err := client.New(client.Config{Endpoint: endpoint, APIKey: key})
		if (err == nil) != ok {
			t.Errorf("New(endpoint %q) error = %v, want ok=%v", endpoint, err, ok)
		}
	}
}

// A 2xx that is not JSON (the endpoint is a website) fails at once instead of
// retrying for minutes.
func TestUndecodableBodyIsNotRetried(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>AGIdock</html>"))
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, &sleeps{})
	if _, err := c.ListImages(context.Background()); err == nil || hits != 1 {
		t.Fatalf("want one failed attempt, got err=%v after %d requests", err, hits)
	}
}

func TestRetentionDays(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	c := newClient(t, f.URL, &sleeps{})
	if d, err := c.RetentionDays(context.Background()); err != nil || d != 0 {
		t.Fatalf("RetentionDays = %d, %v; want 0", d, err)
	}
}

func TestNewRequiresKey(t *testing.T) {
	for _, k := range []string{"", "\n"} {
		if _, err := client.New(client.Config{APIKey: k}); err == nil {
			t.Fatalf("want an error for API key %q", k)
		}
	}
}

// Values read with file() end in a newline; they must still work.
func TestKeyAndProjectFromFileWork(t *testing.T) {
	var project string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project = r.Header.Get("AGIdock-Project")
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"days":0}`))
	}))
	defer srv.Close()
	c, err := client.New(client.Config{Endpoint: srv.URL, APIKey: key + "\n", Project: "prj_1\r\n", MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RetentionDays(context.Background()); err != nil {
		t.Fatalf("values with a trailing newline: %v", err)
	}
	if project != "prj_1" {
		t.Fatalf("AGIdock-Project = %q, want prj_1", project)
	}
}

// A line break inside a header value fails configuration instead of
// every request.
func TestLineBreakInsideHeaderValueIsRefused(t *testing.T) {
	for _, cfg := range []client.Config{{APIKey: "agd_a\nb"}, {APIKey: key, Project: "prj\n1"}} {
		if _, err := client.New(cfg); !errors.Is(err, client.ErrBadAPIKey) && !errors.Is(err, client.ErrBadProject) {
			t.Errorf("New with project %q: err = %v, want a line-break error", cfg.Project, err)
		}
	}
}

// A create whose response is lost on a reused connection may have been
// applied. The transport must not replay it behind the client's back: if
// the replay met a refusal, the client would retry with a new key and
// create a second resource.
func TestLostResponseOnReusedConnectionKeepsKey(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"days":0}`))
			return
		}
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		n := len(keys)
		mu.Unlock()
		switch n {
		case 1: // applied, but the connection drops before the response
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case 2:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"status":429,"code":"rate_limited"}`))
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"vol_1"}`))
		}
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, &sleeps{})
	// Open a keep-alive connection so the create goes out on a reused one.
	if _, err := c.RetentionDays(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateVolume(context.Background(), "data", 250); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, k := range keys {
		if k != keys[0] {
			t.Fatalf("a create whose outcome was unknown was retried under a new key: %q", keys)
		}
	}
}

// Refuse to assume deletion is permanent if the project did not return its
// retention policy. The live acceptance test relies on this check.
func TestUnknownRetentionFailsClosed(t *testing.T) {
	for _, body := range []string{"", "{}", `{"days":null}`, `{"days":"0"}`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			s := &sleeps{}
			if _, err := newClient(t, srv.URL, s).RetentionDays(t.Context()); err == nil {
				t.Fatalf("accepted an absent or malformed retention period: %q", body)
			}
			if len(s.got) != 0 {
				t.Errorf("malformed response triggered retries: %v", s.got)
			}
		})
	}
}

func TestCancelWhileRateLimitedPreventsWrite(t *testing.T) {
	f := fakeapi.New(key)
	defer f.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, err := client.New(client.Config{
		APIKey: key, Endpoint: f.URL, RequestsPerMinute: 1,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			if delay <= 0 {
				t.Fatalf("invalid throttle delay %v", delay)
			}
			cancel()
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListImages(ctx); err != nil { // drain the initial token
		t.Fatal(err)
	}
	if _, err := c.CreateVolume(ctx, "data", 250); !errors.Is(err, context.Canceled) {
		t.Fatalf("want a cancelled operation, got %v", err)
	}
	if got := posts(f.Calls(), "/v1/volumes"); len(got) != 0 {
		t.Fatalf("cancelled request reached the API: %+v", got)
	}
}
