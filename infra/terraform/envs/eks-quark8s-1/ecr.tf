variable "enable_ecr" {
  description = "Keep images in this account's ECR: a mirror of Substrate's, and repositories for your own builds of slipway's. Off: everything is pulled from ghcr.io."
  type        = bool
  default     = false
}

locals {
  # One repo per released image (k8s/substrate/README.md §5); ate-setup pulls <repo>/<name>:<tag>.
  substrate_images = [
    "ate-idp-server", "ateapi", "atecontroller", "atelet", "atenet", "ateworker-gvisor",
    "ateworker-microvm", "kubernetes-secrets", "objectstore-plugin", "podcertcontroller", "envoy-dataplane",
  ]

  # Keep workspace/agents available for existing digest-pinned workspaces.
  ecr_repos = !var.enable_ecr ? toset([]) : toset(concat(
    [for n in local.substrate_images : "substrate/${n}"],
    [for n in ["base", "agents", "sre", "frontend-dev", "backend-dev", "sre-ops"] : "workspace/${n}"],
    [for n in ["workspace-gateway", "bedrock-finops-proxy", "github-credential-provider"] : "platform/${n}"],
  ))
}

# All IMMUTABLE, including substrate/*: the mirror is a one-shot `crane copy` per tag and ate-setup pins by digest,
# so immutability protects the pin. The mirror script must skip tags that already exist (compare digests) instead of re-pushing.
# `just` adopts a repository that already exists (`_ecr-adopt`) instead of creating it again. This resource never
# deletes one: prevent_destroy blocks that, and a mutable repository is left for the operator to delete after a prompt.
resource "aws_ecr_repository" "this" {
  for_each             = local.ecr_repos
  name                 = each.key
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration { scan_on_push = true }

  # Pinned digests (the workspace images, the Substrate mirror) must survive; a rebuild would not reproduce them.
  lifecycle { prevent_destroy = true }
}

# Keep the newest 90 images per repo; use tag-prefix rules if substrate/* tags churn faster than 90 pushes.
# 90, not 30: workspace/base also holds the arm64 build of each IMAGE_VERSION (<version>-arm64, for local kind clusters), so it
# takes two pushes per version.
resource "aws_ecr_lifecycle_policy" "this" {
  for_each   = aws_ecr_repository.this
  repository = each.value.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last 90 images"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 90 }
      action       = { type = "expire" }
    }]
  })
}

# Terraform can forget an entire resource, so move the retired instance to a standalone address first.
moved {
  from = aws_ecr_repository.this["platform/gh-webhook-intake"]
  to   = aws_ecr_repository.retired_intake
}

# The intake image repo stays in ECR.
removed {
  from = aws_ecr_repository.retired_intake

  lifecycle {
    destroy = false
  }
}
