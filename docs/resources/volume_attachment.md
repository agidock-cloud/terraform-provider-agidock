# agidock_volume_attachment

Connect an existing volume to a VM. Attaching works while the VM is running.
Mount and unmount the filesystem inside the guest separately.

```hcl
resource "agidock_volume_attachment" "data" {
  volume_id = agidock_volume.data.id
  vm_id     = agidock_vm.app.id
}
```

## Arguments

Both `volume_id` and `vm_id` are required. Changing either replaces the
attachment. The computed `id` is `<volume_id>/<vm_id>`.

Detaching requires a stopped VM. **Unmount the volume in the guest first.**
Then stop the VM or apply `stop_vm_to_detach = true` to the existing
attachment before removing it. This setting defaults to `false`. When
enabled, the provider stops a running VM for the detach and starts it
again afterwards. A snapshot that includes the volume can block detachment.

## Import

Import a link that already exists using both IDs in volume-first order.

```sh
terraform import agidock_volume_attachment.data vol_01EXAMPLE/vm_01EXAMPLE
```
