// Package provider implements the agidock Terraform provider on the plugin
// framework. Multi-step API sequences live in internal/workflow; this package
// maps them onto Terraform's plan/apply lifecycle.
package provider

import (
	"context"
	"errors"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
)

// New returns the provider factory for providerserver.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &agidockProvider{version: version} }
}

type agidockProvider struct{ version string }

type providerModel struct {
	APIKey   types.String `tfsdk:"api_key"`
	Endpoint types.String `tfsdk:"endpoint"`
	Project  types.String `tfsdk:"project"`
}

func (p *agidockProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "agidock"
	resp.Version = p.version
}

func (p *agidockProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages AGIdock VMs and volumes through https://api.agidock.cloud.",
		Attributes: map[string]schema.Attribute{
			"api_key": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "An agd_ API key. Defaults to AGIDOCK_API_KEY. A write key works only inside the project it was minted into.",
			},
			"endpoint": schema.StringAttribute{
				Optional:    true,
				Description: "API base URL without /v1. Defaults to AGIDOCK_ENDPOINT, then " + client.DefaultEndpoint + ".",
			},
			"project": schema.StringAttribute{
				Optional:    true,
				Description: "Project id sent as AGIdock-Project. Only admin keys need it. Defaults to AGIDOCK_PROJECT.",
			},
		},
	}
}

func (p *agidockProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for name, v := range map[string]types.String{"api_key": cfg.APIKey, "endpoint": cfg.Endpoint, "project": cfg.Project} {
		if v.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "Unknown provider setting",
				"The provider needs "+name+" at plan time; it cannot come from a resource created in the same apply.")
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}
	pick := func(v types.String, env string) string {
		if !v.IsNull() {
			return v.ValueString()
		}
		return os.Getenv(env)
	}
	c, err := client.New(client.Config{
		APIKey:    pick(cfg.APIKey, "AGIDOCK_API_KEY"),
		Endpoint:  pick(cfg.Endpoint, "AGIDOCK_ENDPOINT"),
		Project:   pick(cfg.Project, "AGIDOCK_PROJECT"),
		UserAgent: "terraform-provider-agidock/" + p.version,
	})
	if errors.Is(err, client.ErrNoAPIKey) {
		resp.Diagnostics.AddAttributeError(path.Root("api_key"), "Missing API key",
			"Set api_key in the provider block or the AGIDOCK_API_KEY environment variable. Create a key at https://dashboard.agidock.cloud.")
		return
	}
	if errors.Is(err, client.ErrBadAPIKey) {
		resp.Diagnostics.AddAttributeError(path.Root("api_key"), "Invalid API key", err.Error()+". Check the value or file it is read from.")
		return
	}
	if errors.Is(err, client.ErrBadProject) {
		resp.Diagnostics.AddAttributeError(path.Root("project"), "Invalid project", err.Error()+". Check the value or file it is read from.")
		return
	}
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Invalid endpoint", err.Error())
		return
	}
	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *agidockProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{newVMResource, newVolumeResource, newVolumeAttachmentResource}
}

func (p *agidockProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{newImageDataSource}
}

// clientFrom extracts the configured client from ProviderData.
func clientFrom(data any, diags *diag.Diagnostics) *client.Client {
	if data == nil {
		return nil // provider not configured yet (validation-only calls)
	}
	c, ok := data.(*client.Client)
	if !ok {
		diags.AddError("Unexpected provider data", "internal error: provider data is not an AGIdock client")
		return nil
	}
	return c
}

func apiError(diags *diag.Diagnostics, summary string, err error) {
	diags.AddError(summary, err.Error())
}
