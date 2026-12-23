package test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
	"github.com/agidock-cloud/terraform-provider-agidock/internal/fakeapi"
)

func TestLifecycleAgainstFake(t *testing.T) {
	f := fakeapi.New("agd_e2e")
	defer f.Close()
	tf := newTF(t, f.URL, "agd_e2e")
	k := knobs{ram: 1024, disk: 24, vol: 250, power: "running"}

	// Create: VM started, volume attached, no drift afterwards.
	tf.config(stack(k))
	tf.must("apply", "-auto-approve", "-input=false")
	vmID, volID := tf.output("vm_id"), tf.output("vol_id")
	vm, _ := f.VM(vmID)
	expect(t, vm["power"] == "running", "VM not started: %v", vm)
	code, out := tf.planExit()
	expect(t, code == 0, "want no drift after apply, got exit %d:\n%s", code, out)

	// A resize of a running VM is refused at plan time unless allowed.
	k.ram = 2048
	tf.config(stack(k))
	code, out = tf.planExit()
	expect(t, code == 1 && strings.Contains(out, "Resize needs the VM stopped"), "want the stop refusal, got %d:\n%s", code, out)

	// Allowed: resize RAM and root disk, grow the volume live.
	k.ram, k.disk, k.vol, k.allowStop = 4096, 32, 500, true
	tf.config(stack(k))
	tf.must("apply", "-auto-approve", "-input=false")
	vm, _ = f.VM(vmID)
	expect(t, vm["ram_mb"] == float64(4096) || vm["ram_mb"] == int64(4096), "ram not resized: %v", vm)
	expect(t, vm["power"] == "running", "VM not restarted after resize: %v", vm)
	expect(t, tf.output("cpu") == "2", "cpu output = %s", tf.output("cpu"))
	code, out = tf.planExit()
	expect(t, code == 0, "want no drift after resize, got %d:\n%s", code, out)

	// Shrinking the root disk is a plan error, never a replacement.
	k.disk = 24
	tf.config(stack(k))
	code, out = tf.planExit()
	expect(t, code == 1 && strings.Contains(out, "Root disk cannot shrink"), "want shrink refusal, got %d:\n%s", code, out)
	k.disk = 32
	k.vol = 250
	tf.config(stack(k))
	code, out = tf.planExit()
	expect(t, code == 1 && strings.Contains(out, "Volume cannot shrink"), "want volume shrink refusal, got %d:\n%s", code, out)
	k.vol = 500

	// A VM stopped outside Terraform shows up as drift and is started again.
	f.SetPower(vmID, "stopped")
	tf.config(stack(k))
	code, out = tf.planExit()
	expect(t, code == 2 && strings.Contains(out, `"stopped" -> "running"`), "want power drift, got %d:\n%s", code, out)
	tf.must("apply", "-auto-approve", "-input=false")
	vm, _ = f.VM(vmID)
	expect(t, vm["power"] == "running", "VM not restarted: %v", vm)

	// Deletion protection blocks destroy and replacement.
	k.protect = true
	tf.config(stack(k))
	tf.must("apply", "-auto-approve", "-input=false")
	code, out = tf.run("destroy", "-auto-approve", "-input=false")
	expect(t, code != 0 && strings.Contains(out, "Deletion protection is on"), "want protection refusal, got %d:\n%s", code, out)
	if _, ok := f.VM(vmID); !ok {
		t.Fatal("protected VM was deleted")
	}

	// Import adopts an existing VM without replacing it.
	k.protect = false
	tf.config(stack(k))
	tf.must("apply", "-auto-approve", "-input=false")
	tf.must("state", "rm", "agidock_vm.a", "agidock_volume_attachment.d")
	tf.must("import", "-input=false", "agidock_vm.a", vmID)
	tf.must("import", "-input=false", "agidock_volume_attachment.d", volID+"/"+vmID)
	// image and ssh_keys are not readable from the API, so the first plan
	// adopts them from configuration in place; it must not replace the VM.
	code, out = tf.planExit()
	expect(t, code == 2 && !strings.Contains(out, "must be replaced") && regexp.MustCompile(`0 to add, \d+ to change, 0 to destroy`).MatchString(out),
		"want an in-place adoption after import, got %d:\n%s", code, out)
	tf.must("apply", "-auto-approve", "-input=false")
	code, out = tf.planExit()
	expect(t, code == 0, "want no changes after adopting, got %d:\n%s", code, out)

	// Destroy detaches (stopping the VM), then deletes everything.
	tf.must("destroy", "-auto-approve", "-input=false")
	vms, vols := f.Counts()
	expect(t, vms == 0 && vols == 0, "left behind %d VMs, %d volumes", vms, vols)
}

// An immutable attribute whose value is unknown at plan time (it comes from
// a resource that changes in the same apply) must plan a replacement: an
// in-place update cannot become a replacement once apply learns the value.
func TestUnknownImmutableValuesPlanReplacement(t *testing.T) {
	f := fakeapi.New("agd_e2e")
	defer f.Close()
	tf := newTF(t, f.URL, "agd_e2e")
	cfg := func(n string) string {
		return fmt.Sprintf(`
resource "terraform_data" "n" { input = %q }

resource "agidock_vm" "u" {
  name     = terraform_data.n.output
  ram_mb   = 1024
  disk_gb  = 24
  image    = "ubuntu-lts"
  ssh_keys = [%q]
}

resource "agidock_volume" "u" {
  name    = terraform_data.n.output
  size_gb = 250
}
`, n, sshKey)
	}
	tf.config(cfg("first"))
	tf.must("apply", "-auto-approve", "-input=false")
	tf.config(cfg("second"))
	code, out := tf.planExit()
	expect(t, code == 2 && strings.Contains(out, "agidock_vm.u must be replaced") && strings.Contains(out, "agidock_volume.u must be replaced"),
		"want both resources replaced when their name is unknown at plan time, got %d:\n%s", code, out)
	tf.must("apply", "-auto-approve", "-input=false")
	tf.must("destroy", "-auto-approve", "-input=false")
	vms, vols := f.Counts()
	expect(t, vms == 0 && vols == 0, "left behind %d VMs, %d volumes", vms, vols)
}

// A tainted resource is replaced without the replace check in ModifyPlan
// ever seeing its prior state, so Delete must enforce deletion_protection.
func TestDeletionProtectionSurvivesTaint(t *testing.T) {
	f := fakeapi.New("agd_e2e")
	defer f.Close()
	tf := newTF(t, f.URL, "agd_e2e")
	cfg := func(protect bool) string {
		return fmt.Sprintf(`
resource "agidock_vm" "p" {
  name                = "protected"
  ram_mb              = 1024
  disk_gb             = 24
  image               = "ubuntu-lts"
  ssh_keys            = [%q]
  deletion_protection = %t
}

resource "agidock_volume" "p" {
  name                = "protected"
  size_gb             = 250
  deletion_protection = %t
}

output "vm_id"  { value = agidock_vm.p.id }
output "vol_id" { value = agidock_volume.p.id }
`, sshKey, protect, protect)
	}
	tf.config(cfg(true))
	tf.must("apply", "-auto-approve", "-input=false")
	vmID, volID := tf.output("vm_id"), tf.output("vol_id")
	tf.must("taint", "agidock_vm.p")
	tf.must("taint", "agidock_volume.p")
	code, out := tf.run("apply", "-auto-approve", "-input=false")
	expect(t, code != 0 && strings.Contains(out, "Deletion protection is on"), "want the tainted replacement refused, got %d:\n%s", code, out)
	_, vmLeft := f.VM(vmID)
	vms, vols := f.Counts()
	expect(t, vmLeft && vms == 1 && vols == 1, "protected resources were deleted or duplicated: vm %s present=%v, %d VMs, %d volumes (volume %s)", vmID, vmLeft, vms, vols, volID)
	// The documented way out: untaint, clear the flag in place, then delete.
	tf.must("untaint", "agidock_vm.p")
	tf.must("untaint", "agidock_volume.p")
	// Clearing the flag is a flag-only update: it must not act on the VM,
	// even while the hypervisor cannot report its power.
	f.SetPower(vmID, "unknown")
	before := len(f.Calls())
	tf.config(cfg(false))
	tf.must("apply", "-auto-approve", "-input=false")
	for _, c := range f.Calls()[before:] {
		expect(t, !(c.Method == "POST" && strings.HasPrefix(c.Path, "/v1/vms/"+vmID+"/actions")), "clearing deletion_protection sent %s %s", c.Method, c.Path)
	}
	f.SetPower(vmID, "running")
	tf.must("destroy", "-auto-approve", "-input=false")
	vms, vols = f.Counts()
	expect(t, vms == 0 && vols == 0, "left behind %d VMs, %d volumes", vms, vols)
}

// A VM or volume deleted outside Terraform in a project with retention is
// dropped from state with a warning that names its purge date, since it
// stays billed and can still be undeleted.
func TestRefreshWarnsAboutRetainedResources(t *testing.T) {
	f := fakeapi.New("agd_e2e")
	defer f.Close()
	c, err := client.New(client.Config{Endpoint: f.URL, APIKey: "agd_e2e"})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, f.URL+"/v1/retention", strings.NewReader(`{"days":7}`))
	req.Header.Set("Authorization", "Bearer agd_e2e")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("enable retention: %s", res.Status)
	}
	tf := newTF(t, f.URL, "agd_e2e")
	tf.config(fmt.Sprintf(`
resource "agidock_vm" "r" {
  name     = "retained"
  ram_mb   = 1024
  disk_gb  = 24
  image    = "ubuntu-lts"
  ssh_keys = [%q]
}

resource "agidock_volume" "r" {
  name    = "retained"
  size_gb = 250
}

output "vm_id"  { value = agidock_vm.r.id }
output "vol_id" { value = agidock_volume.r.id }
`, sshKey))
	tf.must("apply", "-auto-approve", "-input=false")
	vmID, volID := tf.output("vm_id"), tf.output("vol_id")
	ctx := context.Background()
	purgeAt := map[string]string{}
	for id, del := range map[string]func() (*client.DeleteResult, error){
		vmID:  func() (*client.DeleteResult, error) { return c.DeleteVM(ctx, vmID) },
		volID: func() (*client.DeleteResult, error) { return c.DeleteVolume(ctx, volID) },
	} {
		res, err := del()
		if err != nil || !res.Retained() || res.PurgeAt == "" {
			t.Fatalf("out-of-band delete: %+v %v", res, err)
		}
		purgeAt[id] = res.PurgeAt
	}
	code, out := tf.planExit()
	expect(t, code == 2, "want a plan that recreates both, got %d:\n%s", code, out)
	for id, at := range purgeAt {
		expect(t, regexp.MustCompile(`(?s)deleted outside Terraform and retained.*`+regexp.QuoteMeta(id)+` was deleted,\s+and\s+the\s+project's\s+retention\s+keeps\s+it\s+until\s+`+regexp.QuoteMeta(at)).MatchString(out),
			"want a retention warning naming %s and its purge date %s, got:\n%s", id, at, out)
	}
}

// A stop permission that is unknown at plan time defers the resize check to
// apply instead of refusing the plan, and the resolved value then governs.
func TestUnknownStopPermissionDefersResizeCheck(t *testing.T) {
	f := fakeapi.New("agd_e2e")
	defer f.Close()
	tf := newTF(t, f.URL, "agd_e2e")
	cfg := func(ram int, allow bool) string {
		return fmt.Sprintf(`
resource "terraform_data" "allow" { input = %t }

resource "agidock_vm" "s" {
  name                  = "stop-later"
  ram_mb                = %d
  disk_gb               = 24
  image                 = "ubuntu-lts"
  ssh_keys              = [%q]
  allow_stop_for_update = terraform_data.allow.output
}
`, allow, ram, sshKey)
	}
	tf.config(cfg(1024, false))
	tf.must("apply", "-auto-approve", "-input=false")
	tf.config(cfg(2048, true))
	code, out := tf.planExit()
	expect(t, code == 2, "want the resize planned while allow_stop_for_update is unknown, got %d:\n%s", code, out)
	tf.must("apply", "-auto-approve", "-input=false")
	code, out = tf.planExit()
	expect(t, code == 0, "want no drift after the resize, got %d:\n%s", code, out)
	tf.must("destroy", "-auto-approve", "-input=false")
}
