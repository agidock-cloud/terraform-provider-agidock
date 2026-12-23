// Command terraform-provider-agidock serves the AGIdock Terraform provider.
package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/provider"
)

// version is stamped at release; "dev" for local and dev_overrides builds.
var version = "dev"

func main() {
	debug := flag.Bool("debug", false, "run with support for debuggers like delve")
	flag.Parse()
	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: "registry.terraform.io/agidock-cloud/agidock",
		Debug:   *debug,
	})
	if err != nil {
		log.Fatal(err)
	}
}
