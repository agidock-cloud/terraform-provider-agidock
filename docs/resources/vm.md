# agidock_vm

Manage a Linux VM. Changing `name`, `image` or `ssh_keys` replaces the VM
and destroys its root disk. Review replacements before applying.

```hcl
resource "agidock_vm" "app" {
  name     = "app"
  ram_mb   = 2048
  disk_gb  = 32
  image    = "ubuntu-lts"
  ssh_keys = [file(pathexpand("~/.ssh/id_ed25519.pub"))]
}
```

## Arguments

| Required | Meaning |
| --- | --- |
| `name` | Display name. Names may repeat. |
| `ram_mb` | 1024 through 262144 MB in increments of 1024. |
| `disk_gb` | 24 through 8192 GB in increments of 8. The disk can only grow in place. |
| `image` | Image alias or `img_...` ID. An alias resolves once at creation. |
| `ssh_keys` | One or more OpenSSH public keys for the `ubuntu` user, one key per list element. |

`power_state` defaults to `"running"` and also accepts `"stopped"`. Terraform
corrects out-of-band power changes. A stopped VM still incurs disk and IP charges.
Resizing requires a stopped VM. Set `allow_stop_for_update = true` to allow
a stop and restart during a resize, or request `power_state = "stopped"`.

`deletion_protection` defaults to `false`. When enabled, apply a change
to `false` before deleting or replacing the VM. For a tainted VM, untaint
it first. Terraform can choose a replacement independently of the provider.
With `create_before_destroy` that can leave two VMs when deletion fails.
Use `lifecycle { prevent_destroy = true }` to guard against such plans.

## Attributes

`id`, `ip`, `image_id`, `status`, `health`, `created_at` and `cpu` are computed.
The vCPU count is half the RAM in GiB, rounded up.

## Import

```sh
terraform import agidock_vm.app vm_01EXAMPLE
```

The API cannot return the original SSH keys or configured image alias.
The first apply after import records those values from configuration in
place. Supply the original values, including SSH key order and comments.
