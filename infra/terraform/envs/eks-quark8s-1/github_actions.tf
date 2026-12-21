# This role grants the external image build workflow temporary ECR access through GitHub Actions OIDC.
# This repository's workflows publish to GHCR, so it only exists with enable_ecr.
# The token.actions.githubusercontent.com provider already exists in the account (not created by this repo; other
# repos may use it), so it is looked up, not managed.

variable "github_owner" {
  type        = string
  default     = ""
  description = "GitHub user or organization login embedded in the image-build OIDC subject. Leave empty, with the other three github_* variables, to skip the ECR push role."
}

variable "github_owner_id" {
  type        = string
  default     = ""
  description = "That owner's numeric ID (repository_owner_id). Leave empty, with the other three github_* variables, to skip the ECR push role."
}

variable "github_repo_name" {
  type        = string
  default     = ""
  description = "Name of the repo trusted to push workspace images. Leave empty, with the other three github_* variables, to skip the ECR push role."
}

variable "github_repo_id" {
  type        = string
  default     = ""
  description = "That repo's numeric ID (repository_id). Leave empty, with the other three github_* variables, to skip the ECR push role."
}

locals {
  # All four identify one repo. A partial set would trust a subject that does not name a real repository.
  github_repo_named = var.github_owner != "" && var.github_owner_id != "" && var.github_repo_name != "" && var.github_repo_id != ""
  github_image_push = local.github_repo_named && var.enable_ecr
}

check "github_image_push_complete" {
  assert {
    condition     = local.github_repo_named || (var.github_owner == "" && var.github_owner_id == "" && var.github_repo_name == "" && var.github_repo_id == "")
    error_message = "Set github_owner, github_owner_id, github_repo_name, and github_repo_id together, or leave all four empty to skip the ECR push role."
  }
}

data "aws_iam_openid_connect_provider" "github" {
  count = local.github_image_push ? 1 : 0
  url   = "https://token.actions.githubusercontent.com"
}

data "aws_iam_policy_document" "github_images_trust" {
  count = local.github_image_push ? 1 : 0
  statement {
    actions = ["sts:AssumeRoleWithWebIdentity"]
    principals {
      type        = "Federated"
      identifiers = [data.aws_iam_openid_connect_provider.github[0].arn]
    }
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }
    # Trust branch workflows from the designated image repository, including manual runs from feature branches.
    # The repo uses GitHub's immutable OIDC subject (owner@id/repo@id), so a renamed or re-created repo can't match.
    # `gh api repos/OWNER/REPO --jq '{owner:.owner.login, owner_id:.owner.id, repo:.name, repo_id:.id}'` prints them.
    condition {
      test     = "StringLike"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:${var.github_owner}@${var.github_owner_id}/${var.github_repo_name}@${var.github_repo_id}:ref:refs/heads/*"]
    }
  }
}

moved {
  from = aws_iam_role.github_images
  to   = aws_iam_role.github_images[0]
}

resource "aws_iam_role" "github_images" {
  count                = local.github_image_push ? 1 : 0
  name                 = "${var.cluster_name}-github-images"
  assume_role_policy   = data.aws_iam_policy_document.github_images_trust[0].json
  max_session_duration = 7200 # base build + smoke test + push
}

data "aws_iam_policy_document" "github_images" {
  count = local.github_image_push ? 1 : 0
  statement {
    sid       = "EcrLogin"
    actions   = ["ecr:GetAuthorizationToken"]
    resources = ["*"]
  }
  statement {
    sid = "PushWorkspaceImages"
    actions = [
      "ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:CompleteLayerUpload", "ecr:DescribeImages",
      "ecr:GetDownloadUrlForLayer", "ecr:InitiateLayerUpload", "ecr:PutImage", "ecr:UploadLayerPart",
    ]
    resources = [for k, r in aws_ecr_repository.this : r.arn if startswith(k, "workspace/")]
  }
}

moved {
  from = aws_iam_role_policy.github_images
  to   = aws_iam_role_policy.github_images[0]
}

resource "aws_iam_role_policy" "github_images" {
  count  = local.github_image_push ? 1 : 0
  role   = aws_iam_role.github_images[0].id
  policy = data.aws_iam_policy_document.github_images[0].json
}

output "github_images_role_arn" {
  value = one(aws_iam_role.github_images[*].arn)
}
