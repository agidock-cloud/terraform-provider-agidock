package workflow_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
	"github.com/agidock-cloud/terraform-provider-agidock/internal/fakeapi"
	"github.com/agidock-cloud/terraform-provider-agidock/internal/workflow"
)

const sshKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test"

func setup(t *testing.T) (*fakeapi.Server, *client.Client, context.Context) {
	t.Helper()
	f := fakeapi.New("agd_test")
	t.Cleanup(f.Close)
	c, err := client.New(client.Config{Endpoint: f.URL, APIKey: "agd_test", RequestsPerMinute: 1 << 20,
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return f, c, context.Background()
}

func runningVM(t *testing.T, c *client.Client, ctx context.Context) string {
	t.Helper()
	id, err := c.CreateVM(ctx, client.CreateVMRequest{Name: "w", RAMMB: 1024, DiskGB: 24, Image: "ubuntu-lts", SSHKeys: []string{sshKey}})
	if err != nil {
		t.Fatal(err)
	}
	if err := workflow.EnsurePower(ctx, c, id, workflow.Running); err != nil {
		t.Fatal(err)
	}
	return id
}

func vm(t *testing.T, c *client.Client, ctx context.Context, id string) *client.VM {
	t.Helper()
	v, err := c.GetVM(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestResizeRefusesToStopWithoutPermission(t *testing.T) {
	f, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	before := len(f.Calls())
	err := workflow.Resize(ctx, c, id, 2048, 0, false, workflow.Running)
	var ns *workflow.NeedsStopError
	if !errors.As(err, &ns) {
		t.Fatalf("want NeedsStopError, got %v", err)
	}
	for _, call := range f.Calls()[before:] {
		if call.Method != "GET" {
			t.Fatalf("the VM must not be touched, saw %+v", call)
		}
	}
	if v := vm(t, c, ctx, id); v.Power != "running" || v.RAMMB != 1024 {
		t.Fatalf("VM changed: %+v", v)
	}
}

func TestResizeStopsAndRestoresPower(t *testing.T) {
	_, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	if err := workflow.Resize(ctx, c, id, 4096, 32, true, workflow.Running); err != nil {
		t.Fatal(err)
	}
	if v := vm(t, c, ctx, id); v.Power != "running" || v.RAMMB != 4096 || v.DiskGB != 32 || v.CPU != 2 {
		t.Fatalf("got %+v", v)
	}
	// A plan that wants the VM stopped leaves it stopped.
	if err := workflow.Resize(ctx, c, id, 8192, 0, true, workflow.Stopped); err != nil {
		t.Fatal(err)
	}
	if v := vm(t, c, ctx, id); v.Power != "stopped" || v.RAMMB != 8192 {
		t.Fatalf("got %+v", v)
	}
}

func TestFailedResizeRestartsTheVM(t *testing.T) {
	_, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	err := workflow.Resize(ctx, c, id, 0, 16, true, workflow.Running)
	if !client.HasCode(err, "disk_invalid") {
		t.Fatalf("want disk_invalid, got %v", err)
	}
	if v := vm(t, c, ctx, id); v.Power != "running" {
		t.Fatalf("want the VM running again after a failed resize, got %+v", v)
	}
}

// An existing link is never adopted by a fresh Create: it may belong to
// another resource instance, so the error points at terraform import.
func TestAttachRefusesAnExistingLink(t *testing.T) {
	_, c, ctx := setup(t)
	a := runningVM(t, c, ctx)
	b := runningVM(t, c, ctx)
	vol, err := c.CreateVolume(ctx, "d", 250)
	if err != nil {
		t.Fatal(err)
	}
	if err := workflow.Attach(ctx, c, vol, a); err != nil {
		t.Fatal(err)
	}
	if err := workflow.Attach(ctx, c, vol, a); !client.HasCode(err, "not_detached") || !strings.Contains(err.Error(), "terraform import") {
		t.Fatalf("re-attaching to the same VM must fail and point at import, got %v", err)
	}
	if err := workflow.Attach(ctx, c, vol, b); !client.HasCode(err, "not_detached") {
		t.Fatalf("attaching to another VM must fail with not_detached, got %v", err)
	}
}

func TestDetach(t *testing.T) {
	_, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	vol, _ := c.CreateVolume(ctx, "d", 250)
	if err := workflow.Attach(ctx, c, vol, id); err != nil {
		t.Fatal(err)
	}
	var ns *workflow.NeedsStopError
	if err := workflow.Detach(ctx, c, vol, id, false); !errors.As(err, &ns) {
		t.Fatalf("want NeedsStopError, got %v", err)
	}
	if err := workflow.Detach(ctx, c, vol, id, true); err != nil {
		t.Fatal(err)
	}
	v, _ := c.GetVolume(ctx, vol)
	if v.AttachedTo() != "" {
		t.Fatalf("still attached: %+v", v)
	}
	if got := vm(t, c, ctx, id); got.Power != "running" {
		t.Fatalf("want the VM restarted after detaching, got %+v", got)
	}
	if err := workflow.Detach(ctx, c, vol, id, false); err != nil {
		t.Fatalf("detaching a detached volume should be a no-op, got %v", err)
	}
}

// Cancelling the operation after the VM was stopped must not leave it
// stopped: the restart runs on a context of its own.
// A cancellation that lands during fn still restores power, whether fn
// failed or its work completed: a retried apply may find nothing left to do.
func TestCancelledOperationStillRestartsTheVM(t *testing.T) {
	for name, fnErr := range map[string]bool{"fn fails": true, "fn succeeds": false} {
		t.Run(name, func(t *testing.T) {
			_, c, _ := setup(t)
			id := runningVM(t, c, context.Background())
			ctx, cancel := context.WithCancel(context.Background())
			err := workflow.WhileStopped(ctx, c, id, true, "testing", "", "", func() error {
				cancel()
				if fnErr {
					return ctx.Err()
				}
				return nil
			})
			if fnErr && !errors.Is(err, context.Canceled) {
				t.Fatalf("want the cancellation back, got %v", err)
			}
			if !fnErr && err != nil {
				t.Fatalf("want success, got %v", err)
			}
			if v := vm(t, c, context.Background(), id); v.Power != "running" {
				t.Fatalf("want the VM restarted after a cancelled operation, got %+v", v)
			}
		})
	}
}

// cancelAfterStop lets a stop request reach the API, then cancels ctx and
// reports a transport error, as when the caller gives up while the
// acknowledgement is in flight.
type cancelAfterStop struct {
	next   http.RoundTripper
	cancel context.CancelFunc
}

func (t cancelAfterStop) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	resp, err := t.next.RoundTrip(r)
	if err == nil && bytes.Contains(body, []byte(`"type":"stop"`)) {
		resp.Body.Close()
		t.cancel()
		return nil, context.Canceled
	}
	return resp, err
}

// A stop whose acknowledgement is lost to a cancellation may still have
// stopped the VM, so power is restored before the error comes back.
func TestUncertainStopRestoresPower(t *testing.T) {
	f, base, _ := setup(t)
	id := runningVM(t, base, context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := client.New(client.Config{Endpoint: f.URL, APIKey: "agd_test", RequestsPerMinute: 1 << 20,
		HTTPClient: &http.Client{Transport: cancelAfterStop{http.DefaultTransport, cancel}},
		Sleep:      func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	err = workflow.WhileStopped(ctx, c, id, true, "testing", "", "", func() error {
		ran = true
		return nil
	})
	if err == nil || ran {
		t.Fatalf("want the stop error before fn, got err=%v ran=%v", err, ran)
	}
	if v := vm(t, base, context.Background(), id); v.Power != "running" {
		t.Fatalf("want the VM running again after an uncertain stop, got %+v", v)
	}
}

// When the operation fails and the restart fails too, both are reported, and
// the original error still matches.
func TestFailedRestartIsReported(t *testing.T) {
	f, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	boom := errors.New("operation failed")
	err := workflow.WhileStopped(ctx, c, id, true, "testing", "", "", func() error {
		f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: "/v1/vms/" + id + "/actions", Status: 422, Code: "invalid_request", Times: 1})
		return boom
	})
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "still stopped") {
		t.Fatalf("want the operation error plus the failed restart, got %v", err)
	}
}

// With power unreadable there is nothing to restore afterwards, so the VM
// is left alone.
func TestUnknownPowerIsNotStopped(t *testing.T) {
	f, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	f.SetPower(id, "unknown")
	seen := len(f.Calls())
	ran := false
	err := workflow.WhileStopped(ctx, c, id, true, "testing", "", "", func() error {
		ran = true
		return nil
	})
	if err == nil || ran {
		t.Fatalf("want a refusal before fn, got err=%v ran=%v", err, ran)
	}
	for _, call := range f.Calls()[seen:] {
		if call.Method == "POST" {
			t.Fatalf("want no power action, got %+v", call)
		}
	}
}

// A stale attachment in Terraform state must never disconnect a volume that
// has since moved to a different VM, even with stop permission.
func TestDetachAfterReassignment(t *testing.T) {
	f, c, ctx := setup(t)
	oldVM, newVM := runningVM(t, c, ctx), runningVM(t, c, ctx)
	vol, err := c.CreateVolume(ctx, "moved", 250)
	if err != nil {
		t.Fatal(err)
	}
	if err := workflow.Attach(ctx, c, vol, newVM); err != nil {
		t.Fatal(err)
	}
	before := len(f.Calls())
	if err := workflow.Detach(ctx, c, vol, oldVM, true); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.Calls()[before:] {
		if call.Method != http.MethodGet {
			t.Fatalf("unexpected mutation while discarding stale attachment: %+v", call)
		}
	}
	v, err := c.GetVolume(ctx, vol)
	if err != nil || v.AttachedTo() != newVM {
		t.Fatalf("new attachment changed: %+v, %v", v, err)
	}
}

func TestSnapshotRefusalRestoresPowerAndAttachment(t *testing.T) {
	f, c, ctx := setup(t)
	id := runningVM(t, c, ctx)
	vol, err := c.CreateVolume(ctx, "pinned", 250)
	if err != nil {
		t.Fatal(err)
	}
	if err := workflow.Attach(ctx, c, vol, id); err != nil {
		t.Fatal(err)
	}
	f.Inject(fakeapi.Fault{
		Method: http.MethodPost, PathPrefix: "/v1/volumes/" + vol + "/actions",
		Status: http.StatusConflict, Code: "volume_in_snapshots", Times: 1,
	})
	if err := workflow.Detach(ctx, c, vol, id, true); !client.HasCode(err, "volume_in_snapshots") {
		t.Fatalf("expected the snapshot conflict, got %v", err)
	}
	v, err := c.GetVolume(ctx, vol)
	if err != nil || v.AttachedTo() != id {
		t.Fatalf("attachment changed after failed detach: %+v, %v", v, err)
	}
	if got := vm(t, c, ctx, id).Power; got != workflow.Running {
		t.Errorf("expected restart after failed detach, got %s", got)
	}
}
