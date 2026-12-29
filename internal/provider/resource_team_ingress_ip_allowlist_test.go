package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type teamIngressIPAllowlistMock struct {
	*httptest.Server

	mu                        sync.Mutex
	expectedKey               string
	callerIP                  netip.Addr
	featureEnabled            bool
	organizationPolicyApplied bool
	conflictNextPut           bool
	state                     teamIngressIPAllowlist
	requests                  []string
	lastPutBody               string
	putCount                  int
	getCount                  int
}

func newTeamIngressIPAllowlistMock(t *testing.T) *teamIngressIPAllowlistMock {
	t.Helper()
	m := &teamIngressIPAllowlistMock{
		expectedKey:    "key_team_admin",
		callerIP:       netip.MustParseAddr("203.0.113.10"),
		featureEnabled: true,
		state: teamIngressIPAllowlist{
			Enabled: false,
			Mode:    teamIngressIPAllowlistModeShadow,
			Entries: []teamIngressIPAllowlistEntry{},
		},
	}
	m.Server = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *teamIngressIPAllowlistMock) client() *apiClient {
	return &apiClient{
		httpClient: newRetryClient(m.Server.Client()),
		userAgent:  "terraform-provider-cursor/test",
		adminBase:  m.Server.URL,
		teamAPIKey: m.expectedKey,
	}
}

func (m *teamIngressIPAllowlistMock) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.requests = append(m.requests, r.Method+" "+r.URL.Path)

	if r.URL.Path != adminTeamIPAllowlistPath {
		writeAdminError(w, http.StatusNotFound, "not_found", "not found")
		return
	}

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(m.expectedKey+":"))
	if r.Header.Get("Authorization") != wantAuth {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "Invalid API key")
		return
	}

	if !m.featureEnabled {
		writeAdminError(w, http.StatusForbidden, "error", "The ingress IP allowlist is not available for this team")
		return
	}

	switch r.Method {
	case http.MethodGet:
		m.getCount++
		out := m.currentResponseLocked()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPut:
		m.putCount++
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "error", err.Error())
			return
		}
		m.lastPutBody = string(raw)

		if m.conflictNextPut {
			m.conflictNextPut = false
			writeAdminError(w, http.StatusConflict, "aborted", "The ingress IP allowlist changed concurrently; please retry")
			return
		}

		if m.organizationPolicyApplied {
			writeAdminError(w, http.StatusBadRequest, "error", "This team's ingress IP allowlist is managed by its organization and cannot be changed here")
			return
		}

		var bodyMap map[string]json.RawMessage
		if err := json.Unmarshal(raw, &bodyMap); err != nil {
			writeAdminError(w, http.StatusBadRequest, "error", "Invalid JSON body")
			return
		}
		for key := range bodyMap {
			if key != "enabled" && key != "mode" && key != "entries" {
				writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("Unrecognized key(s) in object: %q", key))
				return
			}
		}
		for _, reqKey := range []string{"enabled", "mode", "entries"} {
			if _, ok := bodyMap[reqKey]; !ok {
				writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("Missing required key %q", reqKey))
				return
			}
		}
		if strings.TrimSpace(string(bodyMap["entries"])) == "null" {
			writeAdminError(w, http.StatusBadRequest, "error", "entries must be an array")
			return
		}

		var req teamIngressIPAllowlistUpdate
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeAdminError(w, http.StatusBadRequest, "error", err.Error())
			return
		}
		if !isTeamIngressIPAllowlistMode(req.Mode) {
			writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("Invalid mode %q", req.Mode))
			return
		}
		if len(req.Entries) > maxTeamIngressIPAllowlistEntries {
			writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("An IP allowlist can have at most %d entries", maxTeamIngressIPAllowlistEntries))
			return
		}

		normalized := make([]teamIngressIPAllowlistEntry, 0, len(req.Entries))
		seen := make(map[string]bool, len(req.Entries))
		for _, entry := range req.Entries {
			cidr := strings.TrimSpace(entry.CIDR)
			if !isInboundIPAllowlistCIDR(cidr) {
				writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("%q is not a valid IPv4/IPv6 address or CIDR range", cidr))
				return
			}
			if prefix, err := netip.ParsePrefix(cidr); err == nil && prefix.Bits() == 0 {
				writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("%q covers every address and cannot be added to an IP allowlist", cidr))
				return
			}
			if seen[cidr] {
				writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("%s is listed twice", cidr))
				return
			}
			seen[cidr] = true
			if utf8.RuneCountInString(entry.Description) > maxTeamIngressIPAllowlistDescriptionLen {
				writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("Description cannot be longer than %d characters", maxTeamIngressIPAllowlistDescriptionLen))
				return
			}
			normalized = append(normalized, teamIngressIPAllowlistEntry{
				CIDR:        cidr,
				Description: entry.Description,
			})
		}

		if req.Enabled && req.Mode == teamIngressIPAllowlistModeEnforce && len(normalized) > 0 && !ipAdmittedByEntries(m.callerIP, normalized) {
			writeAdminError(w, http.StatusBadRequest, "error", fmt.Sprintf("Cannot enforce IP allowlist because your current IP address (%s) is not included in the allowlist", m.callerIP))
			return
		}

		m.state = teamIngressIPAllowlist{
			Enabled: req.Enabled,
			Mode:    req.Mode,
			Entries: normalized,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m.currentResponseLocked())
	default:
		writeAdminError(w, http.StatusMethodNotAllowed, "error", "method not allowed")
	}
}

func (m *teamIngressIPAllowlistMock) currentResponseLocked() teamIngressIPAllowlist {
	entries := make([]teamIngressIPAllowlistEntry, len(m.state.Entries))
	copy(entries, m.state.Entries)
	return teamIngressIPAllowlist{
		Enabled:                   m.state.Enabled,
		Mode:                      m.state.Mode,
		Entries:                   entries,
		OrganizationPolicyApplied: m.organizationPolicyApplied,
	}
}

func writeAdminError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    code,
		"message": msg,
	})
}

func ipAdmittedByEntries(addr netip.Addr, entries []teamIngressIPAllowlistEntry) bool {
	for _, entry := range entries {
		if prefix, err := netip.ParsePrefix(entry.CIDR); err == nil {
			if prefix.Contains(addr) {
				return true
			}
			continue
		}
		if single, err := netip.ParseAddr(entry.CIDR); err == nil && single == addr {
			return true
		}
	}
	return false
}

func TestTeamIngressIPAllowlistClientGetAndPut(t *testing.T) {
	mock := newTeamIngressIPAllowlistMock(t)
	defer mock.Close()

	ctx := context.Background()
	client := mock.client()

	initial, err := client.getTeamIngressIPAllowlist(ctx)
	if err != nil {
		t.Fatalf("getTeamIngressIPAllowlist error: %v", err)
	}
	if initial.Enabled || initial.Mode != "shadow" || len(initial.Entries) != 0 || initial.OrganizationPolicyApplied {
		t.Fatalf("initial = %#v", initial)
	}

	updated, err := client.updateTeamIngressIPAllowlist(ctx, teamIngressIPAllowlistUpdate{
		Enabled: true,
		Mode:    "enforce",
		Entries: []teamIngressIPAllowlistEntryUpdate{
			{CIDR: "2001:db8::/32"},
			{CIDR: "203.0.113.0/24", Description: "Office VPN"},
		},
	})
	if err != nil {
		t.Fatalf("updateTeamIngressIPAllowlist error: %v", err)
	}
	if mock.lastPutBody != `{"enabled":true,"mode":"enforce","entries":[{"cidr":"2001:db8::/32"},{"cidr":"203.0.113.0/24","description":"Office VPN"}]}` {
		t.Fatalf("PUT body = %s", mock.lastPutBody)
	}
	if !updated.Enabled || updated.Mode != "enforce" || len(updated.Entries) != 2 {
		t.Fatalf("updated = %#v", updated)
	}

	// Clearing entries encodes entries as [] rather than null.
	cleared, err := client.updateTeamIngressIPAllowlist(ctx, teamIngressIPAllowlistUpdate{
		Enabled: true,
		Mode:    "enforce",
	})
	if err != nil {
		t.Fatalf("empty update error: %v", err)
	}
	if mock.lastPutBody != `{"enabled":true,"mode":"enforce","entries":[]}` {
		t.Fatalf("empty PUT body = %s", mock.lastPutBody)
	}
	if !cleared.Enabled || cleared.Mode != "enforce" || len(cleared.Entries) != 0 {
		t.Fatalf("cleared = %#v", cleared)
	}
}

func TestTeamIngressIPAllowlistClientErrors(t *testing.T) {
	ctx := context.Background()

	// Missing key fails before any HTTP request.
	noKeyClient := &apiClient{httpClient: http.DefaultClient}
	if _, err := noKeyClient.getTeamIngressIPAllowlist(ctx); err == nil || !strings.Contains(err.Error(), envTeamAPIKey) {
		t.Fatalf("missing key GET error = %v", err)
	}
	if _, err := noKeyClient.updateTeamIngressIPAllowlist(ctx, teamIngressIPAllowlistUpdate{Mode: "shadow"}); err == nil || !strings.Contains(err.Error(), envTeamAPIKey) {
		t.Fatalf("missing key PUT error = %v", err)
	}

	// Feature gate off preserves the server's 403 message without claiming the key was rejected.
	mock := newTeamIngressIPAllowlistMock(t)
	defer mock.Close()
	mock.featureEnabled = false
	if _, err := mock.client().getTeamIngressIPAllowlist(ctx); err == nil || !strings.Contains(err.Error(), "not available for this team") || strings.Contains(err.Error(), "API key was rejected") {
		t.Fatalf("feature disabled error = %v", err)
	}

	// Unauthorized key includes the key hint.
	mock.featureEnabled = true
	badKeyClient := mock.client()
	badKeyClient.teamAPIKey = "key_wrong"
	if _, err := badKeyClient.getTeamIngressIPAllowlist(ctx); err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "API key was rejected") {
		t.Fatalf("bad key error = %v", err)
	}

	// Mismatched PUT response is rejected.
	var rawBody string
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rawBody))
	}))
	defer badServer.Close()
	badClient := testAdminClient(badServer, "key_team_admin", "")
	want := teamIngressIPAllowlistUpdate{
		Enabled: true,
		Mode:    "enforce",
		Entries: []teamIngressIPAllowlistEntryUpdate{{CIDR: "203.0.113.0/24", Description: "Office"}},
	}
	for raw, msg := range map[string]string{
		`{"enabled":true,"mode":"bogus","entries":[]}`:                                                    "unknown team ingress IP allowlist mode",
		`{"enabled":false,"mode":"enforce","entries":[{"cidr":"203.0.113.0/24","description":"Office"}]}`: "returned enabled = false",
		`{"enabled":true,"mode":"shadow","entries":[{"cidr":"203.0.113.0/24","description":"Office"}]}`:   `returned mode = "shadow"`,
		`{"enabled":true,"mode":"enforce","entries":[]}`:                                                  "returned 0 entries",
		`{"enabled":true,"mode":"enforce","entries":[{"cidr":"198.51.100.7","description":"Office"}]}`:    "omitted entry",
		`{"enabled":true,"mode":"enforce","entries":[{"cidr":"203.0.113.0/24","description":"Wrong"}]}`:   "with description",
		`{"enabled":true,"mode":"enforce","entries":[{"cidr":"","description":"Office"}]}`:                "without a cidr",
	} {
		rawBody = raw
		if _, err := badClient.updateTeamIngressIPAllowlist(ctx, want); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("body %s: error = %v, want %q", raw, err, msg)
		}
	}
}

func TestTeamIngressIPAllowlistPutRetriesAndReplaysBody(t *testing.T) {
	attempts := 0
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"mode":"shadow","entries":[{"cidr":"203.0.113.0/24","description":"Office"}],"organizationPolicyApplied":false}`))
	}))
	defer server.Close()

	client := &apiClient{
		httpClient: newRetryClient(server.Client()),
		adminBase:  server.URL,
		teamAPIKey: "key_team_admin",
	}
	got, err := client.updateTeamIngressIPAllowlist(context.Background(), teamIngressIPAllowlistUpdate{
		Enabled: true,
		Mode:    "shadow",
		Entries: []teamIngressIPAllowlistEntryUpdate{{CIDR: "203.0.113.0/24", Description: "Office"}},
	})
	if err != nil {
		t.Fatalf("update error: %v", err)
	}
	if attempts != 2 || len(bodies) != 2 || bodies[0] != bodies[1] || !got.Enabled {
		t.Fatalf("attempts=%d bodies=%q got=%#v", attempts, bodies, got)
	}
}

func TestTeamIngressIPAllowlistResourceCRUDAndDrift(t *testing.T) {
	mock := newTeamIngressIPAllowlistMock(t)
	defer mock.Close()

	res := &teamIngressIPAllowlistResource{client: mock.client()}

	// Create in shadow mode with two entries (one without description).
	plan := sampleTeamIngressModel(t, true, "shadow", true,
		teamIngressEntry{"203.0.113.0/24", "Office VPN"},
		teamIngressEntry{"2001:db8::/32", ""},
	)
	created := createTeamIngressAllowlist(t, res, plan)
	if created.ID.ValueString() != "default" || !created.Enabled.ValueBool() || created.Mode.ValueString() != "shadow" || created.OrganizationPolicyApplied.ValueBool() || !created.DeletionProtection.ValueBool() {
		t.Fatalf("created state = %#v", created)
	}
	if mock.putCount != 1 {
		t.Fatalf("putCount = %d, want 1", mock.putCount)
	}
	if mock.lastPutBody != `{"enabled":true,"mode":"shadow","entries":[{"cidr":"2001:db8::/32"},{"cidr":"203.0.113.0/24","description":"Office VPN"}]}` {
		t.Fatalf("create PUT body = %s", mock.lastPutBody)
	}

	// Read reflects remote drift and organizationPolicyApplied.
	mock.mu.Lock()
	mock.organizationPolicyApplied = true
	mock.state.Mode = "enforce"
	mock.state.Entries = []teamIngressIPAllowlistEntry{{CIDR: "203.0.113.0/24", Description: "Updated externally"}}
	mock.mu.Unlock()

	refreshed := readTeamIngressAllowlist(t, res, created)
	if refreshed.Mode.ValueString() != "enforce" || !refreshed.OrganizationPolicyApplied.ValueBool() {
		t.Fatalf("refreshed = %#v", refreshed)
	}
	gotEntries := teamIngressEntriesOf(t, refreshed)
	if len(gotEntries) != 1 || gotEntries["203.0.113.0/24"].Description.ValueString() != "Updated externally" {
		t.Fatalf("refreshed entries = %#v", gotEntries)
	}

	// Update while organization policy applies surfaces the 400 message and does not overwrite state.
	updatePlan := sampleTeamIngressModel(t, true, "enforce", true, teamIngressEntry{"203.0.113.0/24", "Office VPN"})
	var errResp resource.UpdateResponse
	errResp.State = teamIngressState(t, refreshed)
	res.Update(context.Background(), resource.UpdateRequest{Plan: teamIngressPlan(t, updatePlan), State: teamIngressState(t, refreshed)}, &errResp)
	if !errResp.Diagnostics.HasError() || !strings.Contains(errResp.Diagnostics[0].Detail(), "managed by its organization") {
		t.Fatalf("org policy update diagnostics = %v", errResp.Diagnostics)
	}

	// Clear org policy; update only deletion_protection skips PUT.
	mock.mu.Lock()
	mock.organizationPolicyApplied = false
	mock.mu.Unlock()
	refreshed = readTeamIngressAllowlist(t, res, refreshed)
	putsBefore := mock.putCount
	onlyProtectionPlan := refreshed
	onlyProtectionPlan.DeletionProtection = types.BoolValue(false)
	updatedProtection := updateTeamIngressAllowlist(t, res, onlyProtectionPlan, refreshed)
	if mock.putCount != putsBefore {
		t.Fatalf("deletion_protection-only update made %d PUTs, want 0", mock.putCount-putsBefore)
	}
	if updatedProtection.DeletionProtection.ValueBool() {
		t.Fatalf("deletion_protection = %v, want false", updatedProtection.DeletionProtection)
	}

	// Update to enforce mode with caller IP covered succeeds.
	enforcePlan := sampleTeamIngressModel(t, true, "enforce", false, teamIngressEntry{"203.0.113.0/24", "Office VPN"})
	enforced := updateTeamIngressAllowlist(t, res, enforcePlan, updatedProtection)
	if enforced.Mode.ValueString() != "enforce" || !enforced.Enabled.ValueBool() {
		t.Fatalf("enforced = %#v", enforced)
	}

	// Update to enforce mode excluding caller IP fails with self-lockout error.
	lockoutPlan := sampleTeamIngressModel(t, true, "enforce", false, teamIngressEntry{"198.51.100.0/24", "Other VPN"})
	var lockoutResp resource.UpdateResponse
	lockoutResp.State = teamIngressState(t, enforced)
	res.Update(context.Background(), resource.UpdateRequest{Plan: teamIngressPlan(t, lockoutPlan), State: teamIngressState(t, enforced)}, &lockoutResp)
	if !lockoutResp.Diagnostics.HasError() || !strings.Contains(lockoutResp.Diagnostics[0].Detail(), "203.0.113.10") {
		t.Fatalf("lockout diagnostics = %v", lockoutResp.Diagnostics)
	}

	// Concurrent update 409 adds refresh guidance.
	mock.mu.Lock()
	mock.conflictNextPut = true
	mock.mu.Unlock()
	var conflictResp resource.UpdateResponse
	conflictResp.State = teamIngressState(t, enforced)
	res.Update(context.Background(), resource.UpdateRequest{Plan: teamIngressPlan(t, sampleTeamIngressModel(t, true, "shadow", false, teamIngressEntry{"203.0.113.0/24", "Office VPN"})), State: teamIngressState(t, enforced)}, &conflictResp)
	if !conflictResp.Diagnostics.HasError() || !strings.Contains(conflictResp.Diagnostics[0].Detail(), "terraform plan") {
		t.Fatalf("409 diagnostics = %v", conflictResp.Diagnostics)
	}

	// Destroy when unprotected resets to disabled shadow with empty entries.
	var delResp resource.DeleteResponse
	res.Delete(context.Background(), resource.DeleteRequest{State: teamIngressState(t, enforced)}, &delResp)
	if delResp.Diagnostics.HasError() {
		t.Fatalf("Delete diagnostics: %v", delResp.Diagnostics)
	}
	if mock.lastPutBody != `{"enabled":false,"mode":"shadow","entries":[]}` {
		t.Fatalf("delete PUT body = %s", mock.lastPutBody)
	}
	if mock.state.Enabled || mock.state.Mode != "shadow" || len(mock.state.Entries) != 0 {
		t.Fatalf("server state after delete = %#v", mock.state)
	}
}

func TestTeamIngressIPAllowlistDeletionProtection(t *testing.T) {
	mock := newTeamIngressIPAllowlistMock(t)
	defer mock.Close()
	res := &teamIngressIPAllowlistResource{client: mock.client()}

	for name, protection := range map[string]types.Bool{
		"true": types.BoolValue(true),
		"null": types.BoolNull(),
	} {
		t.Run(name, func(t *testing.T) {
			state := sampleTeamIngressModel(t, true, "enforce", true, teamIngressEntry{"203.0.113.0/24", "Office"})
			state.DeletionProtection = protection

			// ModifyPlan refuses destroy plan.
			var planResp resource.ModifyPlanResponse
			planResp.Plan = nullTeamIngressPlan(t)
			res.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
				State: teamIngressState(t, state),
				Plan:  nullTeamIngressPlan(t),
			}, &planResp)
			if !planResp.Diagnostics.HasError() || !strings.Contains(planResp.Diagnostics[0].Detail(), "deletion_protection") {
				t.Fatalf("ModifyPlan destroy diagnostics = %v", planResp.Diagnostics)
			}

			// Delete refuses and makes no HTTP request.
			putsBefore := mock.putCount
			var delResp resource.DeleteResponse
			res.Delete(context.Background(), resource.DeleteRequest{State: teamIngressState(t, state)}, &delResp)
			if !delResp.Diagnostics.HasError() || !strings.Contains(delResp.Diagnostics[0].Detail(), "deletion_protection") {
				t.Fatalf("Delete diagnostics = %v", delResp.Diagnostics)
			}
			if mock.putCount != putsBefore {
				t.Fatalf("Delete made %d PUT requests while protected", mock.putCount-putsBefore)
			}
		})
	}
}

func TestTeamIngressIPAllowlistModifyPlanDefaultsAndZeroDrift(t *testing.T) {
	res := &teamIngressIPAllowlistResource{}
	ctx := context.Background()

	// Create plan defaults omitted description to "" and sets id = "default".
	cfgEntrySet, diags := types.SetValueFrom(ctx, teamIngressIPAllowlistEntryType, []teamIngressIPAllowlistEntryModel{
		{CIDR: types.StringValue("203.0.113.0/24"), Description: types.StringNull()},
	})
	if diags.HasError() {
		t.Fatalf("SetValueFrom: %v", diags)
	}
	cfgModel := teamIngressIPAllowlistModel{
		ID:                        types.StringNull(),
		Enabled:                   types.BoolValue(true),
		Mode:                      types.StringValue("shadow"),
		Entry:                     cfgEntrySet,
		OrganizationPolicyApplied: types.BoolNull(),
		DeletionProtection:        types.BoolNull(),
	}
	initialPlan := cfgModel
	initialPlan.ID = types.StringUnknown()
	initialPlan.OrganizationPolicyApplied = types.BoolUnknown()
	initialPlan.DeletionProtection = types.BoolValue(true)

	var createPlanResp resource.ModifyPlanResponse
	createPlanResp.Plan = teamIngressPlan(t, initialPlan)
	res.ModifyPlan(ctx, resource.ModifyPlanRequest{
		Config: teamIngressConfig(t, cfgModel),
		State:  nullTeamIngressState(t),
		Plan:   teamIngressPlan(t, initialPlan),
	}, &createPlanResp)
	if createPlanResp.Diagnostics.HasError() {
		t.Fatalf("create ModifyPlan diagnostics: %v", createPlanResp.Diagnostics)
	}
	var gotCreatePlan teamIngressIPAllowlistModel
	createPlanResp.Diagnostics.Append(createPlanResp.Plan.Get(ctx, &gotCreatePlan)...)
	if gotCreatePlan.ID.ValueString() != "default" || !gotCreatePlan.OrganizationPolicyApplied.IsUnknown() {
		t.Fatalf("create plan = %#v", gotCreatePlan)
	}
	entries := teamIngressEntriesOf(t, gotCreatePlan)
	if entries["203.0.113.0/24"].Description.IsNull() || entries["203.0.113.0/24"].Description.ValueString() != "" {
		t.Fatalf("defaulted description = %#v", entries["203.0.113.0/24"].Description)
	}

	// No-op plan against matching state preserves organization_policy_applied with zero drift.
	stored := sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"203.0.113.0/24", ""})
	stored.OrganizationPolicyApplied = types.BoolValue(false)
	var noopResp resource.ModifyPlanResponse
	noopResp.Plan = teamIngressPlan(t, initialPlan)
	res.ModifyPlan(ctx, resource.ModifyPlanRequest{
		Config: teamIngressConfig(t, cfgModel),
		State:  teamIngressState(t, stored),
		Plan:   teamIngressPlan(t, initialPlan),
	}, &noopResp)
	if noopResp.Diagnostics.HasError() {
		t.Fatalf("noop ModifyPlan diagnostics: %v", noopResp.Diagnostics)
	}
	var gotNoop teamIngressIPAllowlistModel
	noopResp.Diagnostics.Append(noopResp.Plan.Get(ctx, &gotNoop)...)
	if gotNoop.OrganizationPolicyApplied.IsUnknown() || gotNoop.OrganizationPolicyApplied.ValueBool() {
		t.Fatalf("noop OrganizationPolicyApplied = %#v, want false", gotNoop.OrganizationPolicyApplied)
	}
	if !gotNoop.Entry.Equal(stored.Entry) {
		t.Fatalf("noop Entry = %#v, want %#v", gotNoop.Entry, stored.Entry)
	}
}

func TestTeamIngressIPAllowlistImportState(t *testing.T) {
	mock := newTeamIngressIPAllowlistMock(t)
	defer mock.Close()
	mock.state = teamIngressIPAllowlist{
		Enabled: true,
		Mode:    "enforce",
		Entries: []teamIngressIPAllowlistEntry{{CIDR: "203.0.113.0/24", Description: "Office"}},
	}

	res := &teamIngressIPAllowlistResource{client: mock.client()}
	ctx := context.Background()

	// Rejects non-"default" import IDs.
	var badResp resource.ImportStateResponse
	badResp.State = nullTeamIngressState(t)
	res.ImportState(ctx, resource.ImportStateRequest{ID: "team_123"}, &badResp)
	if !badResp.Diagnostics.HasError() || !strings.Contains(badResp.Diagnostics[0].Detail(), `"default"`) {
		t.Fatalf("bad import diagnostics = %v", badResp.Diagnostics)
	}

	// Accepts "default", sets deletion_protection = true, and subsequent Read populates state.
	var okResp resource.ImportStateResponse
	okResp.State = nullTeamIngressState(t)
	res.ImportState(ctx, resource.ImportStateRequest{ID: "default"}, &okResp)
	if okResp.Diagnostics.HasError() {
		t.Fatalf("import diagnostics = %v", okResp.Diagnostics)
	}
	var imported teamIngressIPAllowlistModel
	okResp.Diagnostics.Append(okResp.State.Get(ctx, &imported)...)
	if imported.ID.ValueString() != "default" || !imported.DeletionProtection.ValueBool() {
		t.Fatalf("imported = %#v", imported)
	}

	read := readTeamIngressAllowlist(t, res, imported)
	if !read.Enabled.ValueBool() || read.Mode.ValueString() != "enforce" || len(teamIngressEntriesOf(t, read)) != 1 {
		t.Fatalf("post-import read = %#v", read)
	}
}

func TestTeamIngressIPAllowlistValidateConfig(t *testing.T) {
	res := &teamIngressIPAllowlistResource{}
	ctx := context.Background()

	validCases := map[string]teamIngressIPAllowlistModel{
		"empty shadow":       sampleTeamIngressModel(t, false, "shadow", true),
		"distinct spellings": sampleTeamIngressModel(t, true, "enforce", true, teamIngressEntry{"10.0.0.1/8", "A"}, teamIngressEntry{"10.0.0.0/8", "B"}),
		"ipv4 ipv6 single":   sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"203.0.113.7", "NAT"}, teamIngressEntry{"2001:db8::/32", ""}),
		"max description":    sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"203.0.113.0/24", strings.Repeat("a", 255)}),
	}
	for name, model := range validCases {
		t.Run("valid/"+name, func(t *testing.T) {
			var resp resource.ValidateConfigResponse
			res.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: teamIngressConfig(t, model)}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
		})
	}

	invalidCases := map[string]struct {
		model teamIngressIPAllowlistModel
		want  string
	}{
		"invalid mode":     {sampleTeamIngressModel(t, true, "block", true), `must be "shadow" or "enforce"`},
		"invalid cidr":     {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"not-a-cidr", ""}), "must be an IPv4 or IPv6"},
		"padded cidr":      {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{" 203.0.113.0/24", ""}), "leading or trailing spaces"},
		"ipv4 slash zero":  {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"0.0.0.0/0", ""}), "/0 ranges"},
		"ipv6 slash zero":  {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"::/0", ""}), "/0 ranges"},
		"ipv6 zone id":     {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"fe80::1%eth0", ""}), "must be an IPv4 or IPv6"},
		"duplicate cidr":   {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"203.0.113.0/24", "A"}, teamIngressEntry{"203.0.113.0/24", "B"}), "listed more than once"},
		"long description": {sampleTeamIngressModel(t, true, "shadow", true, teamIngressEntry{"203.0.113.0/24", strings.Repeat("a", 256)}), "at most 255 characters"},
	}
	for name, tc := range invalidCases {
		t.Run("invalid/"+name, func(t *testing.T) {
			var resp resource.ValidateConfigResponse
			res.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: teamIngressConfig(t, tc.model)}, &resp)
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Detail(), tc.want) {
				t.Fatalf("diagnostics = %v, want %q", resp.Diagnostics, tc.want)
			}
		})
	}

	// Over 1000 entries rejected.
	tooMany := make([]teamIngressEntry, 0, maxTeamIngressIPAllowlistEntries+1)
	for i := 0; i <= maxTeamIngressIPAllowlistEntries; i++ {
		tooMany = append(tooMany, teamIngressEntry{cidr: fmt.Sprintf("10.%d.%d.1/32", i/256, i%256)})
	}
	var overResp resource.ValidateConfigResponse
	res.ValidateConfig(ctx, resource.ValidateConfigRequest{
		Config: teamIngressConfig(t, sampleTeamIngressModel(t, true, "shadow", true, tooMany...)),
	}, &overResp)
	if !overResp.Diagnostics.HasError() || !strings.Contains(overResp.Diagnostics[0].Detail(), "at most 1000 entries") {
		t.Fatalf("over-limit diagnostics = %v", overResp.Diagnostics)
	}
}

func TestProviderConfigureTeamAPIKeyOnlyAndAdminEndpoint(t *testing.T) {
	t.Setenv(envToken, "")
	t.Setenv(envEndpoint, "")
	t.Setenv(envAdminEndpoint, "")
	t.Setenv(envTeamAPIKey, "")
	t.Setenv(envOrgAPIKey, "")

	p := New("test")()
	var schemaResp provider.SchemaResponse
	p.Schema(context.Background(), provider.SchemaRequest{}, &schemaResp)

	// No credentials fails.
	emptyCfg := tfsdk.Config{
		Schema: schemaResp.Schema,
		Raw: tftypes.NewValue(schemaResp.Schema.Type().TerraformType(context.Background()), map[string]tftypes.Value{
			"token":                tftypes.NewValue(tftypes.String, nil),
			"endpoint":             tftypes.NewValue(tftypes.String, nil),
			"admin_endpoint":       tftypes.NewValue(tftypes.String, nil),
			"team_api_key":         tftypes.NewValue(tftypes.String, nil),
			"organization_api_key": tftypes.NewValue(tftypes.String, nil),
		}),
	}
	var emptyResp provider.ConfigureResponse
	p.Configure(context.Background(), provider.ConfigureRequest{Config: emptyCfg}, &emptyResp)
	if !emptyResp.Diagnostics.HasError() {
		t.Fatal("expected error when no credentials are configured")
	}

	// team_api_key + admin_endpoint without token succeeds and routes Team Admin calls to admin_endpoint.
	mock := newTeamIngressIPAllowlistMock(t)
	defer mock.Close()

	teamOnlyCfg := tfsdk.Config{
		Schema: schemaResp.Schema,
		Raw: tftypes.NewValue(schemaResp.Schema.Type().TerraformType(context.Background()), map[string]tftypes.Value{
			"token":                tftypes.NewValue(tftypes.String, nil),
			"endpoint":             tftypes.NewValue(tftypes.String, nil),
			"admin_endpoint":       tftypes.NewValue(tftypes.String, mock.URL),
			"team_api_key":         tftypes.NewValue(tftypes.String, mock.expectedKey),
			"organization_api_key": tftypes.NewValue(tftypes.String, nil),
		}),
	}
	var okResp provider.ConfigureResponse
	p.Configure(context.Background(), provider.ConfigureRequest{Config: teamOnlyCfg}, &okResp)
	if okResp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", okResp.Diagnostics)
	}
	client, ok := okResp.ResourceData.(*apiClient)
	if !ok {
		t.Fatalf("ResourceData = %T, want *apiClient", okResp.ResourceData)
	}
	if _, err := client.getTeamIngressIPAllowlist(context.Background()); err != nil {
		t.Fatalf("getTeamIngressIPAllowlist via configured admin_endpoint failed: %v", err)
	}
	if _, err := client.getOriginRepo(context.Background(), "acme", "rocket"); err == nil || !strings.Contains(err.Error(), envToken) {
		t.Fatalf("Origin call without token error = %v, want token hint", err)
	}
}

func TestTeamIngressIPAllowlistLiveRead(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("set TF_ACC=1 with CURSOR_TEAM_API_KEY to run live Team Admin API check")
	}
	key := strings.TrimSpace(os.Getenv(envTeamAPIKey))
	if key == "" {
		t.Skipf("set %s to run live Team Admin API check", envTeamAPIKey)
	}
	client, err := newAPIClient(context.Background(), defaultEndpoint, "", "acc-test", adminKeys{
		baseURL: os.Getenv(envAdminEndpoint),
		team:    key,
	})
	if err != nil {
		t.Fatalf("newAPIClient: %v", err)
	}
	list, err := client.getTeamIngressIPAllowlist(context.Background())
	if err != nil {
		t.Fatalf("getTeamIngressIPAllowlist: %v", err)
	}
	if !isTeamIngressIPAllowlistMode(list.Mode) {
		t.Fatalf("unexpected mode %q", list.Mode)
	}
}

type teamIngressEntry struct {
	cidr        string
	description string
}

func teamIngressSchema(t *testing.T) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	NewTeamIngressIPAllowlistResource().Schema(context.Background(), resource.SchemaRequest{}, &resp)
	return resp.Schema
}

func sampleTeamIngressModel(t *testing.T, enabled bool, mode string, deletionProtection bool, entries ...teamIngressEntry) teamIngressIPAllowlistModel {
	t.Helper()
	models := make([]teamIngressIPAllowlistEntryModel, 0, len(entries))
	for _, entry := range entries {
		models = append(models, teamIngressIPAllowlistEntryModel{
			CIDR:        types.StringValue(entry.cidr),
			Description: types.StringValue(entry.description),
		})
	}
	set, diags := types.SetValueFrom(context.Background(), teamIngressIPAllowlistEntryType, models)
	if diags.HasError() {
		t.Fatalf("SetValueFrom: %v", diags)
	}
	return teamIngressIPAllowlistModel{
		ID:                        types.StringValue(teamIngressIPAllowlistSingletonID),
		Enabled:                   types.BoolValue(enabled),
		Mode:                      types.StringValue(mode),
		Entry:                     set,
		OrganizationPolicyApplied: types.BoolValue(false),
		DeletionProtection:        types.BoolValue(deletionProtection),
	}
}

func teamIngressState(t *testing.T, model teamIngressIPAllowlistModel) tfsdk.State {
	t.Helper()
	s := tfsdk.State{Schema: teamIngressSchema(t)}
	if diags := s.Set(context.Background(), model); diags.HasError() {
		t.Fatalf("state.Set: %v", diags)
	}
	return s
}

func teamIngressPlan(t *testing.T, model teamIngressIPAllowlistModel) tfsdk.Plan {
	t.Helper()
	p := tfsdk.Plan{Schema: teamIngressSchema(t)}
	if diags := p.Set(context.Background(), model); diags.HasError() {
		t.Fatalf("plan.Set: %v", diags)
	}
	return p
}

func teamIngressConfig(t *testing.T, model teamIngressIPAllowlistModel) tfsdk.Config {
	t.Helper()
	p := teamIngressPlan(t, model)
	return tfsdk.Config{Schema: p.Schema, Raw: p.Raw}
}

func nullTeamIngressState(t *testing.T) tfsdk.State {
	t.Helper()
	sch := teamIngressSchema(t)
	return tfsdk.State{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(context.Background()), nil)}
}

func nullTeamIngressPlan(t *testing.T) tfsdk.Plan {
	t.Helper()
	sch := teamIngressSchema(t)
	return tfsdk.Plan{Schema: sch, Raw: tftypes.NewValue(sch.Type().TerraformType(context.Background()), nil)}
}

func createTeamIngressAllowlist(t *testing.T, res *teamIngressIPAllowlistResource, plan teamIngressIPAllowlistModel) teamIngressIPAllowlistModel {
	t.Helper()
	var resp resource.CreateResponse
	resp.State = nullTeamIngressState(t)
	res.Create(context.Background(), resource.CreateRequest{Plan: teamIngressPlan(t, plan)}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	var out teamIngressIPAllowlistModel
	if diags := resp.State.Get(context.Background(), &out); diags.HasError() {
		t.Fatalf("State.Get: %v", diags)
	}
	return out
}

func readTeamIngressAllowlist(t *testing.T, res *teamIngressIPAllowlistResource, state teamIngressIPAllowlistModel) teamIngressIPAllowlistModel {
	t.Helper()
	var resp resource.ReadResponse
	resp.State = teamIngressState(t, state)
	res.Read(context.Background(), resource.ReadRequest{State: teamIngressState(t, state)}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	var out teamIngressIPAllowlistModel
	if diags := resp.State.Get(context.Background(), &out); diags.HasError() {
		t.Fatalf("State.Get: %v", diags)
	}
	return out
}

func updateTeamIngressAllowlist(t *testing.T, res *teamIngressIPAllowlistResource, plan, prior teamIngressIPAllowlistModel) teamIngressIPAllowlistModel {
	t.Helper()
	var resp resource.UpdateResponse
	resp.State = teamIngressState(t, prior)
	res.Update(context.Background(), resource.UpdateRequest{Plan: teamIngressPlan(t, plan), State: teamIngressState(t, prior)}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update diagnostics: %v", resp.Diagnostics)
	}
	var out teamIngressIPAllowlistModel
	if diags := resp.State.Get(context.Background(), &out); diags.HasError() {
		t.Fatalf("State.Get: %v", diags)
	}
	return out
}

func teamIngressEntriesOf(t *testing.T, model teamIngressIPAllowlistModel) map[string]teamIngressIPAllowlistEntryModel {
	t.Helper()
	entries, diags := teamIngressEntriesFromSet(context.Background(), model.Entry)
	if diags.HasError() {
		t.Fatalf("teamIngressEntriesFromSet: %v", diags)
	}
	out := make(map[string]teamIngressIPAllowlistEntryModel, len(entries))
	for _, entry := range entries {
		out[entry.CIDR.ValueString()] = entry
	}
	return out
}
