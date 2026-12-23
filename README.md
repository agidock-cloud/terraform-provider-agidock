# AGIdock Terraform provider

Manage Linux VMs, network block volumes and attachments through the
[AGIdock REST API](https://agidock.cloud/llms.txt). The Terraform source
address is `agidock-cloud/agidock`.

| Type | Purpose |
| --- | --- |
| [`agidock_vm`](docs/resources/vm.md) | Create a VM, manage power and resize RAM or the root disk. |
| [`agidock_volume`](docs/resources/volume.md) | Manage a persistent block volume and grow it online. |
| [`agidock_volume_attachment`](docs/resources/volume_attachment.md) | Attach a volume to a VM and control downtime on detach. |
| [`agidock_image`](docs/data-sources/image.md) | Look up a stock image by name or ID. |

## Build and test

Install [Bazelisk](https://github.com/bazelbuild/bazelisk) as `bazel`.
Run these commands from the repository root.

```sh
bazel build //:terraform-provider-agidock
bazel test //...
```

Bazel downloads the pinned Go SDK and Terraform CLI. The default suite runs
on macOS and Linux on both AMD64 and ARM64. It needs no AGIdock account.
The Terraform tests install the built provider from a temporary filesystem
mirror, start a loopback API server and exercise the [VM example](examples/vm/main.tf)
and the resource lifecycle. Each test uses separate local state.

## Try the provider locally

Until a Registry release is available, use a local filesystem mirror. The
following example requires Terraform CLI and `jq`. Use a fresh working
directory for the example. The version `0.0.1` identifies this local build.

```sh
bazel build //:terraform-provider-agidock
platform="$(terraform version -json | jq -r .platform)"
work="$(mktemp -d)"
mirror="$work/mirror"
dir="$mirror/registry.terraform.io/agidock-cloud/agidock/0.0.1/$platform"
mkdir -p "$dir"
cp bazel-bin/terraform-provider-agidock_/terraform-provider-agidock \
  "$dir/terraform-provider-agidock_v0.0.1"
export TF_CLI_CONFIG_FILE="$work/local.tfrc"
cat > "$TF_CLI_CONFIG_FILE" <<EOF
provider_installation {
  filesystem_mirror {
    path = "$mirror"
    include = ["registry.terraform.io/agidock-cloud/agidock"]
  }
  direct {
    exclude = ["registry.terraform.io/agidock-cloud/agidock"]
  }
}
EOF
cp examples/vm/main.tf "$work/main.tf"
terraform -chdir="$work" init
terraform -chdir="$work" validate
```

For a real plan, set `AGIDOCK_API_KEY` in your environment and supply
an SSH **public** key. See [provider configuration](docs/index.md) for
project and endpoint options.

```sh
export TF_VAR_ssh_public_key="$(cat "$HOME/.ssh/id_ed25519.pub")"
terraform -chdir="$work" plan
```

Applying this plan creates a billable VM. Before applying, move your
configuration to a persistent directory and choose a durable state backend.
Keep each build's version and checksum together. Use a new version for a
rebuilt provider in an existing project. Unset `TF_CLI_CONFIG_FILE` when
you finish using the mirror.

## Development

- `internal/client` handles HTTP requests, rate limits and idempotency keys.
  A retry after an ambiguous outcome reuses the key to avoid duplicate creates.
- `internal/workflow` coordinates power changes and serializes operations on a VM.
- `internal/provider` maps Terraform configuration, plans and state to API operations.
- `internal/fakeapi` simulates the service and injects failures for tests.

Run `bazel test //internal/...` for unit tests or `bazel test //test:e2e_test`
for the Terraform suite. To check the live test compiles without creating
resources, run `bazel build //test:acceptance_test`.

### Optional live acceptance test

**This test incurs charges.** Use a disposable project with retention disabled
and a project-scoped write key. It creates a VM and a 250 GB volume, grows
the volume to 500 GB, then attempts to destroy both resources. Check the
dashboard for leftover resources if the test is interrupted.

```sh
bazel test //test:acceptance_test --nocache_test_results \
  --test_env=AGIDOCK_ACC=1 --test_env=AGIDOCK_API_KEY
```

The live target is excluded from `bazel test //...` and skips projects
with retention enabled. Never include credentials in issues or test logs.

## License

[MIT](LICENSE)
