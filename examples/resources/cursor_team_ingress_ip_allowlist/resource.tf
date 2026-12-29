resource "cursor_team_ingress_ip_allowlist" "default" {
  enabled = true
  mode    = "enforce"

  entry {
    cidr        = "203.0.113.0/24"
    description = "Corporate VPN"
  }

  entry {
    cidr        = "198.51.100.7"
    description = "CI egress NAT"
  }

  entry {
    cidr = "2001:db8::/32"
  }
}
