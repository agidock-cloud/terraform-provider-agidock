package test

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/fakeapi"
)

// Exercise the public example exactly as distributed, including init and a
// second init using its lock file. A dev override would skip package selection.
func TestInstallAndRunExample(t *testing.T) {
	f := fakeapi.New("agd_example")
	defer f.Close()
	tf := newTF(t, f.URL, f.APIKey)
	example := "../examples/vm/main.tf"
	if rl := os.Getenv("AGIDOCK_EXAMPLE"); rl != "" {
		example = filepath.Join(os.Getenv("TEST_SRCDIR"), rl)
	}
	content, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tf.dir, "main.tf"), string(content))
	tf.env = append(tf.env, "TF_VAR_ssh_public_key="+sshKey)
	tf.must("fmt", "-check")
	tf.must("init", "-backend=false", "-input=false")
	tf.must("init", "-backend=false", "-input=false", "-lockfile=readonly")
	tf.must("validate")

	var result struct {
		Providers map[string]struct {
			Provider struct {
				Block struct {
					Attributes map[string]struct{ Sensitive bool }
				}
			}
			Resources   map[string]json.RawMessage `json:"resource_schemas"`
			DataSources map[string]json.RawMessage `json:"data_source_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal([]byte(tf.must("providers", "schema", "-json")), &result); err != nil {
		t.Fatal(err)
	}
	p, ok := result.Providers[source]
	if !ok || !p.Provider.Block.Attributes["api_key"].Sensitive {
		t.Fatalf("missing %s provider or sensitive api_key", source)
	}
	for _, name := range []string{"agidock_vm", "agidock_volume", "agidock_volume_attachment"} {
		if _, ok := p.Resources[name]; !ok {
			t.Errorf("missing resource %s", name)
		}
	}
	if _, ok := p.DataSources["agidock_image"]; !ok {
		t.Error("missing agidock_image data source")
	}

	tf.must("apply", "-input=false", "-auto-approve")
	if ip := tf.output("ip"); net.ParseIP(ip).To4() == nil {
		t.Fatalf("example produced invalid IPv4 address %q", ip)
	}
	if code, out := tf.planExit(); code != 0 {
		t.Fatalf("example did not converge: %s", out)
	}
	tf.must("destroy", "-input=false", "-auto-approve")
}
