package provider

import (
	"context"
	"errors"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
	"github.com/agidock-cloud/terraform-provider-agidock/internal/workflow"
)

var (
	_ resource.ResourceWithConfigure   = (*attachmentResource)(nil)
	_ resource.ResourceWithImportState = (*attachmentResource)(nil)
)

func newVolumeAttachmentResource() resource.Resource { return &attachmentResource{} }

type attachmentResource struct{ c *client.Client }

type attachmentModel struct {
	ID             types.String `tfsdk:"id"`
	VolumeID       types.String `tfsdk:"volume_id"`
	VMID           types.String `tfsdk:"vm_id"`
	StopVMToDetach types.Bool   `tfsdk:"stop_vm_to_detach"`
}

func (r *attachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume_attachment"
}

func (r *attachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "Attaches a volume to a VM. A running VM takes it live; detaching needs the VM stopped, " +
			"and is refused while a snapshot of the VM includes the volume. Mount volumes by UUID with nofail.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Description:   "<volume_id>/<vm_id>; also the import id.",
			},
			"volume_id": schema.StringAttribute{Required: true, PlanModifiers: replace},
			"vm_id":     schema.StringAttribute{Required: true, PlanModifiers: replace},
			"stop_vm_to_detach": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "Let Terraform stop a running VM to detach the volume and start it again afterwards. Unmount it in the guest first.",
			},
		},
	}
}

func (r *attachmentResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.c = clientFrom(req.ProviderData, &resp.Diagnostics)
}

func (r *attachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan attachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	vol, vm := plan.VolumeID.ValueString(), plan.VMID.ValueString()
	if err := workflow.Attach(ctx, r.c, vol, vm); err != nil {
		apiError(&resp.Diagnostics, "Attaching volume "+vol+" to "+vm, err)
		return
	}
	plan.ID = types.StringValue(vol + "/" + vm)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *attachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state attachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	v, err := r.c.GetVolume(ctx, state.VolumeID.ValueString())
	if client.IsNotFound(err) || (err == nil && (v.Gone() || v.AttachedTo() != state.VMID.ValueString())) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "Reading volume", err)
		return
	}
	if state.StopVMToDetach.IsNull() {
		state.StopVMToDetach = types.BoolValue(false)
	}
	state.ID = types.StringValue(state.VolumeID.ValueString() + "/" + state.VMID.ValueString())
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only changes stop_vm_to_detach, which lives in state alone.
func (r *attachmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan attachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *attachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state attachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	vol, vm := state.VolumeID.ValueString(), state.VMID.ValueString()
	err := workflow.Detach(ctx, r.c, vol, vm, state.StopVMToDetach.ValueBool())
	var stop *workflow.NeedsStopError
	switch {
	case err == nil:
	case errors.As(err, &stop):
		resp.Diagnostics.AddError("Detaching needs the VM stopped", err.Error())
	case client.HasCode(err, "volume_in_snapshots"):
		resp.Diagnostics.AddError("Volume is in a snapshot",
			err.Error()+"\nA snapshot pins the volumes it includes to the VM. Delete those snapshots first.")
	default:
		apiError(&resp.Diagnostics, "Detaching volume "+vol+" from "+vm, err)
	}
}

func (r *attachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	vol, vm, ok := strings.Cut(req.ID, "/")
	if !ok || !strings.HasPrefix(vol, "vol_") || !strings.HasPrefix(vm, "vm_") {
		resp.Diagnostics.AddError("Invalid import id", `Use "<volume_id>/<vm_id>", e.g. vol_01.../vm_01....`)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("volume_id"), vol)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vm_id"), vm)...)
}
