# agidock_image

Find a stock image by its optional `name` alias or `id`. Omitting both
selects `ubuntu-lts`. If an ID is supplied, it takes precedence.

```hcl
data "agidock_image" "ubuntu" {}

output "image_version" {
  value = data.agidock_image.ubuntu.version
}
```

The result includes `id`, `name`, `version` and `released_at`. Use
`data.agidock_image.ubuntu.name` in the VM's `image` argument to keep
existing VMs when the alias moves. Referencing the resolved `id` there
will plan a replacement when the catalog publishes a new ID for that alias.
