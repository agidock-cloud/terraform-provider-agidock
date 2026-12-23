package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
)

var (
	_ resource.ResourceWithConfigure   = (*volumeResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*volumeResource)(nil)
	_ resource.ResourceWithImportState = (*volumeResource)(nil)
)

func newVolumeResource() resource.Resource { return &volumeResource{} }

type volumeResource struct{ c *client.Client }

type volumeModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	SizeGB             types.Int64  `tfsdk:"size_gb"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	VMID               types.String `tfsdk:"vm_id"`
	State              types.String `tfsdk:"state"`
	CreatedAt          types.String `tfsdk:"created_at"`
}

func (r *volumeResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

func (r *volumeResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		Description: "A network block volume. It outlives any VM, bills from creation whether attached or not, " +
			"grows live and never shrinks. Attach it with agidock_volume_attachment.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "vol_... id."},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Display name. Not unique and not renameable: changing it replaces the volume and destroys its data.",
			},
			"size_gb": schema.Int64Attribute{
				Required:    true,
				Description: "Size in GB, a multiple of 250. Grows live, even while attached; never shrinks.",
				Validators:  []validator.Int64{int64Check{"a multiple of 250, at least 250", validVolumeGB}},
			},
			"deletion_protection": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "Refuse any plan that destroys or replaces this volume.",
			},
			"vm_id": schema.StringAttribute{Computed: true, Description: "The VM it is attached to, or null, as of the last " +
				"create or refresh of this volume. An attachment made in the same apply shows here only after the next " +
				"refresh; read agidock_volume_attachment's vm_id for it."},
			"state":      schema.StringAttribute{Computed: true, Description: "attached or detached, sampled like vm_id."},
			"created_at": schema.StringAttribute{Computed: true, PlanModifiers: keep},
		},
	}
}

func (r *volumeResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.c = clientFrom(req.ProviderData, &resp.Diagnostics)
}

func (r *volumeResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state volumeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	protected := func(what string) {
		resp.Diagnostics.AddError("Deletion protection is on",
			fmt.Sprintf("%s agidock_volume %s (%s) and its data. Apply deletion_protection = false first.", what, state.Name.ValueString(), state.ID.ValueString()))
	}
	if req.Plan.Raw.IsNull() {
		if state.DeletionProtection.ValueBool() {
			protected("This plan destroys")
		}
		return
	}
	var plan volumeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if replaces(plan.Name, state.Name) {
		if state.DeletionProtection.ValueBool() {
			protected("Renaming replaces")
			return
		}
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("name"))
		return
	}
	if !plan.SizeGB.IsUnknown() && plan.SizeGB.ValueInt64() < state.SizeGB.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("size_gb"), "Volume cannot shrink",
			fmt.Sprintf("size_gb is %d and the plan asks for %d. AGIdock volumes only grow.", state.SizeGB.ValueInt64(), plan.SizeGB.ValueInt64()))
	}
}

func (r *volumeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan volumeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := r.c.CreateVolume(ctx, plan.Name.ValueString(), plan.SizeGB.ValueInt64())
	if err != nil {
		apiError(&resp.Diagnostics, "Creating volume", err)
		return
	}
	plan.ID = types.StringValue(id)
	r.save(ctx, &plan, &resp.State, &resp.Diagnostics)
}

func (r *volumeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state volumeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	v, err := r.c.GetVolume(ctx, state.ID.ValueString())
	if client.IsNotFound(err) || (err == nil && v.Gone()) {
		if err == nil {
			resp.Diagnostics.AddWarning("Volume deleted outside Terraform and retained",
				fmt.Sprintf("%s was deleted, and the project's retention keeps it until %s. It stays billed until then and can be restored with the undelete action; Terraform no longer manages it.", v.ID, v.PurgeAt))
		}
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "Reading volume", err)
		return
	}
	fillVolume(&state, v)
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(false)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *volumeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state volumeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = state.ID
	if plan.SizeGB.ValueInt64() > state.SizeGB.ValueInt64() {
		err := r.c.VolumeAction(ctx, state.ID.ValueString(), client.VolumeAction{Type: "resize", SizeGB: plan.SizeGB.ValueInt64()})
		if err != nil {
			apiError(&resp.Diagnostics, "Growing volume "+state.ID.ValueString(), err)
			r.save(ctx, &state, &resp.State, &resp.Diagnostics)
			return
		}
	}
	r.save(ctx, &plan, &resp.State, &resp.Diagnostics)
}

func (r *volumeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state volumeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	// As for VMs: a tainted volume's replacement skips ModifyPlan's check.
	if state.DeletionProtection.ValueBool() {
		resp.Diagnostics.AddError("Deletion protection is on",
			fmt.Sprintf("agidock_volume %s (%s) has deletion_protection = true, so Terraform will not delete it. %s", state.Name.ValueString(), id, protectionHint))
		return
	}
	res, err := r.c.DeleteVolume(ctx, id)
	if client.IsNotFound(err) {
		return
	}
	if client.HasCode(err, "must_detach_first") {
		resp.Diagnostics.AddError("Volume is still attached",
			err.Error()+"\nManage the attachment with agidock_volume_attachment so Terraform detaches it first.")
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "Deleting volume "+id, err)
		return
	}
	if res.Retained() {
		resp.Diagnostics.AddWarning("Volume retained, not destroyed",
			fmt.Sprintf("The project's retention kept %s until %s. It stays billed until then and can be restored with the undelete action.", id, res.PurgeAt))
	}
}

func (r *volumeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// save reads the volume back; action responses are not authoritative (a
// resize answers vm_id "" while the volume stays attached).
func (r *volumeResource) save(ctx context.Context, m *volumeModel, st stateSetter, diags *diag.Diagnostics) {
	v, err := r.c.GetVolume(ctx, m.ID.ValueString())
	if err != nil {
		apiError(diags, "Reading volume "+m.ID.ValueString()+" back", err)
	} else {
		fillVolume(m, v)
	}
	for _, s := range []*types.String{&m.VMID, &m.State, &m.CreatedAt} {
		if s.IsUnknown() {
			*s = types.StringNull()
		}
	}
	diags.Append(st.Set(ctx, m)...)
}

func fillVolume(m *volumeModel, v *client.Volume) {
	m.Name = types.StringValue(v.Name)
	m.SizeGB = types.Int64Value(v.SizeGB)
	m.State = types.StringValue(v.State)
	m.CreatedAt = types.StringValue(v.CreatedAt)
	if id := v.AttachedTo(); id != "" {
		m.VMID = types.StringValue(id)
	} else {
		m.VMID = types.StringNull()
	}
}
