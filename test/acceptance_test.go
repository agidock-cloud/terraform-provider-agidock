package test

import (
	"context"
	"os"
	"regexp"
	"testing"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
)

// TestAcceptance runs a short lifecycle against the live API.
func TestAcceptance(t *testing.T) {
	if os.Getenv("AGIDOCK_ACC") != "1" || os.Getenv("AGIDOCK_API_KEY") == "" {
		t.Skip("set AGIDOCK_ACC=1 and AGIDOCK_API_KEY to run against the live API (creates billed resources for a few minutes)")
	}
	endpoint := os.Getenv("AGIDOCK_ENDPOINT")
	if endpoint == "" {
		endpoint = client.DefaultEndpoint
	}
	// With retention on, destroy keeps both resources billed until purge,
	// and the test could not clean up after itself.
	if days := retentionDays(t, endpoint, os.Getenv("AGIDOCK_API_KEY")); days != 0 {
		t.Skipf("the project keeps deleted resources for %d days; run against a project with retention off", days)
	}
	tf := newTF(t, endpoint, os.Getenv("AGIDOCK_API_KEY"))
	tf.env = append(tf.env, "AGIDOCK_PROJECT="+os.Getenv("AGIDOCK_PROJECT"))
	k := knobs{ram: 1024, disk: 24, vol: 250, power: "running"}
	tf.config(stack(k))
	t.Cleanup(func() {
		if code, out := tf.run("destroy", "-auto-approve", "-input=false"); code != 0 {
			t.Errorf("CLEANUP FAILED, delete tf-e2e resources by hand:\n%s", out)
		}
	})
	tf.must("apply", "-auto-approve", "-input=false")
	vmID := tf.output("vm_id")
	expect(t, regexp.MustCompile(`^vm_`).MatchString(vmID), "vm id %q", vmID)
	code, out := tf.planExit()
	expect(t, code == 0, "want no drift after apply, got %d:\n%s", code, out)

	k.ram, k.disk, k.vol, k.allowStop = 2048, 32, 500, true
	tf.config(stack(k))
	tf.must("apply", "-auto-approve", "-input=false")
	code, out = tf.planExit()
	expect(t, code == 0, "want no drift after resize, got %d:\n%s", code, out)
}

// retentionDays reads the project's retention setting through the provider's
// client, so the live key gets the same endpoint checks as the provider.
func retentionDays(t *testing.T, endpoint, apiKey string) int {
	t.Helper()
	c, err := client.New(client.Config{Endpoint: endpoint, APIKey: apiKey, Project: os.Getenv("AGIDOCK_PROJECT")})
	if err != nil {
		t.Fatal(err)
	}
	days, err := c.RetentionDays(context.Background())
	if err != nil {
		t.Fatalf("reading retention: %v", err)
	}
	return days
}
