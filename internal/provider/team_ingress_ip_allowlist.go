package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const (
	teamIngressIPAllowlistModeShadow  = "shadow"
	teamIngressIPAllowlistModeEnforce = "enforce"

	teamIngressIPAllowlistSingletonID = "default"

	maxTeamIngressIPAllowlistEntries        = 1000
	maxTeamIngressIPAllowlistDescriptionLen = 255
)

type teamIngressIPAllowlist struct {
	Enabled                   bool                          `json:"enabled"`
	Mode                      string                        `json:"mode"`
	Entries                   []teamIngressIPAllowlistEntry `json:"entries"`
	OrganizationPolicyApplied bool                          `json:"organizationPolicyApplied"`
}

type teamIngressIPAllowlistEntry struct {
	CIDR        string `json:"cidr"`
	Description string `json:"description"`
}

type teamIngressIPAllowlistUpdate struct {
	Enabled bool                                `json:"enabled"`
	Mode    string                              `json:"mode"`
	Entries []teamIngressIPAllowlistEntryUpdate `json:"entries"`
}

type teamIngressIPAllowlistEntryUpdate struct {
	CIDR        string `json:"cidr"`
	Description string `json:"description,omitempty"`
}

func (c *apiClient) getTeamIngressIPAllowlist(ctx context.Context) (*teamIngressIPAllowlist, error) {
	if c == nil || c.teamAPIKey == "" {
		return nil, fmt.Errorf("team_api_key is required to manage cursor_team_ingress_ip_allowlist; set the provider team_api_key attribute or %s", envTeamAPIKey)
	}
	body, err := c.adminDo(ctx, "Team Admin API", c.teamAPIKey, http.MethodGet, adminTeamIPAllowlistPath, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return decodeTeamIngressIPAllowlist(body)
}

func (c *apiClient) updateTeamIngressIPAllowlist(ctx context.Context, update teamIngressIPAllowlistUpdate) (*teamIngressIPAllowlist, error) {
	if c == nil || c.teamAPIKey == "" {
		return nil, fmt.Errorf("team_api_key is required to manage cursor_team_ingress_ip_allowlist; set the provider team_api_key attribute or %s", envTeamAPIKey)
	}
	if update.Entries == nil {
		update.Entries = []teamIngressIPAllowlistEntryUpdate{}
	}
	body, err := c.adminDo(ctx, "Team Admin API", c.teamAPIKey, http.MethodPut, adminTeamIPAllowlistPath, update, http.StatusOK)
	if err != nil {
		return nil, err
	}
	got, err := decodeTeamIngressIPAllowlist(body)
	if err != nil {
		return nil, err
	}
	if err := checkTeamIngressIPAllowlistWritten(update, got); err != nil {
		return nil, err
	}
	return got, nil
}

func decodeTeamIngressIPAllowlist(body []byte) (*teamIngressIPAllowlist, error) {
	var list teamIngressIPAllowlist
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decoding team ingress IP allowlist: %w", err)
	}
	if err := checkTeamIngressIPAllowlist(&list); err != nil {
		return nil, err
	}
	return &list, nil
}

func checkTeamIngressIPAllowlist(list *teamIngressIPAllowlist) error {
	if list == nil {
		return fmt.Errorf("Team Admin API returned an empty team ingress IP allowlist response")
	}
	if !isTeamIngressIPAllowlistMode(list.Mode) {
		return fmt.Errorf("Team Admin API returned unknown team ingress IP allowlist mode %q", list.Mode)
	}
	if list.Entries == nil {
		list.Entries = []teamIngressIPAllowlistEntry{}
	}
	for i := range list.Entries {
		cidr := strings.TrimSpace(list.Entries[i].CIDR)
		if cidr == "" {
			return fmt.Errorf("Team Admin API returned a team ingress IP allowlist entry without a cidr")
		}
		list.Entries[i].CIDR = cidr
	}
	return nil
}

func checkTeamIngressIPAllowlistWritten(want teamIngressIPAllowlistUpdate, got *teamIngressIPAllowlist) error {
	if got.Enabled != want.Enabled {
		return fmt.Errorf("Team Admin API returned enabled = %t after updating the team ingress IP allowlist to %t", got.Enabled, want.Enabled)
	}
	if got.Mode != want.Mode {
		return fmt.Errorf("Team Admin API returned mode = %q after updating the team ingress IP allowlist to %q", got.Mode, want.Mode)
	}
	if len(got.Entries) != len(want.Entries) {
		return fmt.Errorf("Team Admin API returned %d entries after updating the team ingress IP allowlist with %d", len(got.Entries), len(want.Entries))
	}
	returned := make(map[string]teamIngressIPAllowlistEntry, len(got.Entries))
	for _, entry := range got.Entries {
		returned[entry.CIDR] = entry
	}
	for _, entry := range want.Entries {
		found, ok := returned[entry.CIDR]
		if !ok {
			return fmt.Errorf("Team Admin API omitted entry %q from the updated team ingress IP allowlist", entry.CIDR)
		}
		if found.Description != entry.Description {
			return fmt.Errorf("Team Admin API returned entry %q with description %q, expected %q", entry.CIDR, found.Description, entry.Description)
		}
	}
	return nil
}

func isTeamIngressIPAllowlistMode(mode string) bool {
	return mode == teamIngressIPAllowlistModeShadow || mode == teamIngressIPAllowlistModeEnforce
}
