# Bedrock for the teams that ask for it (charts/slipway-bedrock): the proxy's role, the role it signs each call with, and the
# prompt-log bucket. Off by default.
variable "enable_bedrock" {
  description = "Provision Bedrock application inference profile lookups, FinOps proxy IAM/invoker roles, prompt-log bucket, and optional Bedrock budget. Then set bedrock = true for each team in var.teams."
  type        = bool
  default     = false
}

locals {
  prompt_log_bucket        = "${var.cluster_name}-prompt-logs-${local.account_id}"
  bedrock_profiles_enabled = var.enable_bedrock
}

# Prompt and response bodies for our users only (account-wide Bedrock invocation logging stays off).
moved {
  from = aws_s3_bucket.prompt_logs
  to   = aws_s3_bucket.prompt_logs[0]
}

resource "aws_s3_bucket" "prompt_logs" {
  count  = var.enable_bedrock ? 1 : 0
  bucket = local.prompt_log_bucket

  lifecycle { prevent_destroy = true }
}

moved {
  from = aws_s3_bucket_ownership_controls.prompt_logs
  to   = aws_s3_bucket_ownership_controls.prompt_logs[0]
}

resource "aws_s3_bucket_ownership_controls" "prompt_logs" {
  count  = var.enable_bedrock ? 1 : 0
  bucket = aws_s3_bucket.prompt_logs[0].id
  rule { object_ownership = "BucketOwnerEnforced" }
}

moved {
  from = aws_s3_bucket_public_access_block.prompt_logs
  to   = aws_s3_bucket_public_access_block.prompt_logs[0]
}

resource "aws_s3_bucket_public_access_block" "prompt_logs" {
  count                   = var.enable_bedrock ? 1 : 0
  bucket                  = aws_s3_bucket.prompt_logs[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

moved {
  from = aws_s3_bucket_server_side_encryption_configuration.prompt_logs
  to   = aws_s3_bucket_server_side_encryption_configuration.prompt_logs[0]
}

resource "aws_s3_bucket_server_side_encryption_configuration" "prompt_logs" {
  count  = var.enable_bedrock ? 1 : 0
  bucket = aws_s3_bucket.prompt_logs[0].id
  rule {
    bucket_key_enabled = true
    apply_server_side_encryption_by_default {
      sse_algorithm     = "aws:kms"
      kms_master_key_id = aws_kms_key.substrate.arn
    }
  }
}

# Unversioned on purpose, so the 90-day expiration really deletes the prompts.
moved {
  from = aws_s3_bucket_lifecycle_configuration.prompt_logs
  to   = aws_s3_bucket_lifecycle_configuration.prompt_logs[0]
}

resource "aws_s3_bucket_lifecycle_configuration" "prompt_logs" {
  count  = var.enable_bedrock ? 1 : 0
  bucket = aws_s3_bucket.prompt_logs[0].id
  rule {
    id     = "expire-90d"
    status = "Enabled"
    filter {}
    expiration { days = 90 }
    abort_incomplete_multipart_upload { days_after_initiation = 1 }
  }
}

data "aws_iam_policy_document" "prompt_logs_tls_only" {
  count = var.enable_bedrock ? 1 : 0
  statement {
    sid       = "DenyInsecureTransport"
    effect    = "Deny"
    actions   = ["s3:*"]
    resources = [aws_s3_bucket.prompt_logs[0].arn, "${aws_s3_bucket.prompt_logs[0].arn}/*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "Bool"
      variable = "aws:SecureTransport"
      values   = ["false"]
    }
  }
}

moved {
  from = aws_s3_bucket_policy.prompt_logs
  to   = aws_s3_bucket_policy.prompt_logs[0]
}

resource "aws_s3_bucket_policy" "prompt_logs" {
  count      = var.enable_bedrock ? 1 : 0
  bucket     = aws_s3_bucket.prompt_logs[0].id
  policy     = data.aws_iam_policy_document.prompt_logs_tls_only[0].json
  depends_on = [aws_s3_bucket_public_access_block.prompt_logs]
}

moved {
  from = aws_iam_role.finops_proxy
  to   = aws_iam_role.finops_proxy[0]
}

resource "aws_iam_role" "finops_proxy" {
  count              = var.enable_bedrock ? 1 : 0
  name               = "${var.cluster_name}-bedrock-finops-proxy"
  assume_role_policy = data.aws_iam_policy_document.pod_identity_trust.json
}

# One role for every team's proxy: each may only assume the invoker role and add prompt logs, which none can read.
resource "aws_eks_pod_identity_association" "finops_proxy" {
  for_each        = toset([for id in local.bedrock_teams : id if !var.hibernate])
  cluster_name    = module.eks[0].cluster_name
  namespace       = "slipway-${each.key}"
  service_account = "bedrock-finops-proxy"
  role_arn        = aws_iam_role.finops_proxy[0].arn
}

# The proxy signs each Bedrock call as a per-user session of this role (session name and tag user-id=<team>-u-<user>), so CUR 2.0
# attributes cost by caller (line_item_iam_principal, iamPrincipal/user-id). Only the proxy role may assume it, and
# only with the tag set.
data "aws_iam_policy_document" "bedrock_invoker_trust" {
  count = var.enable_bedrock ? 1 : 0
  statement {
    actions = ["sts:AssumeRole", "sts:TagSession"]
    principals {
      type        = "AWS"
      identifiers = [aws_iam_role.finops_proxy[0].arn]
    }
    condition {
      test     = "Null"
      variable = "aws:RequestTag/user-id"
      values   = ["false"]
    }
  }
}

moved {
  from = aws_iam_role.bedrock_invoker
  to   = aws_iam_role.bedrock_invoker[0]
}

resource "aws_iam_role" "bedrock_invoker" {
  count                = var.enable_bedrock ? 1 : 0
  name                 = "${var.cluster_name}-bedrock-invoker"
  assume_role_policy   = data.aws_iam_policy_document.bedrock_invoker_trust[0].json
  max_session_duration = 3600
  # Allow destroy to succeed even if the AWS Budgets hard-stop action attached bedrock_stop out of band.
  force_detach_policies = true
}

data "aws_iam_policy_document" "bedrock_invoker" {
  count = var.enable_bedrock ? 1 : 0
  statement {
    sid       = "InvokeViaApplicationProfiles"
    actions   = ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream", "bedrock:CountTokens"]
    resources = values(local.bedrock_app_profiles)
  }
  statement {
    sid       = "RoutedFoundationModels"
    actions   = ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream", "bedrock:CountTokens"]
    resources = local.bedrock_model_arns
    condition {
      test     = "StringEquals"
      variable = "bedrock:InferenceProfileArn"
      values   = values(local.bedrock_app_profiles)
    }
  }
}

moved {
  from = aws_iam_role_policy.bedrock_invoker
  to   = aws_iam_role_policy.bedrock_invoker[0]
}

resource "aws_iam_role_policy" "bedrock_invoker" {
  count  = var.enable_bedrock ? 1 : 0
  name   = "bedrock-via-application-profiles"
  role   = aws_iam_role.bedrock_invoker[0].name
  policy = data.aws_iam_policy_document.bedrock_invoker[0].json

  lifecycle {
    precondition {
      condition     = alltrue([for a in values(local.bedrock_app_profiles) : a != null])
      error_message = "Missing Bedrock application inference profile(s); run scripts/aws-create-inference-profiles.py (AGENTS.md)."
    }
  }
}

data "aws_iam_policy_document" "finops_proxy" {
  count = var.enable_bedrock ? 1 : 0
  statement {
    sid       = "AssumeInvokerPerUser"
    actions   = ["sts:AssumeRole", "sts:TagSession"]
    resources = [aws_iam_role.bedrock_invoker[0].arn]
  }
  statement {
    sid       = "WritePromptLogs"
    actions   = ["s3:PutObject"]
    resources = ["${aws_s3_bucket.prompt_logs[0].arn}/prompts/*"]
  }
  statement {
    sid       = "EncryptPromptLogs"
    actions   = ["kms:GenerateDataKey"]
    resources = [aws_kms_key.substrate.arn]
    condition {
      test     = "StringEquals"
      variable = "kms:ViaService"
      values   = ["s3.${var.region}.amazonaws.com"]
    }
  }
}

moved {
  from = aws_iam_role_policy.finops_proxy
  to   = aws_iam_role_policy.finops_proxy[0]
}

resource "aws_iam_role_policy" "finops_proxy" {
  count  = var.enable_bedrock ? 1 : 0
  name   = "bedrock-promptlogs"
  role   = aws_iam_role.finops_proxy[0].name
  policy = data.aws_iam_policy_document.finops_proxy[0].json
}

output "enable_bedrock" {
  value = var.enable_bedrock
}

output "finops_prompt_log_bucket" {
  value = one(aws_s3_bucket.prompt_logs[*].bucket)
}

# Proxy MODEL_PROFILES: {"claude-sonnet-5-5": "<application inference profile ARN>", ...}
output "bedrock_model_profiles" {
  value = local.bedrock_app_profiles
}

output "finops_proxy_role_arn" {
  value = one(aws_iam_role.finops_proxy[*].arn)
}

# Proxy BEDROCK_INVOKER_ROLE_ARN
output "bedrock_invoker_role_arn" {
  value = one(aws_iam_role.bedrock_invoker[*].arn)
}
