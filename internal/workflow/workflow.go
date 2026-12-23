// Package workflow sequences the AGIdock calls that one Terraform change
// needs. The API refuses a resize, a detach or a rescue switch on a running
// VM (409 vm_not_stopped) rather than stopping it, so whether to take a
// machine down is a decision this package makes explicitly: only when the
// caller allows it, and always restoring the power state afterwards.
package workflow

import (
	"context"
	"fmt"
	"time"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
)

// restartTimeout bounds the restart after a failed or cancelled operation.
const restartTimeout = 5 * time.Minute

// Power states the provider manages.
const (
	Running = "running"
	Stopped = "stopped"
)

// NeedsStopError is returned when a change requires a stopped VM, the VM is
// running, and the caller did not allow stopping it.
type NeedsStopError struct {
	VMID string
	What string
	Hint string
}

func (e *NeedsStopError) Error() string {
	return fmt.Sprintf("%s needs VM %s stopped, and it is running. %s", e.What, e.VMID, e.Hint)
}

// EnsurePower starts or stops a VM until its live power matches want.
// Start and stop are idempotent on the API side.
func EnsurePower(ctx context.Context, c *client.Client, id, want string) error {
	vm, err := c.GetVM(ctx, id)
	if err != nil {
		return err
	}
	return ensurePower(ctx, c, vm, want)
}

func ensurePower(ctx context.Context, c *client.Client, vm *client.VM, want string) error {
	switch want {
	case Running:
		if vm.Power != Running {
			return c.VMAction(ctx, vm.ID, client.VMAction{Type: "start"})
		}
	case Stopped:
		if vm.Power != Stopped {
			return c.VMAction(ctx, vm.ID, client.VMAction{Type: "stop"})
		}
	default:
		return fmt.Errorf("unknown power state %q", want)
	}
	return nil
}

// WhileStopped runs fn with the VM stopped. When the VM is running and
// allowStop is false it returns a NeedsStopError without touching the VM.
// Otherwise it stops the VM, runs fn, and then brings power to after: pass
// "" to restore whatever the VM was doing before.
//
// The caller must hold c.LockVM(id).
func WhileStopped(ctx context.Context, c *client.Client, id string, allowStop bool, what, hint, after string, fn func() error) error {
	vm, err := c.GetVM(ctx, id)
	if err != nil {
		return err
	}
	before := vm.Power
	if before != Running && before != Stopped {
		// Stopping a VM whose power we cannot read would leave nothing to
		// restore afterwards; fail and let the next apply retry.
		return fmt.Errorf("VM %s power is %q, not running or stopped; cannot tell what to restore after %s", id, before, what)
	}
	// Power is restored even when ctx was cancelled or timed out after the
	// stop or fn's work landed: the start gets a context of its own, because
	// a retried apply may find nothing left to do and never reach it again.
	start := func() error {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout)
		defer cancel()
		return c.VMAction(rctx, id, client.VMAction{Type: "start"})
	}
	if before != Stopped {
		if !allowStop {
			return &NeedsStopError{VMID: id, What: what, Hint: hint}
		}
		if err := c.VMAction(ctx, id, client.VMAction{Type: "stop"}); err != nil {
			// The stop may have landed before the error (a cancellation
			// after AGIdock accepted it); starting a running VM is harmless.
			_ = start()
			return fmt.Errorf("stopping VM %s for %s: %w", id, what, err)
		}
	}
	if err := fn(); err != nil {
		if before == Running {
			// The VM is stopped for certain here. A failed restart is
			// reported too: the VM may live in another configuration, where
			// no plan would show it powered off.
			if serr := start(); serr != nil {
				return fmt.Errorf("%w (and restarting VM %s failed: %v; it is still stopped)", err, id, serr)
			}
		}
		return err
	}
	if after == "" {
		after = before
	}
	if after == Running {
		if err := start(); err != nil {
			return fmt.Errorf("starting VM %s after %s: %w", id, what, err)
		}
	}
	return nil
}

// Resize changes RAM and/or grows the root disk (zero leaves a value as is),
// then leaves the VM in power state after.
func Resize(ctx context.Context, c *client.Client, id string, ramMB, diskGB int64, allowStop bool, after string) error {
	unlock := c.LockVM(id)
	defer unlock()
	return WhileStopped(ctx, c, id, allowStop, "resizing",
		`Set allow_stop_for_update = true to let Terraform stop and restart it, or power_state = "stopped".`,
		after, func() error {
			return c.VMAction(ctx, id, client.VMAction{Type: "resize", RAMMB: ramMB, DiskGB: diskGB})
		})
}

// Attach attaches a detached volume to a VM. A running VM takes it live.
// A lost response is retried with the same Idempotency-Key inside the client.
// A volume already on this VM is refused rather than adopted: the existing
// link may belong to another resource instance (a create_before_destroy
// replacement whose old instance would then detach it), so the operator
// imports it instead.
func Attach(ctx context.Context, c *client.Client, volumeID, vmID string) error {
	unlock := c.LockVM(vmID)
	defer unlock()
	err := c.VolumeAction(ctx, volumeID, client.VolumeAction{Type: "attach", VMID: vmID})
	if err == nil || !client.HasCode(err, "not_detached") {
		return err
	}
	vol, gerr := c.GetVolume(ctx, volumeID)
	if gerr == nil && vol.AttachedTo() == vmID {
		return fmt.Errorf("volume %s is already attached to %s; if Terraform should manage that link, run terraform import on %s/%s: %w", volumeID, vmID, volumeID, vmID, err)
	}
	if gerr == nil && vol.AttachedTo() != "" {
		return fmt.Errorf("volume %s is attached to %s, not %s; detach it there first: %w", volumeID, vol.AttachedTo(), vmID, err)
	}
	return err
}

// Detach detaches a volume from its VM, stopping the VM around it when
// allowStop is set and restoring its power afterwards. A volume that is
// already detached, or gone, is not an error.
func Detach(ctx context.Context, c *client.Client, volumeID, vmID string, allowStop bool) error {
	unlock := c.LockVM(vmID)
	defer unlock()
	vol, err := c.GetVolume(ctx, volumeID)
	if client.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if vol.AttachedTo() != vmID {
		return nil
	}
	_, err = c.GetVM(ctx, vmID)
	if client.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return WhileStopped(ctx, c, vmID, allowStop, "detaching volume "+volumeID,
		"Unmount it in the guest and apply stop_vm_to_detach = true in place first, so Terraform may stop and restart the VM, or stop it yourself.",
		"", func() error {
			return c.VolumeAction(ctx, volumeID, client.VolumeAction{Type: "detach"})
		})
}
