package provider

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"golang.org/x/crypto/ssh"
)

// Sizing rules from /docs/vm.md, confirmed against the live API.
func validRAMMB(v int64) bool    { return v >= 1024 && v <= 262144 && v%1024 == 0 }
func validDiskGB(v int64) bool   { return v >= 24 && v <= 8192 && (v-24)%8 == 0 }
func validVolumeGB(v int64) bool { return v >= 250 && v%250 == 0 }

// cpuForRAM is the API's derived vCPU count: ceil(ram_gb / 2).
func cpuForRAM(ramMB int64) int64 { return (ramMB/1024 + 1) / 2 }

// sshKeyTypes leaves out the hardware-backed sk-* types: the hypervisor's
// check has not been seen to accept them, and a key it refuses fails the
// create after a replacement has already destroyed the old VM.
var sshKeyTypes = map[string]bool{
	"ssh-ed25519":         true,
	"ssh-rsa":             true,
	"ecdsa-sha2-nistp256": true,
	"ecdsa-sha2-nistp384": true,
	"ecdsa-sha2-nistp521": true,
}

// validateSSHKey checks an OpenSSH public key line. The API only validates
// keys inside the hypervisor, five seconds into a create that then rolls
// back, so the provider parses the whole key at plan time instead.
func validateSSHKey(line string) error {
	// file("~/.ssh/id_ed25519.pub") ends in a newline; any other line break
	// means a split key or several keys in one element.
	if strings.ContainsAny(strings.TrimRight(line, "\r\n"), "\r\n") {
		return fmt.Errorf("want one key on one line; put each key in its own ssh_keys element")
	}
	// The key is sent as written, and the hypervisor refuses a leading blank.
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return fmt.Errorf("remove the leading whitespace before the key type")
	}
	// OpenSSH splits on spaces and tabs only; strings.Fields would also
	// accept a non-breaking space from a rich-text paste, which sshd rejects.
	fields := strings.FieldsFunc(strings.TrimRight(line, "\r\n"), func(r rune) bool { return r == ' ' || r == '\t' })
	if len(fields) < 2 {
		return fmt.Errorf("want an OpenSSH public key line such as \"ssh-ed25519 AAAA... comment\"")
	}
	if !sshKeyTypes[fields[0]] {
		return fmt.Errorf("unsupported key type %q", fields[0])
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return fmt.Errorf("key data is not base64: %v", err)
	}
	key, err := ssh.ParsePublicKey(blob)
	if err != nil {
		return fmt.Errorf("key data is not a valid public key: %v", err)
	}
	if key.Type() != fields[0] {
		return fmt.Errorf("key data is a %s key, not %s", key.Type(), fields[0])
	}
	return nil
}

type int64Check struct {
	desc string
	ok   func(int64) bool
}

func (v int64Check) Description(context.Context) string         { return v.desc }
func (v int64Check) MarkdownDescription(context.Context) string { return v.desc }
func (v int64Check) ValidateInt64(_ context.Context, req validator.Int64Request, resp *validator.Int64Response) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if !v.ok(req.ConfigValue.ValueInt64()) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid value",
			fmt.Sprintf("%d is not allowed: %s.", req.ConfigValue.ValueInt64(), v.desc))
	}
}

type oneOf []string

func (v oneOf) Description(context.Context) string {
	return "one of " + strings.Join(v, ", ")
}
func (v oneOf) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (v oneOf) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for _, s := range v {
		if req.ConfigValue.ValueString() == s {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(req.Path, "Invalid value",
		fmt.Sprintf("%q is not allowed: want %s.", req.ConfigValue.ValueString(), v.Description(ctx)))
}

type sshKeysCheck struct{}

func (sshKeysCheck) Description(context.Context) string {
	return "at least one OpenSSH public key line"
}
func (v sshKeysCheck) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (sshKeysCheck) ValidateList(_ context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	elems := req.ConfigValue.Elements()
	if len(elems) == 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "No SSH keys",
			"AGIdock VMs are reachable only over SSH: pass at least one public key.")
		return
	}
	for i, e := range elems {
		s, ok := e.(types.String)
		if !ok || s.IsUnknown() {
			continue
		}
		if s.IsNull() {
			resp.Diagnostics.AddAttributeError(req.Path.AtListIndex(i), "Missing SSH public key",
				"ssh_keys must not contain null: AGIdock would reject the VM after a replacement had already destroyed the old one.")
			continue
		}
		if err := validateSSHKey(s.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(req.Path.AtListIndex(i), "Invalid SSH public key", err.Error())
		}
	}
}
