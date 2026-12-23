# AGIdock provider

Use the AGIdock provider to manage Linux VMs, network block storage and
attachments. See the repository README for local installation instructions.

```hcl
terraform {
  required_providers {
    agidock = {
      source = "agidock-cloud/agidock"
    }
  }
}

provider "agidock" {}
```

## Configuration

Provider arguments take precedence over their corresponding environment
variables. Supply credentials through the environment and use a project-scoped
key for routine operations.

| Argument | Environment variable | Meaning |
| --- | --- | --- |
| `api_key` | `AGIDOCK_API_KEY` | Required for API calls. Create a key in the [dashboard](https://dashboard.agidock.cloud). |
| `project` | `AGIDOCK_PROJECT` | Project ID for an administrator key. |
| `endpoint` | `AGIDOCK_ENDPOINT` | API base URL without `/v1`. Defaults to `https://api.agidock.cloud`. |

Only configure endpoints you trust with the API key. The client requires
HTTPS except on loopback for testing. Provider settings must be known at
plan time.

## Resource identity and retention

Terraform tracks resource IDs because display names can repeat. Import
existing objects by ID before managing them. If a project retains a deleted
VM or volume, Terraform removes it from state and reports its purge time.
The retained object can still incur charges until it is purged.
