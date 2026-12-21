# Offline security-policy tests for eks-quark8s-1 (no AWS credentials required).
# Asserts IAM trust/condition invariants, private EKS/bastion posture (and that the public API CIDR list refuses wide ranges), prompt-log bucket protections,
# and the opt-in AWS Budgets Bedrock hard-stop kill switch.

mock_provider "aws" {
  override_during = plan

  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_lbs" {
    defaults = { arns = [] }
  }
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
  mock_data "aws_bedrock_inference_profiles" {
    defaults = {
      inference_profile_summaries = [
        {
          inference_profile_name = "anthropic-claude-sonnet-5-5-engineering-quark8s-t4"
          inference_profile_arn  = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/sonnet"
        },
        {
          inference_profile_name = "anthropic-claude-opus-5-5-engineering-quark8s-t4"
          inference_profile_arn  = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/opus"
        },
        {
          inference_profile_name = "anthropic-claude-haiku-5-5-engineering-quark8s-t4"
          inference_profile_arn  = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/haiku"
        }
      ]
    }
  }
  mock_resource "aws_acm_certificate" {
    defaults = { domain_validation_options = [] }
  }
  mock_resource "aws_kms_key" {
    defaults = { arn = "arn:aws:kms:us-east-1:123456789012:key/12345678-1234-1234-1234-123456789012" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::123456789012:role/mock-role" }
  }
  mock_resource "aws_s3_bucket" {
    defaults = {
      id  = "eks-quark8s-1-prompt-logs-123456789012"
      arn = "arn:aws:s3:::eks-quark8s-1-prompt-logs-123456789012"
    }
  }
}

override_module {
  target = module.eks
  outputs = {
    cluster_name              = "eks-quark8s-1"
    cluster_security_group_id = "sg-0123456789abcdef0"
    node_security_group_id    = "sg-0123456789abcdef1"
    eks_managed_node_groups   = {}
  }
}

override_module {
  target = module.vpc
  outputs = {
    vpc_id                  = "vpc-1234567890abcdef0"
    vpc_cidr_block          = "10.42.0.0/16"
    private_subnets         = ["subnet-1", "subnet-2", "subnet-3"]
    private_route_table_ids = ["rtb-1"]
  }
}

override_module {
  target = module.aws_lb_controller_pod_identity
  outputs = {
    iam_role_arn = "arn:aws:iam::123456789012:role/eks-quark8s-1-aws-lb-controller"
  }
}

override_module {
  target = module.ebs_csi_pod_identity
  outputs = {
    iam_role_arn = "arn:aws:iam::123456789012:role/eks-quark8s-1-ebs-csi"
  }
}

variables {
  dns_zone_id     = "Z123456789"
  platform_domain = "example.com"
  teams = {
    acme   = { hostname = "acme.example.com" }
    globex = { hostname = "globex.example.com" }
  }
  enable_ecr       = true
  github_owner     = "example-org"
  github_owner_id  = "12345678"
  github_repo_name = "quark8s"
  github_repo_id   = "87654321"
}

run "default_security_invariants" {
  command = plan

  assert {
    condition     = !aws_instance.bastion[0].associate_public_ip_address && aws_instance.bastion[0].metadata_options[0].http_tokens == "required" && aws_instance.bastion[0].metadata_options[0].http_put_response_hop_limit == 1
    error_message = "Bastion must be private with IMDSv2 required and hop limit 1."
  }

  assert {
    condition     = length(aws_iam_role.bedrock_invoker) == 0 && length(aws_iam_role.finops_proxy) == 0 && length(aws_s3_bucket.prompt_logs) == 0 && length(output.bedrock_model_profiles) == 0
    error_message = "Bedrock IAM, prompt-log bucket, and inference profile lookups must stay disabled when enable_bedrock is false."
  }

  assert {
    condition     = length(aws_budgets_budget.bedrock) == 0 && length(aws_budgets_budget_action.bedrock_stop) == 0 && length(aws_iam_policy.bedrock_stop) == 0
    error_message = "Bedrock budget hard-stop resources must stay disabled when enable_bedrock is false."
  }

  assert {
    condition     = !local.eks_endpoint_public_access && local.eks_endpoint_public_access_cidrs == null
    error_message = "EKS API endpoint must remain private-only (with null public CIDRs) when api_public_cidrs is empty."
  }
}

run "bedrock_enabled_security_invariants" {
  command = plan

  variables {
    enable_bedrock = true
  }

  assert {
    condition     = aws_iam_role.bedrock_invoker[0].max_session_duration == 3600 && aws_iam_role.bedrock_invoker[0].force_detach_policies == true
    error_message = "bedrock_invoker must cap session duration at 1h and allow detaching emergency stop policies on destroy."
  }

  assert {
    condition     = length(output.bedrock_model_profiles) == 3
    error_message = "All three Bedrock application inference profiles must resolve."
  }

  assert {
    condition     = aws_s3_bucket_public_access_block.prompt_logs[0].block_public_acls && aws_s3_bucket_public_access_block.prompt_logs[0].block_public_policy && aws_s3_bucket_public_access_block.prompt_logs[0].ignore_public_acls && aws_s3_bucket_public_access_block.prompt_logs[0].restrict_public_buckets
    error_message = "Prompt log bucket must block all public access."
  }

  assert {
    condition     = length(aws_budgets_budget.bedrock) == 0 && length(aws_budgets_budget_action.bedrock_stop) == 0 && length(aws_iam_policy.bedrock_stop) == 0
    error_message = "Bedrock budget hard-stop resources must stay disabled when bedrock_monthly_budget_usd is null."
  }
}

run "bedrock_budget_hard_stop_is_least_privilege" {
  command = plan

  variables {
    enable_bedrock             = true
    bedrock_monthly_budget_usd = 500
    bedrock_budget_alert_email = "finops@example.com"
  }

  assert {
    condition     = length(aws_budgets_budget.bedrock) == 1 && aws_budgets_budget.bedrock[0].limit_amount == "500.0"
    error_message = "Monthly Bedrock budget must be configured at 500.0 USD."
  }

  assert {
    condition = (
      jsondecode(aws_iam_policy.bedrock_stop[0].policy).Statement[0].Effect == "Deny" &&
      jsondecode(aws_iam_policy.bedrock_stop[0].policy).Statement[0].Action == "bedrock:InvokeModel*" &&
      jsondecode(aws_iam_policy.bedrock_stop[0].policy).Statement[0].Resource == "*"
    )
    error_message = "Emergency stop policy must explicitly Deny bedrock:InvokeModel* on *."
  }

  assert {
    condition = (
      jsondecode(aws_iam_role.bedrock_budget_action[0].assume_role_policy).Statement[0].Principal.Service == "budgets.amazonaws.com" &&
      jsondecode(aws_iam_role.bedrock_budget_action[0].assume_role_policy).Statement[0].Condition.StringEquals["aws:SourceAccount"] == "123456789012" &&
      contains(
        jsondecode(aws_iam_role.bedrock_budget_action[0].assume_role_policy).Statement[0].Condition.ArnLike["aws:SourceArn"],
        "arn:aws:budgets::123456789012:budget/eks-quark8s-1-bedrock"
      )
    )
    error_message = "Budget action role must only be assumable by budgets.amazonaws.com for this account and budget ARN."
  }

  assert {
    condition = (
      jsondecode(aws_iam_role_policy.bedrock_budget_action[0].policy).Statement[0].Resource == "arn:aws:iam::123456789012:role/eks-quark8s-1-bedrock-invoker" &&
      jsondecode(aws_iam_role_policy.bedrock_budget_action[0].policy).Statement[0].Condition.ArnEquals["iam:PolicyARN"] == "arn:aws:iam::123456789012:policy/eks-quark8s-1-bedrock-stop"
    )
    error_message = "Budget action policy must be scoped strictly to attaching/detaching bedrock_stop on bedrock_invoker."
  }

  assert {
    condition = (
      aws_budgets_budget_action.bedrock_stop[0].action_type == "APPLY_IAM_POLICY" &&
      aws_budgets_budget_action.bedrock_stop[0].approval_model == "AUTOMATIC" &&
      aws_budgets_budget_action.bedrock_stop[0].notification_type == "ACTUAL" &&
      aws_budgets_budget_action.bedrock_stop[0].action_threshold[0].action_threshold_value == 100 &&
      aws_budgets_budget_action.bedrock_stop[0].definition[0].iam_action_definition[0].policy_arn == "arn:aws:iam::123456789012:policy/eks-quark8s-1-bedrock-stop" &&
      contains(aws_budgets_budget_action.bedrock_stop[0].definition[0].iam_action_definition[0].roles, "eks-quark8s-1-bedrock-invoker")
    )
    error_message = "Budget stop action must automatically attach bedrock_stop to bedrock_invoker at 100% actual spend."
  }
}

run "no_github_push_role_without_a_repo" {
  command = plan

  variables {
    github_owner     = ""
    github_owner_id  = ""
    github_repo_name = ""
    github_repo_id   = ""
  }

  assert {
    condition     = length(aws_iam_role.github_images) == 0 && length(data.aws_iam_openid_connect_provider.github) == 0
    error_message = "The ECR push role must not exist unless all four github_* variables name a repository."
  }
}

run "bedrock_budget_requires_email" {
  command = plan

  variables {
    enable_bedrock             = true
    bedrock_monthly_budget_usd = 500
    bedrock_budget_alert_email = ""
  }

  expect_failures = [
    aws_budgets_budget.bedrock,
  ]
}

run "no_github_push_role_without_ecr" {
  command = plan

  variables {
    enable_ecr = false
  }

  assert {
    condition     = length(aws_iam_role.github_images) == 0 && length(aws_ecr_repository.this) == 0 && output.substrate_image_repo == "ghcr.io/agent-substrate/substrate"
    error_message = "Without enable_ecr there must be no repositories, no push role, and Substrate must come from ghcr.io."
  }
}

# Teams (teams.tf).
run "teams_become_platform_yaml_and_values" {
  command = plan

  variables {
    enable_bedrock = true
    teams = {
      acme   = { hostname = "acme.example.com", bedrock = true }
      globex = { hostname = "globex.example.com" }
    }
  }

  assert {
    condition     = yamldecode(output.platform_yaml).teams == [{ id = "acme" }, { id = "globex" }]
    error_message = "platform.yaml must list every team."
  }

  assert {
    condition     = output.team_values["globex"].hostname == "globex.example.com" && !can(output.team_values["globex"].bedrock) && output.team_values["acme"].bedrock.enabled
    error_message = "Bedrock must be on only in the values of the team that asked for it."
  }

  # The Pod Identity association is what lets a namespace use the AWS role.
  assert {
    condition     = keys(aws_eks_pod_identity_association.finops_proxy) == ["acme"] && aws_eks_pod_identity_association.finops_proxy["acme"].namespace == "slipway-acme" && aws_eks_pod_identity_association.finops_proxy["acme"].service_account == "bedrock-finops-proxy"
    error_message = "Only acme's Bedrock proxy may use the AWS role."
  }

  assert {
    condition     = keys(output.team_bedrock_values) == ["acme"] && length(output.team_bedrock_values["acme"].modelProfiles) == 3
    error_message = "Only acme gets values for its Bedrock proxy, with every model's application inference profile."
  }
}

run "hibernating_removes_the_associations" {
  command = plan

  variables {
    hibernate      = true
    enable_bedrock = true
    teams          = { acme = { hostname = "acme.example.com", bedrock = true } }
  }

  assert {
    condition     = length(aws_eks_pod_identity_association.finops_proxy) == 0 && length(aws_db_instance.substrate) == 1 && length(aws_iam_role.finops_proxy) == 1
    error_message = "Hibernating must keep RDS and the roles, and drop what belongs to the cluster."
  }
}

run "team_bedrock_needs_enable_bedrock" {
  command = plan

  variables {
    teams = { acme = { hostname = "acme.example.com", bedrock = true } }
  }

  expect_failures = [var.teams]
}

run "team_id_is_checked" {
  command = plan

  variables {
    teams = { "acme-corp" = { hostname = "acme.example.com" } }
  }

  expect_failures = [var.teams]
}

run "team_hostname_must_be_under_the_certificate" {
  command = plan

  variables {
    teams = { acme = { hostname = "a.acme.example.com" } }
  }

  expect_failures = [var.teams]
}

run "team_hostname_outside_the_domain" {
  command = plan

  variables {
    teams = { acme = { hostname = "acme.example.org" } }
  }

  expect_failures = [var.teams]
}

run "team_hostnames_are_unique" {
  command = plan

  variables {
    teams = {
      acme   = { hostname = "acme.example.com" }
      globex = { hostname = "acme.example.com" }
    }
  }

  expect_failures = [var.teams]
}

run "at_least_one_team" {
  command = plan

  variables {
    teams = {}
  }

  expect_failures = [var.teams]
}

# Substrate's database (rds.tf).
run "bundled_database_creates_no_rds" {
  command = plan

  variables {
    substrate_database = "bundled"
  }

  assert {
    condition     = length(aws_db_instance.substrate) == 0 && length(aws_secretsmanager_secret.substrate_db) == 0 && length(aws_vpc_security_group_ingress_rule.rds_from_nodes) == 0 && output.rds_endpoint == null
    error_message = "substrate_database = bundled must create nothing in RDS."
  }
}

run "bundled_database_cannot_hibernate" {
  command = plan

  variables {
    substrate_database = "bundled"
    hibernate          = true
  }

  expect_failures = [var.substrate_database]
}

run "api_public_cidrs_allows_listed_host_addresses" {
  command = plan

  variables {
    api_public_cidrs = ["203.0.113.10/32", "203.0.113.11/32"]
  }

  assert {
    condition     = local.eks_endpoint_public_access && local.eks_endpoint_public_access_cidrs == tolist(["203.0.113.10/32", "203.0.113.11/32"])
    error_message = "Setting api_public_cidrs must enable the public endpoint for exactly the listed /32 CIDRs."
  }
}

run "api_public_cidrs_refuse_the_whole_internet" {
  command = plan

  variables {
    api_public_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.api_public_cidrs]
}

run "api_public_cidrs_refuse_wide_ranges" {
  command = plan

  variables {
    api_public_cidrs = ["10.0.0.0/8"]
  }

  expect_failures = [var.api_public_cidrs]
}

run "api_public_cidrs_refuse_non_host_cidrs" {
  command = plan

  variables {
    api_public_cidrs = ["203.0.113.0/24"]
  }

  expect_failures = [var.api_public_cidrs]
}
