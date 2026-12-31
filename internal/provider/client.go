package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	connect "connectrpc.com/connect"
	v1connect "github.com/cursor/terraform-provider-cursor/internal/proto/v1/v1connect"
)

const userAgentPrefix = "terraform-provider-cursor/"

// Public Origin API. Independent of the Automations endpoint.
const defaultOriginAPIBase = "https://api.cursor.com/v1/origin"

type apiClient struct {
	automations v1connect.AutomationsServiceClient
	httpClient  httpDoer
	authHeader  string
	userAgent   string
	originBase  string
	adminBase   string
	teamAPIKey  string
	orgAPIKey   string
}

// Admin API settings are optional; Team Admin resources and grant email/group resolution use them.
type adminKeys struct {
	baseURL      string
	team         string
	organization string
}

func newAPIClient(ctx context.Context, endpoint string, token string, version string, admin adminKeys) (*apiClient, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("endpoint is required")
	}
	// Retries wrap http.Client so its Timeout bounds each attempt, not the waits between them.
	httpClient := newRetryClient(&http.Client{Timeout: 30 * time.Second})

	// If the token is a raw API key, exchange it for a session token before
	// building the Connect client.
	bearerToken, err := resolveToken(ctx, httpClient, endpoint, token)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange API key for session token: %w", err)
	}

	interceptors := []connect.Interceptor{
		userAgentInterceptor(version),
	}
	authHeader := formatAuthHeader(bearerToken)
	if authHeader != "" {
		interceptors = append(interceptors, authInterceptor(authHeader))
	} else {
		interceptors = append(interceptors, missingAuthInterceptor())
	}

	client := v1connect.NewAutomationsServiceClient(
		httpClient,
		endpoint,
		connect.WithInterceptors(interceptors...),
	)

	adminBase := strings.TrimRight(strings.TrimSpace(admin.baseURL), "/")
	if adminBase == "" {
		adminBase = defaultAdminAPIBase
	}

	return &apiClient{
		automations: client,
		httpClient:  httpClient,
		authHeader:  authHeader,
		userAgent:   userAgentPrefix + strings.TrimSpace(version),
		originBase:  defaultOriginAPIBase,
		adminBase:   adminBase,
		teamAPIKey:  strings.TrimSpace(admin.team),
		orgAPIKey:   strings.TrimSpace(admin.organization),
	}, nil
}

// isAPIKey returns true when the token looks like a raw Cursor user API key
// that must be exchanged before use.
func isAPIKey(token string) bool {
	trimmed := strings.TrimSpace(token)
	return strings.HasPrefix(trimmed, "key_") || strings.HasPrefix(trimmed, "crsr_") || strings.HasPrefix(trimmed, "grok_")
}

// exchangeResponse is the JSON body returned by /auth/exchange_user_api_key.
type exchangeResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

// resolveToken returns a bearer token suitable for the Authorization header.
// If the supplied token is a raw API key (key_, crsr_, or grok_ prefix), it is
// exchanged via the /auth/exchange_user_api_key endpoint first. Otherwise the
// token is returned as-is.
func resolveToken(ctx context.Context, httpClient httpDoer, endpoint string, token string) (string, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return trimmed, nil
	}
	if !isAPIKey(trimmed) {
		return trimmed, nil
	}

	url := strings.TrimRight(endpoint, "/") + "/auth/exchange_user_api_key"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", fmt.Errorf("building exchange request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+trimmed)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("calling exchange endpoint: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading exchange response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("exchange endpoint returned HTTP %d: %s", resp.StatusCode, string(body))
	}

	var result exchangeResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("decoding exchange response: %w", err)
	}
	accessToken := strings.TrimSpace(result.AccessToken)
	if accessToken == "" {
		return "", fmt.Errorf("exchange endpoint returned empty access token")
	}

	return accessToken, nil
}

func formatAuthHeader(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "bearer ") {
		return trimmed
	}
	return "Bearer " + trimmed
}

func authInterceptor(value string) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", value)
			return next(ctx, req)
		}
	})
}

func missingAuthInterceptor() connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			return nil, connect.NewError(
				connect.CodeUnauthenticated,
				fmt.Errorf("provider token is required for Automations API requests; set the provider token attribute or %s", envToken),
			)
		}
	})
}

func userAgentInterceptor(version string) connect.Interceptor {
	agent := userAgentPrefix + strings.TrimSpace(version)
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("User-Agent", agent)
			return next(ctx, req)
		}
	})
}
