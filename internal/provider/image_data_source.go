package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
)

func newImageDataSource() datasource.DataSource { return &imageDataSource{} }

type imageDataSource struct{ c *client.Client }

type imageModel struct {
	ID         types.String `tfsdk:"id"`
	Name       types.String `tfsdk:"name"`
	Version    types.String `tfsdk:"version"`
	ReleasedAt types.String `tfsdk:"released_at"`
}

func (d *imageDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_image"
}

func (d *imageDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Resolves a stock image by name alias (default ubuntu-lts) or id, so a VM can pin the img_... id it was built from.",
		Attributes: map[string]schema.Attribute{
			"id":          schema.StringAttribute{Optional: true, Computed: true, Description: "img_... id to look up."},
			"name":        schema.StringAttribute{Optional: true, Computed: true, Description: "Name alias, e.g. ubuntu-lts. Used when id is not set."},
			"version":     schema.StringAttribute{Computed: true},
			"released_at": schema.StringAttribute{Computed: true},
		},
	}
}

func (d *imageDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.c = clientFrom(req.ProviderData, &resp.Diagnostics)
}

func (d *imageDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m imageModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	images, err := d.c.ListImages(ctx)
	if err != nil {
		apiError(&resp.Diagnostics, "Listing images", err)
		return
	}
	want := m.Name.ValueString()
	if m.Name.IsNull() && m.ID.IsNull() {
		want = "ubuntu-lts"
	}
	var names []string
	for _, img := range images {
		names = append(names, img.Name+" ("+img.ID+")")
		if (!m.ID.IsNull() && img.ID == m.ID.ValueString()) || (m.ID.IsNull() && img.Name == want) {
			m = imageModel{
				ID:         types.StringValue(img.ID),
				Name:       types.StringValue(img.Name),
				Version:    types.StringValue(img.Version),
				ReleasedAt: types.StringValue(img.ReleasedAt),
			}
			resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
			return
		}
	}
	resp.Diagnostics.AddError("Image not found", fmt.Sprintf("No image matches; the catalog lists %v.", names))
}
