terraform {
  required_providers {
    agidock = {
      source = "agidock-cloud/agidock"
    }
  }
}

provider "agidock" {}

variable "ssh_public_key" {
  type        = string
  description = "One OpenSSH public key for the ubuntu user."
}

data "agidock_image" "ubuntu" {}

resource "agidock_vm" "example" {
  name     = "example"
  ram_mb   = 1024
  disk_gb  = 24
  image    = data.agidock_image.ubuntu.name
  ssh_keys = [var.ssh_public_key]
}

output "ip" {
  value = agidock_vm.example.ip
}
