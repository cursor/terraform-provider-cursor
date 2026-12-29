terraform {
  required_providers {
    cursor = {
      source  = "cursor/cursor"
      version = "~> 0.1"
    }
  }
}

provider "cursor" {
  # Required for Automations and Origin resources; omit when using only Team Admin API resources.
  # Or set the CURSOR_TOKEN environment variable.
  token = var.cursor_token

  # Required for cursor_team_ingress_ip_allowlist and Origin grants keyed by user_email or group_name.
  # Or set CURSOR_TEAM_API_KEY and CURSOR_ORGANIZATION_API_KEY.
  team_api_key         = var.cursor_team_api_key
  organization_api_key = var.cursor_organization_api_key
}
