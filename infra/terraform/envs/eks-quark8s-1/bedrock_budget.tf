# Cloud-side Bedrock spend circuit breaker (opt-in via bedrock_monthly_budget_usd).
#
# bedrock-finops-proxy enforces per-user daily limits in each team's database; this AWS Budgets action is the independent
# account-level backstop in case of a metering bug or runaway loop. At 100% actual monthly spend, AWS Budgets
# automatically attaches a standalone Deny bedrock:InvokeModel* policy to the bedrock_invoker role.
#
# The stop policy is deliberately NOT attached by Terraform so subsequent `terraform apply` runs never detach
# an active kill switch; operators detach it manually after investigating.

variable "bedrock_monthly_budget_usd" {
  description = "Optional monthly USD cap for Bedrock spend. When set, creates an AWS Budget that alerts at 50/80/100% and automatically attaches a Deny bedrock:InvokeModel* policy to the bedrock_invoker role at 100% actual spend."
  type        = number
  default     = null

  validation {
    condition     = var.bedrock_monthly_budget_usd == null ? true : var.bedrock_monthly_budget_usd > 0
    error_message = "bedrock_monthly_budget_usd must be null or greater than 0."
  }
}

variable "bedrock_budget_alert_email" {
  description = "Email address notified by the Bedrock monthly budget and hard-stop action. Required when bedrock_monthly_budget_usd is set."
  type        = string
  default     = ""
}

variable "bedrock_budget_services" {
  description = "AWS Cost Explorer service names tracked by the Bedrock budget when bedrock_budget_cost_tag is null."
  type        = list(string)
  default     = ["Amazon Bedrock", "Claude (Amazon Bedrock Edition)"]
}

variable "bedrock_budget_cost_tag" {
  description = "Optional activated AWS cost-allocation tag ({ key, value }) to filter the Bedrock budget instead of service names."
  type = object({
    key   = string
    value = string
  })
  default = null
}

locals {
  bedrock_budget_enabled = var.enable_bedrock && var.bedrock_monthly_budget_usd != null
  bedrock_budget_name    = "${var.cluster_name}-bedrock"
  bedrock_stop_name      = "${var.cluster_name}-bedrock-stop"
  bedrock_action_name    = "${var.cluster_name}-bedrock-budget-action"

  # Composed ARNs stay known at plan time so tests/security.tftest.hcl can assert exact IAM bindings offline.
  bedrock_iam_prefix         = "arn:aws:iam::${local.account_id}"
  bedrock_invoker_role_name  = "${var.cluster_name}-bedrock-invoker"
  bedrock_invoker_role_arn   = "${local.bedrock_iam_prefix}:role/${local.bedrock_invoker_role_name}"
  bedrock_stop_policy_arn    = "${local.bedrock_iam_prefix}:policy/${local.bedrock_stop_name}"
  bedrock_budget_action_arn  = "${local.bedrock_iam_prefix}:role/${local.bedrock_action_name}"
  bedrock_budget_arn         = "arn:aws:budgets::${local.account_id}:budget/${local.bedrock_budget_name}"
  bedrock_budget_source_arns = [local.bedrock_budget_arn, "${local.bedrock_budget_arn}/action/*"]

  bedrock_budget_notifications = [
    { threshold = 50, type = "ACTUAL" },
    { threshold = 80, type = "ACTUAL" },
    { threshold = 100, type = "ACTUAL" },
    { threshold = 100, type = "FORECASTED" },
  ]
}

# Standalone Deny policy attached ONLY by the AWS Budgets action (never by Terraform).
resource "aws_iam_policy" "bedrock_stop" {
  count = local.bedrock_budget_enabled ? 1 : 0

  name        = local.bedrock_stop_name
  description = "Emergency Bedrock kill switch attached automatically by AWS Budgets at 100% actual spend."
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid      = "StopBedrockInvocation"
      Effect   = "Deny"
      Action   = "bedrock:InvokeModel*"
      Resource = "*"
    }]
  })
}

# Role assumed exclusively by AWS Budgets for this specific budget and account.
resource "aws_iam_role" "bedrock_budget_action" {
  count = local.bedrock_budget_enabled ? 1 : 0

  name = local.bedrock_action_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AssumeByBudgetsOnly"
      Effect    = "Allow"
      Principal = { Service = "budgets.amazonaws.com" }
      Action    = "sts:AssumeRole"
      Condition = {
        StringEquals = { "aws:SourceAccount" = local.account_id }
        ArnLike      = { "aws:SourceArn" = local.bedrock_budget_source_arns }
      }
    }]
  })
}

# Least-privilege: may only attach/detach the single bedrock_stop policy on the single bedrock_invoker role.
resource "aws_iam_role_policy" "bedrock_budget_action" {
  count = local.bedrock_budget_enabled ? 1 : 0

  name = "attach-bedrock-stop-only"
  role = aws_iam_role.bedrock_budget_action[0].name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AttachAndDetachStopPolicyOnInvokerOnly"
      Effect    = "Allow"
      Action    = ["iam:AttachRolePolicy", "iam:DetachRolePolicy"]
      Resource  = local.bedrock_invoker_role_arn
      Condition = { ArnEquals = { "iam:PolicyARN" = local.bedrock_stop_policy_arn } }
    }]
  })
}

resource "aws_budgets_budget" "bedrock" {
  count = local.bedrock_budget_enabled ? 1 : 0

  name         = local.bedrock_budget_name
  budget_type  = "COST"
  time_unit    = "MONTHLY"
  limit_amount = format("%.1f", var.bedrock_monthly_budget_usd)
  limit_unit   = "USD"
  metrics      = ["UnblendedCost"]

  filter_expression {
    dynamic "dimensions" {
      for_each = var.bedrock_budget_cost_tag == null ? [1] : []
      content {
        key           = "SERVICE"
        values        = var.bedrock_budget_services
        match_options = ["EQUALS"]
      }
    }
    dynamic "tags" {
      for_each = var.bedrock_budget_cost_tag == null ? [] : [var.bedrock_budget_cost_tag]
      content {
        key           = tags.value.key
        values        = [tags.value.value]
        match_options = ["EQUALS"]
      }
    }
  }

  dynamic "notification" {
    for_each = local.bedrock_budget_notifications
    content {
      comparison_operator        = "GREATER_THAN"
      threshold                  = notification.value.threshold
      threshold_type             = "PERCENTAGE"
      notification_type          = notification.value.type
      subscriber_email_addresses = [var.bedrock_budget_alert_email]
    }
  }

  lifecycle {
    precondition {
      condition     = trimspace(var.bedrock_budget_alert_email) != ""
      error_message = "bedrock_budget_alert_email must be set when bedrock_monthly_budget_usd is configured."
    }
  }
}

resource "aws_budgets_budget_action" "bedrock_stop" {
  count = local.bedrock_budget_enabled ? 1 : 0

  budget_name        = aws_budgets_budget.bedrock[0].name
  action_type        = "APPLY_IAM_POLICY"
  approval_model     = "AUTOMATIC"
  notification_type  = "ACTUAL"
  execution_role_arn = local.bedrock_budget_action_arn

  action_threshold {
    action_threshold_type  = "PERCENTAGE"
    action_threshold_value = 100
  }

  definition {
    iam_action_definition {
      policy_arn = local.bedrock_stop_policy_arn
      roles      = [local.bedrock_invoker_role_name]
    }
  }

  subscriber {
    subscription_type = "EMAIL"
    address           = var.bedrock_budget_alert_email
  }

  depends_on = [
    aws_iam_policy.bedrock_stop,
    aws_iam_role.bedrock_invoker,
    aws_iam_role.bedrock_budget_action,
    aws_iam_role_policy.bedrock_budget_action,
  ]
}
