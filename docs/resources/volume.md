# agidock_volume

A persistent block volume is billed from creation, including time spent
detached. Use `agidock_volume_attachment` to connect it to a VM.

```hcl
resource "agidock_volume" "data" {
  name    = "data"
  size_gb = 250
}
```

## Arguments

- `name` is required. Changing it replaces the volume and destroys its data.
- `size_gb` is required. Use a positive multiple of 250 GB. The volume can
  grow while attached. Shrinking in place is rejected at plan time.
- `deletion_protection` defaults to `false`. When enabled, apply a change
  to `false` before deleting or replacing the volume.

## Attributes

The provider reports `id`, `created_at`, `state` and `vm_id` at creation and
refresh. A detached volume has a null `vm_id`. Use the attachment's `vm_id`
for a link established in the same apply.

## Import

```sh
terraform import agidock_volume.data vol_01EXAMPLE
```
