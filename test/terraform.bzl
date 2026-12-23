"""Fetch the host CLI used by the local Terraform integration tests."""

_VERSION = "1.15.3"

# https://releases.hashicorp.com/terraform/1.15.3/terraform_1.15.3_SHA256SUMS
_SHA256 = {
    "darwin_amd64": "448e89a455e854941bd7e1396ba6ca46e92dd7e0ed1cc11d4da4cab637606d8a",
    "darwin_arm64": "b97101c62c11eebd176e83cd42a313336200d54fdd18ce7770f65a5bfb0ab098",
    "linux_amd64": "c3d4b579064745a5f7e918125db23b12ba52a8a7287adb9f32c49d637e02e3bf",
    "linux_arm64": "9824eb010b835b2c872440a337a69acfa1782d36c24d3c09fe5defe75defc511",
}

def _terraform_cli(ctx):
    os = {"mac os x": "darwin"}.get(ctx.os.name, ctx.os.name)
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(ctx.os.arch, ctx.os.arch)
    platform = os + "_" + arch
    if platform not in _SHA256:
        fail("Terraform CLI tests do not support " + platform)
    ctx.download_and_extract(
        url = "https://releases.hashicorp.com/terraform/{0}/terraform_{0}_{1}.zip".format(_VERSION, platform),
        sha256 = _SHA256[platform],
    )
    ctx.file("BUILD.bazel", 'exports_files(["terraform"])\n')

terraform_cli = repository_rule(implementation = _terraform_cli)
