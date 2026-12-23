package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agidock-cloud/terraform-provider-agidock/internal/client"
	"github.com/agidock-cloud/terraform-provider-agidock/internal/workflow"
)

var (
	_ resource.ResourceWithConfigure   = (*vmResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*vmResource)(nil)
	_ resource.ResourceWithImportState = (*vmResource)(nil)
)

func newVMResource() resource.Resource { return &vmResource{} }

type vmResource struct{ c *client.Client }

type vmModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	RAMMB              types.Int64  `tfsdk:"ram_mb"`
	DiskGB             types.Int64  `tfsdk:"disk_gb"`
	Image              types.String `tfsdk:"image"`
	SSHKeys            types.List   `tfsdk:"ssh_keys"`
	PowerState         types.String `tfsdk:"power_state"`
	AllowStopForUpdate types.Bool   `tfsdk:"allow_stop_for_update"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	CPU                types.Int64  `tfsdk:"cpu"`
	IP                 types.String `tfsdk:"ip"`
	ImageID            types.String `tfsdk:"image_id"`
	Status             types.String `tfsdk:"status"`
	Health             types.String `tfsdk:"health"`
	CreatedAt          types.String `tfsdk:"created_at"`
}

func (r *vmResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vm"
}

func (r *vmResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		Description: "An AGIdock Linux VM: local NVMe root disk, one public IPv4, SSH-only access. " +
			"The vCPU count follows RAM (ceil(ram_gb/2)). name, image and ssh_keys cannot change in place; " +
			"changing them replaces the VM and destroys its root disk.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "vm_... id."},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Display name. Not unique on AGIdock and not renameable: changing it replaces the VM.",
			},
			"ram_mb": schema.Int64Attribute{
				Required:    true,
				Description: "RAM in MB, 1024 to 262144 in 1024 steps. Changing it needs the VM stopped.",
				Validators:  []validator.Int64{int64Check{"a multiple of 1024 between 1024 and 262144", validRAMMB}},
			},
			"disk_gb": schema.Int64Attribute{
				Required:    true,
				Description: "Root disk in GB, 24 to 8192 in 8 GB steps. Grows in place with the VM stopped; it never shrinks.",
				Validators:  []validator.Int64{int64Check{"24 to 8192 in 8 GB steps", validDiskGB}},
			},
			"image": schema.StringAttribute{
				Required:    true,
				Description: "An img_... id or a name alias such as ubuntu-lts. The alias is resolved once, at create; a newer image behind it does not replace the VM.",
			},
			"ssh_keys": schema.ListAttribute{
				Required:    true,
				ElementType: types.StringType,
				Description: "OpenSSH public keys installed for the ubuntu user at create. The API cannot change or read them back.",
				Validators:  []validator.List{sshKeysCheck{}},
			},
			"power_state": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(workflow.Running),
				Description: `"running" (default) or "stopped". A stopped VM still bills its disk and IP.`,
				Validators:  []validator.String{oneOf{workflow.Running, workflow.Stopped}},
			},
			"allow_stop_for_update": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "Let Terraform stop a running VM to resize it and start it again afterwards. When false, such a plan is an error.",
			},
			"deletion_protection": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "Refuse any plan that destroys or replaces this VM. Apply false first to delete it.",
			},
			"cpu":        schema.Int64Attribute{Computed: true, Description: "vCPU count, derived from ram_mb."},
			"ip":         schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "Public IPv4, fixed for the VM's life."},
			"image_id":   schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: "The img_... id the VM was built from."},
			"status":     schema.StringAttribute{Computed: true, Description: "Record state: creating, active, retained or deleting."},
			"health":     schema.StringAttribute{Computed: true, Description: "ok, or unreachable when the hypervisor did not answer."},
			"created_at": schema.StringAttribute{Computed: true, PlanModifiers: keep},
		},
	}
}

func (r *vmResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.c = clientFrom(req.ProviderData, &resp.Diagnostics)
}

// ModifyPlan holds the rules the schema cannot express: which changes
// replace the VM, deletion protection, the grow-only root disk, and whether
// a resize may stop a running machine.
func (r *vmResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		var state vmModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if state.DeletionProtection.ValueBool() {
			resp.Diagnostics.AddError("Deletion protection is on",
				fmt.Sprintf("agidock_vm %s (%s) has deletion_protection = true. Apply deletion_protection = false first.", state.Name.ValueString(), state.ID.ValueString()))
		}
		return
	}
	var plan vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.RAMMB.IsUnknown() && !plan.RAMMB.IsNull() {
		plan.CPU = types.Int64Value(cpuForRAM(plan.RAMMB.ValueInt64()))
	}
	if req.State.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}
	var state vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// An imported VM has no image or ssh_keys in state (the API does not
	// return keys, and the image is stored as configured); replaces() adopts
	// the configuration instead of replacing a machine just imported.
	var replace path.Paths
	for _, a := range []struct {
		name        string
		plan, state attr.Value
	}{{"name", plan.Name, state.Name}, {"image", plan.Image, state.Image}, {"ssh_keys", plan.SSHKeys, state.SSHKeys}} {
		if replaces(a.plan, a.state) {
			replace = append(replace, path.Root(a.name))
		}
	}
	if len(replace) > 0 {
		if state.DeletionProtection.ValueBool() {
			resp.Diagnostics.AddError("Deletion protection is on",
				fmt.Sprintf("Changing %v would replace agidock_vm %s and destroy its root disk. Apply deletion_protection = false first.", replace, state.ID.ValueString()))
			return
		}
		resp.RequiresReplace = append(resp.RequiresReplace, replace...)
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	known := func(v types.Int64) bool { return !v.IsUnknown() && !v.IsNull() }
	if known(plan.DiskGB) && known(state.DiskGB) && plan.DiskGB.ValueInt64() < state.DiskGB.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("disk_gb"), "Root disk cannot shrink",
			fmt.Sprintf("disk_gb is %d and the plan asks for %d. AGIdock root disks only grow; a smaller one means a new VM (and its root disk's data is lost).",
				state.DiskGB.ValueInt64(), plan.DiskGB.ValueInt64()))
		return
	}
	resizing := changed(plan.RAMMB, state.RAMMB) || changed(plan.DiskGB, state.DiskGB)
	if resizing && state.PowerState.ValueString() == workflow.Running &&
		plan.PowerState.ValueString() == workflow.Running &&
		!plan.AllowStopForUpdate.IsUnknown() && !plan.AllowStopForUpdate.ValueBool() {
		resp.Diagnostics.AddError("Resize needs the VM stopped",
			fmt.Sprintf("agidock_vm %s is running and AGIdock resizes only stopped VMs. "+
				`Set allow_stop_for_update = true to let Terraform stop and restart it, or set power_state = "stopped".`, state.ID.ValueString()))
		return
	}
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

// protectionHint is how to delete a protected resource, tainted or not: a
// tainted object keeps its stored flag until an in-place update clears it.
const protectionHint = "Apply deletion_protection = false first (run terraform untaint before that if the resource is tainted)."

// changed reports a known planned value that differs from state.
func changed(plan, state attr.Value) bool {
	return !plan.IsUnknown() && !plan.Equal(state)
}

// replaces reports whether a change to an attribute the API cannot update
// forces a replacement. An unknown planned value counts: if apply resolves
// it to something new, an in-place update could not become a replacement.
// A null state value (an import that could not read the attribute) adopts
// the configuration instead.
func replaces(plan, state attr.Value) bool {
	return !state.IsNull() && (plan.IsUnknown() || !plan.Equal(state))
}

func (r *vmResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var keys []string
	resp.Diagnostics.Append(plan.SSHKeys.ElementsAs(ctx, &keys, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := r.c.CreateVM(ctx, client.CreateVMRequest{
		Name:    plan.Name.ValueString(),
		RAMMB:   plan.RAMMB.ValueInt64(),
		DiskGB:  plan.DiskGB.ValueInt64(),
		Image:   plan.Image.ValueString(),
		SSHKeys: keys,
	})
	if err != nil {
		apiError(&resp.Diagnostics, "Creating VM", err)
		return
	}
	// The VM exists from here on: every later failure must still record it,
	// so Terraform taints it instead of leaking a billed machine.
	plan.ID = types.StringValue(id)
	var stepErr error
	if plan.PowerState.ValueString() == workflow.Running {
		func() {
			unlock := r.c.LockVM(id)
			defer unlock()
			stepErr = workflow.EnsurePower(ctx, r.c, id, workflow.Running)
		}()
	}
	r.saveAfterApply(ctx, &plan, &resp.State, &resp.Diagnostics)
	if stepErr != nil {
		apiError(&resp.Diagnostics, "Starting VM "+id, stepErr)
	}
}

func (r *vmResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	vm, err := r.c.GetVM(ctx, state.ID.ValueString())
	if client.IsNotFound(err) || (err == nil && vm.Gone()) {
		if err == nil && vm.Status == "retained" {
			resp.Diagnostics.AddWarning("VM deleted outside Terraform and retained",
				fmt.Sprintf("%s was deleted, and the project's retention keeps it until %s. It stays billed until then and can be restored with the undelete action; Terraform no longer manages it.", vm.ID, vm.PurgeAt))
		}
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "Reading VM", err)
		return
	}
	fillVM(&state, vm)
	if state.AllowStopForUpdate.IsNull() {
		state.AllowStopForUpdate = types.BoolValue(false)
	}
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(false)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *vmResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	plan.ID = state.ID
	want := plan.PowerState.ValueString()
	var ram, disk int64
	if !plan.RAMMB.Equal(state.RAMMB) {
		ram = plan.RAMMB.ValueInt64()
	}
	if !plan.DiskGB.Equal(state.DiskGB) {
		disk = plan.DiskGB.ValueInt64()
	}
	var err error
	if ram != 0 || disk != 0 {
		// A plan that asks for "stopped" has already agreed to the stop.
		allow := plan.AllowStopForUpdate.ValueBool() || want == workflow.Stopped
		err = workflow.Resize(ctx, r.c, id, ram, disk, allow, want)
	} else if !plan.PowerState.Equal(state.PowerState) {
		// Only a power change acts on the VM; a flag-only update (say,
		// clearing deletion_protection) must not need a reachable hypervisor.
		unlock := r.c.LockVM(id)
		err = workflow.EnsurePower(ctx, r.c, id, want)
		unlock()
	}
	if err != nil {
		apiError(&resp.Diagnostics, "Updating VM "+id, err)
		// Record what the VM is now, so the next plan starts from the truth.
		r.saveAfterApply(ctx, &state, &resp.State, &resp.Diagnostics)
		return
	}
	r.saveAfterApply(ctx, &plan, &resp.State, &resp.Diagnostics)
}

func (r *vmResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	// ModifyPlan checks this too, but a tainted VM's replacement is planned
	// without its prior state, so the stored flag is enforced here as well.
	if state.DeletionProtection.ValueBool() {
		resp.Diagnostics.AddError("Deletion protection is on",
			fmt.Sprintf("agidock_vm %s (%s) has deletion_protection = true, so Terraform will not delete it. %s", state.Name.ValueString(), id, protectionHint))
		return
	}
	unlock := r.c.LockVM(id)
	defer unlock()
	res, err := r.c.DeleteVM(ctx, id)
	if client.IsNotFound(err) {
		return
	}
	if client.HasCode(err, "vm_has_volumes", "vm_has_snapshots") {
		resp.Diagnostics.AddError("VM still holds volumes or snapshots",
			err.Error()+"\nManage attachments with agidock_volume_attachment so Terraform detaches them before deleting the VM.")
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "Deleting VM "+id, err)
		return
	}
	if res.Retained() {
		resp.Diagnostics.AddWarning("VM retained, not destroyed",
			fmt.Sprintf("The project's retention kept %s until %s. It stays billed until then and can be restored with the undelete action.", id, res.PurgeAt))
	}
}

func (r *vmResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// saveAfterApply reads the VM back and writes state. Action responses are
// not authoritative (a resize answers power ""), so GET is the only source.
func (r *vmResource) saveAfterApply(ctx context.Context, m *vmModel, st stateSetter, diags *diag.Diagnostics) {
	// Read under the VM lock, so a concurrent detach that briefly stops the
	// VM is not recorded as its power state.
	unlock := r.c.LockVM(m.ID.ValueString())
	vm, err := r.c.GetVM(ctx, m.ID.ValueString())
	unlock()
	if err != nil {
		apiError(diags, "Reading VM "+m.ID.ValueString()+" back", err)
		// Keep the id so the resource is tracked; unknowns are not storable.
		nullUnknowns(m)
	} else {
		fillVM(m, vm)
	}
	diags.Append(st.Set(ctx, m)...)
}

type stateSetter interface {
	Set(ctx context.Context, val any) diag.Diagnostics
}

// fillVM copies API fields into the model. power_state follows the live
// power, so a VM stopped outside Terraform shows up as a diff and a failed
// start is not recorded as running; an unknown power (hypervisor
// unreachable) keeps the previous value.
func fillVM(m *vmModel, vm *client.VM) {
	m.Name = types.StringValue(vm.Name)
	m.RAMMB = types.Int64Value(vm.RAMMB)
	m.DiskGB = types.Int64Value(vm.DiskGB)
	m.CPU = types.Int64Value(vm.CPU)
	m.IP = types.StringValue(vm.IP)
	m.ImageID = types.StringValue(vm.Image)
	m.Status = types.StringValue(vm.Status)
	m.Health = types.StringValue(vm.Health)
	m.CreatedAt = types.StringValue(vm.CreatedAt)
	if vm.Power == workflow.Running || vm.Power == workflow.Stopped {
		m.PowerState = types.StringValue(vm.Power)
	}
	nullUnknowns(m)
}

func nullUnknowns(m *vmModel) {
	for _, s := range []*types.String{&m.Name, &m.Image, &m.PowerState, &m.IP, &m.ImageID, &m.Status, &m.Health, &m.CreatedAt} {
		if s.IsUnknown() {
			*s = types.StringNull()
		}
	}
	for _, i := range []*types.Int64{&m.RAMMB, &m.DiskGB, &m.CPU} {
		if i.IsUnknown() {
			*i = types.Int64Null()
		}
	}
}
