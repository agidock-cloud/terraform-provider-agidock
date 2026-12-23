// Package test drives Terraform in an isolated directory with a local provider.
package test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	source = "registry.terraform.io/agidock-cloud/agidock"
	sshKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl e2e"
)

type tf struct {
	t           *testing.T
	bin         string
	dir         string
	env         []string
	initialized bool
}

func newTF(t *testing.T, endpoint, apiKey string) *tf {
	t.Helper()
	bin := os.Getenv("TERRAFORM_BIN")
	if rl := os.Getenv("AGIDOCK_TERRAFORM_BIN"); rl != "" {
		bin = filepath.Join(os.Getenv("TEST_SRCDIR"), rl)
	} else if bin == "" {
		var err error
		if bin, err = exec.LookPath("terraform"); err != nil {
			t.Fatal("terraform not found: set TERRAFORM_BIN or put terraform on PATH")
		}
	}
	work := t.TempDir()
	const testVersion = "0.0.1"
	mirror := filepath.Join(work, "mirror")
	pluginDir := filepath.Join(mirror, source, testVersion, runtime.GOOS+"_"+runtime.GOARCH)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	providerBin(t, filepath.Join(pluginDir, "terraform-provider-agidock_v"+testVersion))
	cliConfig := filepath.Join(work, "cli.tfrc")
	writeFile(t, cliConfig, fmt.Sprintf("provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror))
	dir := filepath.Join(work, "root")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Keep credentials, plugin caches and TF_CLI_ARGS from the calling shell
	// out of Terraform. Only the explicit acceptance test passes a real key.
	env := []string{
		"TF_CLI_CONFIG_FILE=" + cliConfig,
		"TF_DATA_DIR=" + filepath.Join(work, ".terraform"),
		"TF_IN_AUTOMATION=1",
		"CHECKPOINT_DISABLE=1",
		"HOME=" + work,
		"AGIDOCK_ENDPOINT=" + endpoint,
		"AGIDOCK_API_KEY=" + apiKey,
	}
	return &tf{t: t, bin: bin, dir: dir, env: env}
}

func providerBin(t *testing.T, dst string) {
	t.Helper()
	if rl := os.Getenv("AGIDOCK_PROVIDER_BIN"); rl != "" {
		src := filepath.Join(os.Getenv("TEST_SRCDIR"), rl)
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o755); err != nil {
			t.Fatal(err)
		}
		return
	}
	_, here, _, _ := runtime.Caller(0)
	cmd := exec.Command("go", "build", "-o", dst, ".")
	cmd.Dir = filepath.Join(filepath.Dir(here), "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (tf *tf) config(hcl string) {
	tf.t.Helper()
	writeFile(tf.t, filepath.Join(tf.dir, "main.tf"), fmt.Sprintf(`terraform {
  required_providers {
    agidock = { source = %q }
  }
}

`, source)+hcl)
	if !tf.initialized {
		tf.must("init", "-backend=false", "-input=false")
		tf.initialized = true
	}
}

// run returns the exit code and combined output.
func (tf *tf) run(args ...string) (int, string) {
	tf.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if args[0] != "state" && args[0] != "providers" { // subcommands take their own flags
		args = append([]string{args[0], "-no-color"}, args[1:]...)
	}
	cmd := exec.CommandContext(ctx, tf.bin, args...)
	cmd.Dir, cmd.Env = tf.dir, tf.env
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		tf.t.Fatal(err)
	}
	return code, string(out)
}

func (tf *tf) must(args ...string) string {
	tf.t.Helper()
	code, out := tf.run(args...)
	if code != 0 {
		tf.t.Fatalf("terraform %v exited %d:\n%s", args, code, out)
	}
	return out
}

// planExit runs plan -detailed-exitcode: 0 no changes, 1 error, 2 changes.
func (tf *tf) planExit() (int, string) { return tf.run("plan", "-detailed-exitcode", "-input=false") }

func (tf *tf) output(name string) string {
	return strings.TrimSpace(tf.must("output", "-raw", name))
}

type knobs struct {
	ram, disk, vol     int
	allowStop, protect bool
	power              string
}

func stack(k knobs) string {
	return fmt.Sprintf(`
data "agidock_image" "ubuntu" {}

resource "agidock_vm" "a" {
  name                  = "tf-e2e"
  ram_mb                = %d
  disk_gb               = %d
  image                 = data.agidock_image.ubuntu.name
  ssh_keys              = [%q]
  power_state           = %q
  allow_stop_for_update = %t
  deletion_protection   = %t
}

resource "agidock_volume" "d" {
  name    = "tf-e2e"
  size_gb = %d
}

resource "agidock_volume_attachment" "d" {
  vm_id             = agidock_vm.a.id
  volume_id         = agidock_volume.d.id
  stop_vm_to_detach = true
}

output "vm_id"  { value = agidock_vm.a.id }
output "vol_id" { value = agidock_volume.d.id }
output "cpu"    { value = agidock_vm.a.cpu }
`, k.ram, k.disk, sshKey, k.power, k.allowStop, k.protect, k.vol)
}

func expect(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}
