# Copy to <name>.local.auto.tfvars in this directory (git ignores it), or keep it elsewhere and set TF_VARS to its path.
cluster_name    = "eks-quark8s-1"
platform_domain = "quark8s.example.com"
dns_zone_id     = "REPLACE_WITH_ROUTE53_ZONE_ID"

teams = {
  acme   = { hostname = "acme.quark8s.example.com" }
  globex = { hostname = "globex.quark8s.example.com" } # bedrock = true needs enable_bedrock
}

# substrate_database = "bundled" # cheaper than RDS, but no backups and no `just sleep`
# enable_bedrock     = true
# enable_ecr         = true      # mirror Substrate's images instead of pulling them from ghcr.io

# Optional: let a read-only security scanner reach the API from fixed /32 addresses. Empty by default (private only).
# Keep the real addresses in the .local file, not in a committed one. 203.0.113.10 is a documentation address.
# api_public_cidrs = ["203.0.113.10/32"]
