package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                   = (*teamIngressIPAllowlistResource)(nil)
	_ resource.ResourceWithImportState    = (*teamIngressIPAllowlistResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*teamIngressIPAllowlistResource)(nil)
	_ resource.ResourceWithValidateConfig = (*teamIngressIPAllowlistResource)(nil)
)

var teamIngressIPAllowlistEntryType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"cidr":        types.StringType,
	"description": types.StringType,
}}

type teamIngressIPAllowlistResource struct {
	client *apiClient
}

type teamIngressIPAllowlistModel struct {
	ID                        types.String `tfsdk:"id"`
	Enabled                   types.Bool   `tfsdk:"enabled"`
	Mode                      types.String `tfsdk:"mode"`
	Entry                     types.Set    `tfsdk:"entry"`
	OrganizationPolicyApplied types.Bool   `tfsdk:"organization_policy_applied"`
	DeletionProtection        types.Bool   `tfsdk:"deletion_protection"`
}

type teamIngressIPAllowlistEntryModel struct {
	CIDR        types.String `tfsdk:"cidr"`
	Description types.String `tfsdk:"description"`
}

func NewTeamIngressIPAllowlistResource() resource.Resource {
	return &teamIngressIPAllowlistResource{}
}

func (r *teamIngressIPAllowlistResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team_ingress_ip_allowlist"
}

func (r *teamIngressIPAllowlistResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: fmt.Sprintf("Manages the ingress IP allowlist for the Cursor team authenticated by the provider's team_api_key through GET and PUT %s on the Team Admin API. Each team has one allowlist, and every create, update, or destroy replaces the complete setting (enabled, mode, and all entries). Entries not listed here are removed. A team lists at most %d entries and cannot list the same cidr spelling twice. Enabling the allowlist in enforce mode with one or more entries requires an entry that admits the IP address Terraform calls from, or the Team Admin API rejects the update to prevent lockout. An enabled list with no entries governs nothing. When the team belongs to an organization that applies an organization-level ingress IP allowlist policy, organization_policy_applied is true and updates through the Team Admin API are rejected. deletion_protection defaults to true, so Terraform will not destroy this resource (which disables the allowlist, resets mode to shadow, and removes every entry) until deletion_protection is set to false and applied.", adminTeamIPAllowlistPath, maxTeamIngressIPAllowlistEntries),
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: fmt.Sprintf("Singleton resource identifier (%q). The team is identified by the provider's team_api_key.", teamIngressIPAllowlistSingletonID),
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"enabled": schema.BoolAttribute{
				Required:    true,
				Description: "Whether the team's ingress IP allowlist is enabled. When true with mode = \"enforce\" and at least one entry, requests from unlisted addresses are rejected. An enabled list with no entries governs nothing.",
			},
			"mode": schema.StringAttribute{
				Required:    true,
				Description: "Enforcement mode: \"shadow\" logs non-matching requests without blocking them, and \"enforce\" blocks requests from addresses outside the listed entries once enabled = true and at least one entry is present.",
			},
			"organization_policy_applied": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether the team's organization enforces an organization-level ingress IP allowlist policy. When true, the Team Admin API returns the team's own stored settings on read and rejects updates.",
			},
			"deletion_protection": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(true),
				Description: "When true, Terraform will not destroy this resource, which would disable the allowlist, reset mode to \"shadow\", and remove every entry. Set to false and apply before destroying. Null is treated as protected.",
			},
		},
		Blocks: map[string]schema.Block{
			"entry": schema.SetNestedBlock{
				Description: fmt.Sprintf("One IP address or CIDR range on the team ingress IP allowlist. Omit every entry block to clear all entries. At most %d.", maxTeamIngressIPAllowlistEntries),
				NestedObject: schema.NestedBlockObject{
					Attributes: map[string]schema.Attribute{
						"cidr": schema.StringAttribute{
							Required:    true,
							Description: "IPv4 or IPv6 address or CIDR range, for example 203.0.113.0/24, 203.0.113.7, or 2001:db8::/32. Stored as spelled, so 10.0.0.1/8 and 10.0.0.0/8 are different entries; each spelling may appear once. A range covering an entire address space (/0) is rejected.",
						},
						"description": schema.StringAttribute{
							Optional:    true,
							Computed:    true,
							Description: fmt.Sprintf("Optional label for the entry, at most %d characters. Defaults to an empty string.", maxTeamIngressIPAllowlistDescriptionLen),
						},
					},
				},
			},
		},
	}
}

func (r *teamIngressIPAllowlistResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*apiClient)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data type", fmt.Sprintf("Expected *apiClient, got %T", req.ProviderData))
		return
	}
	r.client = client
}

func (r *teamIngressIPAllowlistResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan teamIngressIPAllowlistModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.client == nil {
		resp.Diagnostics.AddError("Provider not configured", "Team Admin API client is unavailable.")
		return
	}
	state, diags := r.apply(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamIngressIPAllowlistResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state teamIngressIPAllowlistModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.client == nil {
		resp.Diagnostics.AddError("Provider not configured", "Team Admin API client is unavailable.")
		return
	}
	list, err := r.client.getTeamIngressIPAllowlist(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read team ingress IP allowlist", err.Error())
		return
	}
	state, diags := teamIngressIPAllowlistModelFromAPI(ctx, state, list)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamIngressIPAllowlistResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, prior teamIngressIPAllowlistModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.client == nil {
		resp.Diagnostics.AddError("Provider not configured", "Team Admin API client is unavailable.")
		return
	}
	planned, diags := teamIngressEntriesFromSet(ctx, plan.Entry)
	resp.Diagnostics.Append(diags...)
	stored, diags := teamIngressEntriesFromSet(ctx, prior.Entry)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.Entry.IsUnknown() && plan.Enabled.Equal(prior.Enabled) && plan.Mode.Equal(prior.Mode) && sameTeamIngressEntries(planned, stored) {
		plan.ID = types.StringValue(teamIngressIPAllowlistSingletonID)
		plan.Entry = prior.Entry
		plan.OrganizationPolicyApplied = prior.OrganizationPolicyApplied
		plan.DeletionProtection = boolOrDefault(plan.DeletionProtection, true)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	state, diags := r.apply(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *teamIngressIPAllowlistResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state teamIngressIPAllowlistModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.client == nil {
		resp.Diagnostics.AddError("Provider not configured", "Team Admin API client is unavailable.")
		return
	}
	if err := refuseTeamIngressIPAllowlistDelete(state); err != nil {
		resp.Diagnostics.AddError("Team ingress IP allowlist is protected from deletion", err.Error())
		return
	}
	_, err := r.client.updateTeamIngressIPAllowlist(ctx, teamIngressIPAllowlistUpdate{
		Enabled: false,
		Mode:    teamIngressIPAllowlistModeShadow,
		Entries: []teamIngressIPAllowlistEntryUpdate{},
	})
	if err != nil {
		resp.Diagnostics.AddError("Failed to reset team ingress IP allowlist", teamIngressIPAllowlistWriteError(err))
	}
}

func (r *teamIngressIPAllowlistResource) apply(ctx context.Context, plan teamIngressIPAllowlistModel) (teamIngressIPAllowlistModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	if err := validateTeamIngressIPAllowlist(ctx, plan); err != nil {
		diags.AddError("Invalid team ingress IP allowlist", err.Error())
		return plan, diags
	}
	planned, d := teamIngressEntriesFromSet(ctx, plan.Entry)
	diags.Append(d...)
	if diags.HasError() {
		return plan, diags
	}
	if plan.Enabled.IsUnknown() || plan.Mode.IsUnknown() || plan.Entry.IsUnknown() || !teamIngressEntriesKnown(planned) {
		diags.AddError("Invalid team ingress IP allowlist", "allowlist configuration is incomplete")
		return plan, diags
	}
	list, err := r.client.updateTeamIngressIPAllowlist(ctx, teamIngressIPAllowlistUpdate{
		Enabled: plan.Enabled.ValueBool(),
		Mode:    plan.Mode.ValueString(),
		Entries: teamIngressEntriesUpdateRequest(planned),
	})
	if err != nil {
		diags.AddError("Failed to update team ingress IP allowlist", teamIngressIPAllowlistWriteError(err))
		return plan, diags
	}
	return teamIngressIPAllowlistModelFromAPI(ctx, plan, list)
}

// Planned entries are built from config so omitted descriptions default to "" cleanly inside the set block.
func (r *teamIngressIPAllowlistResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var state teamIngressIPAllowlistModel
	exists := !req.State.Raw.IsNull()
	if exists {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	if req.Plan.Raw.IsNull() {
		if exists {
			if err := refuseTeamIngressIPAllowlistDelete(state); err != nil {
				resp.Diagnostics.AddError("Team ingress IP allowlist is protected from deletion", err.Error())
			}
		}
		return
	}

	var plan, config teamIngressIPAllowlistModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.ID = types.StringValue(teamIngressIPAllowlistSingletonID)
	plan.OrganizationPolicyApplied = types.BoolUnknown()
	if config.Entry.IsUnknown() {
		plan.Entry = types.SetUnknown(teamIngressIPAllowlistEntryType)
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	configured, diags := teamIngressEntriesFromSet(ctx, config.Entry)
	resp.Diagnostics.Append(diags...)
	stored, diags := teamIngressEntriesFromSet(ctx, state.Entry)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	planned := make([]teamIngressIPAllowlistEntryModel, 0, len(configured))
	for _, entry := range configured {
		if entry.Description.IsNull() {
			entry.Description = types.StringValue("")
		}
		planned = append(planned, entry)
	}
	if exists && !plan.Enabled.IsUnknown() && !plan.Mode.IsUnknown() && teamIngressEntriesKnown(planned) &&
		plan.Enabled.Equal(state.Enabled) && plan.Mode.Equal(state.Mode) && sameTeamIngressEntries(planned, stored) {
		plan.Entry = state.Entry
		plan.OrganizationPolicyApplied = state.OrganizationPolicyApplied
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	plan.Entry, diags = types.SetValueFrom(ctx, teamIngressIPAllowlistEntryType, planned)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r *teamIngressIPAllowlistResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != teamIngressIPAllowlistSingletonID {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			fmt.Sprintf("invalid import ID %q, expected %q (the team is identified by the provider's team_api_key)", req.ID, teamIngressIPAllowlistSingletonID),
		)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), teamIngressIPAllowlistSingletonID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("deletion_protection"), true)...)
}

func (r *teamIngressIPAllowlistResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config teamIngressIPAllowlistModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := validateTeamIngressIPAllowlist(ctx, config); err != nil {
		resp.Diagnostics.AddError("Invalid team ingress IP allowlist", err.Error())
	}
}

func refuseTeamIngressIPAllowlistDelete(state teamIngressIPAllowlistModel) error {
	if deletionProtectionEnabled(state.DeletionProtection) {
		return fmt.Errorf("deletion_protection is enabled; set deletion_protection = false and apply before destroying this resource, which disables the allowlist, resets mode to %q, and removes every entry", teamIngressIPAllowlistModeShadow)
	}
	return nil
}

func validateTeamIngressIPAllowlist(ctx context.Context, model teamIngressIPAllowlistModel) error {
	if !model.Mode.IsNull() && !model.Mode.IsUnknown() && !isTeamIngressIPAllowlistMode(model.Mode.ValueString()) {
		return fmt.Errorf("mode %q must be %q or %q", model.Mode.ValueString(), teamIngressIPAllowlistModeShadow, teamIngressIPAllowlistModeEnforce)
	}
	if model.Entry.IsUnknown() {
		return nil
	}
	entries, diags := teamIngressEntriesFromSet(ctx, model.Entry)
	if diags.HasError() {
		return fmt.Errorf("reading entry blocks: %v", diags)
	}
	if len(entries) > maxTeamIngressIPAllowlistEntries {
		return fmt.Errorf("a team ingress IP allowlist lists at most %d entries, got %d", maxTeamIngressIPAllowlistEntries, len(entries))
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if err := validateIPAllowlistCIDR(entry.CIDR, "Team Admin API"); err != nil {
			return err
		}
		if err := validateTeamIngressIPAllowlistDescription(entry.Description); err != nil {
			return fmt.Errorf("entry %s: %w", entry.CIDR.ValueString(), err)
		}
		if entry.CIDR.IsUnknown() {
			continue
		}
		cidr := entry.CIDR.ValueString()
		if seen[cidr] {
			return fmt.Errorf("cidr %q is listed more than once", cidr)
		}
		seen[cidr] = true
	}
	return nil
}

func validateTeamIngressIPAllowlistDescription(value types.String) error {
	if value.IsNull() || value.IsUnknown() {
		return nil
	}
	if utf8.RuneCountInString(value.ValueString()) > maxTeamIngressIPAllowlistDescriptionLen {
		return fmt.Errorf("description must be at most %d characters", maxTeamIngressIPAllowlistDescriptionLen)
	}
	return nil
}

func teamIngressEntriesFromSet(ctx context.Context, set types.Set) ([]teamIngressIPAllowlistEntryModel, diag.Diagnostics) {
	if set.IsNull() || set.IsUnknown() {
		return nil, nil
	}
	var entries []teamIngressIPAllowlistEntryModel
	diags := set.ElementsAs(ctx, &entries, false)
	return entries, diags
}

func teamIngressEntriesKnown(entries []teamIngressIPAllowlistEntryModel) bool {
	for _, entry := range entries {
		if entry.CIDR.IsUnknown() || entry.Description.IsUnknown() {
			return false
		}
	}
	return true
}

func sameTeamIngressEntries(a, b []teamIngressIPAllowlistEntryModel) bool {
	if len(a) != len(b) {
		return false
	}
	byCIDR := make(map[string]teamIngressIPAllowlistEntryModel, len(b))
	for _, entry := range b {
		byCIDR[entry.CIDR.ValueString()] = entry
	}
	for _, entry := range a {
		other, ok := byCIDR[entry.CIDR.ValueString()]
		if !ok || !entry.CIDR.Equal(other.CIDR) || !entry.Description.Equal(other.Description) {
			return false
		}
	}
	return true
}

func teamIngressEntriesUpdateRequest(entries []teamIngressIPAllowlistEntryModel) []teamIngressIPAllowlistEntryUpdate {
	updates := make([]teamIngressIPAllowlistEntryUpdate, 0, len(entries))
	for _, entry := range entries {
		updates = append(updates, teamIngressIPAllowlistEntryUpdate{
			CIDR:        entry.CIDR.ValueString(),
			Description: entry.Description.ValueString(),
		})
	}
	sort.Slice(updates, func(i, j int) bool { return updates[i].CIDR < updates[j].CIDR })
	return updates
}

func teamIngressIPAllowlistModelFromAPI(ctx context.Context, model teamIngressIPAllowlistModel, list *teamIngressIPAllowlist) (teamIngressIPAllowlistModel, diag.Diagnostics) {
	entries := make([]teamIngressIPAllowlistEntryModel, 0, len(list.Entries))
	for _, entry := range list.Entries {
		entries = append(entries, teamIngressIPAllowlistEntryModel{
			CIDR:        types.StringValue(entry.CIDR),
			Description: types.StringValue(entry.Description),
		})
	}
	set, diags := types.SetValueFrom(ctx, teamIngressIPAllowlistEntryType, entries)
	model.ID = types.StringValue(teamIngressIPAllowlistSingletonID)
	model.Enabled = types.BoolValue(list.Enabled)
	model.Mode = types.StringValue(list.Mode)
	model.Entry = set
	model.OrganizationPolicyApplied = types.BoolValue(list.OrganizationPolicyApplied)
	model.DeletionProtection = boolOrDefault(model.DeletionProtection, true)
	return model, diags
}

func teamIngressIPAllowlistWriteError(err error) string {
	var apiErr *adminAPIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	if apiErr.StatusCode == http.StatusConflict {
		return fmt.Sprintf("The team ingress IP allowlist changed concurrently while Terraform was updating it. Run terraform plan to refresh the current state, then apply again.\n\n%s", err)
	}
	return err.Error()
}
