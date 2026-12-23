package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// VM mirrors GET /v1/vms/{id}. Power is read live: running, stopped or
// unknown (hypervisor unreachable). Status is the record on AGIdock's side:
// creating, active, retained or deleting.
type VM struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	CPU         int64  `json:"cpu"`
	RAMMB       int64  `json:"ram_mb"`
	DiskGB      int64  `json:"disk_gb"`
	Image       string `json:"image"`
	Status      string `json:"status"`
	Power       string `json:"power"`
	StateDetail string `json:"state_detail"`
	IP          string `json:"ip"`
	Health      string `json:"health"`
	Rescue      bool   `json:"rescue"`
	PurgeAt     string `json:"purge_at"`
	CreatedAt   string `json:"created_at"`
}

// Gone reports whether a VM no longer exists for Terraform's purposes. A
// retained VM is a deleted one kept for undelete; it stays billed and is
// reachable only through the undelete action.
func (v *VM) Gone() bool { return v.Status == "retained" || v.Status == "deleting" }

// CreateVMRequest is the body of POST /v1/vms. CPU is derived from RAM and
// is never sent.
type CreateVMRequest struct {
	Name    string   `json:"name"`
	RAMMB   int64    `json:"ram_mb"`
	DiskGB  int64    `json:"disk_gb"`
	Image   string   `json:"image"`
	SSHKeys []string `json:"ssh_keys"`
}

// VMAction is the body of POST /v1/vms/{id}/actions.
type VMAction struct {
	Type   string `json:"type"`
	RAMMB  int64  `json:"ram_mb,omitempty"`
	DiskGB int64  `json:"disk_gb,omitempty"`
	Force  bool   `json:"force,omitempty"`
}

// DeleteResult is the body of a VM or volume DELETE. State (volumes) or
// Status (VMs) is "retained" when the project's retention kept it.
type DeleteResult struct {
	Status  string `json:"status"`
	State   string `json:"state"`
	PurgeAt string `json:"purge_at"`
	Detail  string `json:"detail"`
}

// Retained reports whether the delete kept the resource for undelete.
func (d *DeleteResult) Retained() bool { return d.Status == "retained" || d.State == "retained" }

// Volume mirrors GET /v1/volumes/{id}. State is attached, detached or
// retained.
type Volume struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	SizeGB      int64   `json:"size_gb"`
	VMID        *string `json:"vm_id"`
	State       string  `json:"state"`
	StateDetail string  `json:"state_detail"`
	PurgeAt     string  `json:"purge_at"`
	CreatedAt   string  `json:"created_at"`
}

// AttachedTo returns the VM id, or "" when detached.
func (v *Volume) AttachedTo() string {
	if v.VMID == nil {
		return ""
	}
	return *v.VMID
}

// Gone reports whether a volume no longer exists for Terraform's purposes.
func (v *Volume) Gone() bool { return v.State == "retained" }

// VolumeAction is the body of POST /v1/volumes/{id}/actions.
type VolumeAction struct {
	Type   string `json:"type"`
	VMID   string `json:"vm_id,omitempty"`
	SizeGB int64  `json:"size_gb,omitempty"`
}

// Image is one entry of GET /v1/images.
type Image struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	ReleasedAt string `json:"released_at"`
}

func esc(id string) string { return url.PathEscape(id) }

// ListImages returns the stock image catalog.
func (c *Client) ListImages(ctx context.Context) ([]Image, error) {
	var out struct {
		Images []Image `json:"images"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/images", nil, &out)
	return out.Images, err
}

// GetVM reads one VM; a missing one is a 404 Problem (see IsNotFound).
func (c *Client) GetVM(ctx context.Context, id string) (*VM, error) {
	var vm VM
	if err := c.do(ctx, http.MethodGet, "/v1/vms/"+esc(id), nil, &vm); err != nil {
		return nil, err
	}
	if vm.ID != id {
		return nil, unexpectedBody("GET /v1/vms/"+id, vm.ID)
	}
	return &vm, nil
}

// CreateVM builds a VM and returns its id. The API leaves it stopped.
// The create response carries fewer fields than GET, so callers read the
// VM back.
func (c *Client) CreateVM(ctx context.Context, req CreateVMRequest) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/vms", req, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", unexpectedBody("POST /v1/vms", "")
	}
	return out.ID, nil
}

// VMAction runs one action and waits for it. Action responses omit or blank
// fields (power is "" after a resize), so callers read the VM back.
func (c *Client) VMAction(ctx context.Context, id string, a VMAction) error {
	return c.do(ctx, http.MethodPost, "/v1/vms/"+esc(id)+"/actions", a, nil)
}

// DeleteVM destroys a VM, or retains it when the project's retention is on.
func (c *Client) DeleteVM(ctx context.Context, id string) (*DeleteResult, error) {
	var out DeleteResult
	if err := c.do(ctx, http.MethodDelete, "/v1/vms/"+esc(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetVolume reads one volume.
func (c *Client) GetVolume(ctx context.Context, id string) (*Volume, error) {
	var v Volume
	if err := c.do(ctx, http.MethodGet, "/v1/volumes/"+esc(id), nil, &v); err != nil {
		return nil, err
	}
	if v.ID != id {
		return nil, unexpectedBody("GET /v1/volumes/"+id, v.ID)
	}
	return &v, nil
}

// CreateVolume creates a detached volume and returns its id.
func (c *Client) CreateVolume(ctx context.Context, name string, sizeGB int64) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	in := map[string]any{"name": name, "size_gb": sizeGB}
	if err := c.do(ctx, http.MethodPost, "/v1/volumes", in, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", unexpectedBody("POST /v1/volumes", "")
	}
	return out.ID, nil
}

// VolumeAction runs attach, detach, resize or undelete. As with VM actions,
// the response is not authoritative (a resize answers vm_id ""); read back.
func (c *Client) VolumeAction(ctx context.Context, id string, a VolumeAction) error {
	return c.do(ctx, http.MethodPost, "/v1/volumes/"+esc(id)+"/actions", a, nil)
}

// DeleteVolume destroys a detached volume, or retains it.
func (c *Client) DeleteVolume(ctx context.Context, id string) (*DeleteResult, error) {
	var out DeleteResult
	if err := c.do(ctx, http.MethodDelete, "/v1/volumes/"+esc(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// unexpectedBody reports a 2xx whose body does not describe the resource
// asked for (empty, {} or another id). Treating it as a record would write
// blank fields into state and plan a replacement of a healthy resource.
func unexpectedBody(call, gotID string) error {
	return fmt.Errorf("agidock: %s returned a body without the expected id (got %q); not trusting it", call, gotID)
}

// RetentionDays reads how long the project keeps deleted VMs and volumes
// (GET /v1/retention); 0 means a delete destroys at once.
func (c *Client) RetentionDays(ctx context.Context) (int, error) {
	var out struct {
		Days *int `json:"days"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/retention", nil, &out); err != nil {
		return 0, err
	}
	if out.Days == nil {
		return 0, unexpectedBody("GET /v1/retention", "")
	}
	return *out.Days, nil
}
