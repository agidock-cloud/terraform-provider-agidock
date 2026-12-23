package test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/fakeapi"
)

// Validation must reject invalid input before sending anything to AGIdock.
func TestInvalidResourceArguments(t *testing.T) {
	f := fakeapi.New("agd_test")
	defer f.Close()
	tf := newTF(t, f.URL, f.APIKey)
	tf.config(`
resource "agidock_vm" "invalid" {
  name        = "bad"
  ram_mb      = 1536
  disk_gb     = 30
  image       = "ubuntu-lts"
  ssh_keys    = []
  power_state = "sleep"
}

resource "agidock_volume" "invalid" {
  name    = "bad"
  size_gb = 300
}
`)
	code, out := tf.run("validate", "-json")
	var result struct {
		Valid       bool
		Diagnostics []struct {
			Severity string
			Snippet  struct{ Code string }
		}
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Valid || code != 1 {
		t.Fatalf("expected a failed validation, got exit %d: %s", code, out)
	}
	bad := map[string]bool{}
	for _, d := range result.Diagnostics {
		if d.Severity == "error" {
			field, _, ok := strings.Cut(d.Snippet.Code, "=")
			if ok {
				bad[strings.TrimSpace(field)] = true
			}
		}
	}
	for _, field := range []string{"ram_mb", "disk_gb", "ssh_keys", "power_state", "size_gb"} {
		if !bad[field] {
			t.Errorf("missing validation diagnostic for %s: %s", field, out)
		}
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("validation reached the API: %+v", calls)
	}
}

func TestConfiguredProviderAndImageLookup(t *testing.T) {
	f := fakeapi.New("agd_from_config")
	defer f.Close()
	// Both environment values would fail if preferred to the explicit options.
	tf := newTF(t, f.URL+"/v1", "agd_from_environment")
	config := func(id string) string {
		return fmt.Sprintf(`
provider "agidock" {
  api_key  = %q
  endpoint = %q
}

data "agidock_image" "pinned" {
  id = %q
}

output "alias" { value = data.agidock_image.pinned.name }
output "version" { value = data.agidock_image.pinned.version }
`, f.APIKey, f.URL, id)
	}
	tf.config(config(fakeapi.Image.ID))
	tf.must("apply", "-auto-approve", "-input=false")
	if got := tf.output("alias"); got != fakeapi.Image.Name {
		t.Errorf("lookup by id returned alias %q", got)
	}
	if got := tf.output("version"); got != fakeapi.Image.Version {
		t.Errorf("lookup by id returned version %q", got)
	}
	tf.config(config("img_missing"))
	if code, out := tf.planExit(); code != 1 || !strings.Contains(out, "Image not found") {
		t.Fatalf("missing image must not fall back to the default: %s", out)
	}
}

func TestVolumeRecoveryPreservesIdentity(t *testing.T) {
	f := fakeapi.New("agd_test")
	defer f.Close()
	tf := newTF(t, f.URL, f.APIKey)
	config := func(gb int) string {
		return fmt.Sprintf(`
resource "agidock_volume" "data" {
  name    = "data"
  size_gb = %d
}
output "volume_id" { value = agidock_volume.data.id }
output "size" { value = agidock_volume.data.size_gb }
`, gb)
	}
	tf.config(config(250))
	tf.must("apply", "-auto-approve", "-input=false")
	id := tf.output("volume_id")
	path := "/v1/volumes/" + id
	// A route error must not turn a healthy volume into a planned replacement.
	f.Inject(fakeapi.Fault{Method: "GET", PathPrefix: path, Status: 404, Code: "route_unknown", Times: 1})
	if code, out := tf.planExit(); code != 1 || !strings.Contains(out, "route_unknown") {
		t.Fatalf("expected a refresh error: %s", out)
	}
	tf.config(config(500))
	f.Inject(fakeapi.Fault{Method: "POST", PathPrefix: path + "/actions", Status: 422, Code: "resize_refused", Times: 1})
	if code, out := tf.run("apply", "-auto-approve", "-input=false"); code != 1 || !strings.Contains(out, "resize_refused") {
		t.Fatalf("expected a resize error: %s", out)
	}
	// Terraform may already have evaluated root outputs from the plan.
	// Read the resource's persisted state to check the provider response.
	var state struct {
		Values struct {
			Root struct {
				Resources []struct {
					Address string
					Values  struct {
						ID   string
						Size int `json:"size_gb"`
					}
				}
			} `json:"root_module"`
		}
	}
	if err := json.Unmarshal([]byte(tf.must("show", "-json")), &state); err != nil {
		t.Fatal(err)
	}
	resources := state.Values.Root.Resources
	if len(resources) != 1 || resources[0].Address != "agidock_volume.data" || resources[0].Values.ID != id || resources[0].Values.Size != 250 {
		t.Fatalf("failed resize corrupted resource state: %+v", resources)
	}
	tf.must("apply", "-auto-approve", "-input=false")
	if got := tf.output("volume_id"); got != id {
		t.Fatalf("retry replaced %s with %s", id, got)
	}
	if got := tf.output("size"); got != "500" {
		t.Fatalf("retried resize recorded size %s", got)
	}
	tf.must("destroy", "-auto-approve", "-input=false")
	if _, count := f.Counts(); count != 0 {
		t.Fatalf("retry leaked %d volumes", count)
	}
}

// A VM can already be billable when its initial start fails. Destroy must
// still find that VM through state, without relying on a name lookup.
func TestFailedFirstStartStillAllowsDestroy(t *testing.T) {
	f := fakeapi.New("agd_test")
	defer f.Close()
	tf := newTF(t, f.URL, f.APIKey)
	tf.config(fmt.Sprintf(`
resource "agidock_vm" "broken" {
  name     = "broken"
  ram_mb   = 1024
  disk_gb  = 24
  image    = "ubuntu-lts"
  ssh_keys = [%q]
}
`, sshKey))
	f.Inject(fakeapi.Fault{
		Method: "POST", PathPrefix: "/v1/vms/", Status: 422, Code: "start_failed", Times: 1,
	})
	if code, out := tf.run("apply", "-auto-approve", "-input=false"); code != 1 || !strings.Contains(out, "start_failed") {
		t.Fatalf("expected an initial start failure: %s", out)
	}
	if n, _ := f.Counts(); n != 1 {
		t.Fatalf("expected one VM before cleanup, got %d", n)
	}
	tf.must("destroy", "-auto-approve", "-input=false")
	if n, _ := f.Counts(); n != 0 {
		t.Fatalf("lost track of %d VMs after failed start", n)
	}
}

func TestMissingCredentialsFailBeforeRead(t *testing.T) {
	f := fakeapi.New("agd_test")
	defer f.Close()
	tf := newTF(t, f.URL, "")
	tf.config(`data "agidock_image" "ubuntu" {}`)
	if code, out := tf.planExit(); code != 1 || !strings.Contains(out, "AGIDOCK_API_KEY") {
		t.Fatalf("expected an actionable missing key diagnostic, got %s", out)
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Fatalf("unexpected requests without credentials: %+v", calls)
	}
}
