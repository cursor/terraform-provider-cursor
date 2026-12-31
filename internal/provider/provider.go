package provider

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	envToken         = "CURSOR_TOKEN"
	envEndpoint      = "CURSOR_ENDPOINT"
	envAdminEndpoint = "CURSOR_ADMIN_ENDPOINT"
	envTeamAPIKey    = "CURSOR_TEAM_API_KEY"
	envOrgAPIKey     = "CURSOR_ORGANIZATION_API_KEY"

	defaultEndpoint = "https://api2.cursor.sh"
)

type cursorProvider struct {
	version string
}

type cursorProviderModel struct {
	Token              types.String `tfsdk:"token"`
	Endpoint           types.String `tfsdk:"endpoint"`
	AdminEndpoint      types.String `tfsdk:"admin_endpoint"`
	TeamAPIKey         types.String `tfsdk:"team_api_key"`
	OrganizationAPIKey types.String `tfsdk:"organization_api_key"`
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &cursorProvider{version: version}
	}
}

func (p *cursorProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "cursor"
	resp.Version = p.version
}

func (p *cursorProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manage Cursor Automations, Cursor team ingress IP allowlists, Origin repository rulesets, Origin repository and owner grants, Origin owner SSH certificate authorities, and Origin namespace inbound IP allowlists, and read Origin repositories. Automations use the Cursor Automations API over Connect RPC, and Origin calls use the public Origin API with the same auth token. Team ingress IP allowlists use the Team Admin API with team_api_key (and do not require token). Grants keyed by user_email or group_name also need the Team or Organization Admin API key. Requests rejected with HTTP 429 are retried after the delay in the API's Retry-After or X-RateLimit-Reset header, or with exponential backoff; GET, PUT, and DELETE requests are also retried on HTTP 502, 503, and 504.",
		Attributes: map[string]schema.Attribute{
			"token": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "Auth token for the Cursor Automations and Origin APIs. Required for Automations and Origin resources; optional when using only Team Admin API resources with team_api_key. Can also be set via CURSOR_TOKEN.",
			},
			"endpoint": schema.StringAttribute{
				Optional:    true,
				Description: fmt.Sprintf("Cursor Automations API base URL. Defaults to %s. Can also be set via CURSOR_ENDPOINT.", defaultEndpoint),
			},
			"admin_endpoint": schema.StringAttribute{
				Optional:    true,
				Description: fmt.Sprintf("Cursor Admin API base URL used with team_api_key and organization_api_key. Defaults to %s. Can also be set via %s.", defaultAdminAPIBase, envAdminEndpoint),
			},
			"team_api_key": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: fmt.Sprintf("Team Admin API key, sent as HTTP Basic auth (key as username, empty password) to %s (for example %s and %s). Required for cursor_team_ingress_ip_allowlist and to resolve user_email on Origin grants. Can also be set via %s.", defaultAdminAPIBase, adminTeamIPAllowlistPath, adminTeamMembersPath, envTeamAPIKey),
			},
			"organization_api_key": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: fmt.Sprintf("Organization Admin API key, sent as HTTP Basic auth (key as username, empty password) to %s%s. Required only to resolve group_name on Origin grants. Can also be set via %s.", defaultAdminAPIBase, adminOrgGroupsPath, envOrgAPIKey),
			},
		},
	}
}

func (p *cursorProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var config cursorProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	token := getStringValue(config.Token, envToken)
	teamAPIKey := getStringValue(config.TeamAPIKey, envTeamAPIKey)
	orgAPIKey := getStringValue(config.OrganizationAPIKey, envOrgAPIKey)
	if token == "" && teamAPIKey == "" && orgAPIKey == "" {
		resp.Diagnostics.AddError(
			"Missing Cursor API credentials",
			fmt.Sprintf("Set the provider \"token\" attribute (or %s) for Automations and Origin resources, or \"team_api_key\" (or %s) for Team Admin API resources.", envToken, envTeamAPIKey),
		)
		return
	}

	endpoint := getStringValue(config.Endpoint, envEndpoint)
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")

	adminEndpoint := getStringValue(config.AdminEndpoint, envAdminEndpoint)
	if adminEndpoint == "" {
		adminEndpoint = defaultAdminAPIBase
	}
	adminEndpoint = strings.TrimRight(adminEndpoint, "/")

	client, err := newAPIClient(ctx, endpoint, token, p.version, adminKeys{
		baseURL:      adminEndpoint,
		team:         teamAPIKey,
		organization: orgAPIKey,
	})
	if err != nil {
		resp.Diagnostics.AddError("Failed to configure Cursor client", err.Error())
		return
	}

	resp.DataSourceData = client
	resp.ResourceData = client
}

func (p *cursorProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewPlatformWorkflowResource,
		NewTeamIngressIPAllowlistResource,
		NewOriginRepoRulesetResource,
		NewOriginRepoGrantResource,
		NewOriginOwnerGrantResource,
		NewOriginSSHCertificateAuthorityResource,
		NewOriginSSHCertificateRequirementResource,
		NewOriginInboundIPAllowlistResource,
		NewOriginInboundIPAllowlistEntryResource,
		NewOriginInboundIPAllowlistEntriesResource,
	}
}

func (p *cursorProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewPlatformWorkflowDataSource,
		NewOriginRepoDataSource,
		NewOriginRepoGrantsDataSource,
		NewOriginOwnerGrantsDataSource,
		NewOriginSSHCertificateAuthoritiesDataSource,
		NewOriginInboundIPAllowlistEntriesDataSource,
	}
}

func getStringValue(value types.String, envKey string) string {
	if !value.IsNull() && !value.IsUnknown() {
		return strings.TrimSpace(value.ValueString())
	}
	return strings.TrimSpace(os.Getenv(envKey))
}
