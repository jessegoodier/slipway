# What the cluster and the teams' Helm releases need to know about this AWS environment. Everything else about a team is in its
# chart values (charts/slipway/values.yaml). `just aws-config` writes both outputs to files.

variable "teams" {
  description = "Teams with a slipway release, by team id. hostname: one name directly under platform_domain. bedrock: gives the team's Bedrock proxy its AWS role (needs enable_bedrock)."
  type = map(object({
    hostname = string
    bedrock  = optional(bool, false)
  }))

  validation {
    # The id names the team's namespace, its Substrate atespaces and its credential host.
    condition     = length(var.teams) > 0 && alltrue([for id in keys(var.teams) : can(regex("^[a-z0-9]{1,12}$", id))])
    error_message = "teams needs at least one team; an id is 1 to 12 lowercase letters or digits."
  }

  validation {
    # The load balancer's certificate covers one label under platform_domain.
    condition = alltrue([
      for t in values(var.teams) :
      endswith(t.hostname, ".${var.platform_domain}") && can(regex("^[a-z0-9-]+$", trimsuffix(t.hostname, ".${var.platform_domain}")))
    ])
    error_message = "Each team's hostname must be one name directly under platform_domain."
  }

  validation {
    condition     = length(distinct([for t in values(var.teams) : t.hostname])) == length(var.teams)
    error_message = "Two teams can't share a hostname."
  }

  validation {
    condition     = var.enable_bedrock || !anytrue([for t in values(var.teams) : t.bedrock])
    error_message = "A team has bedrock = true, but enable_bedrock is false."
  }
}

variable "actors_per_worker" {
  description = "Workspaces of 4 CPUs and 6 GiB on one gVisor worker node. Memory is never overcommitted: lower it with a smaller worker_instance_type."
  type        = number
  default     = 19
}

locals {
  bedrock_teams = toset([for id, t in var.teams : id if t.bedrock])

  # platform.yaml (platform.example.yaml). installer: aws makes slipway_platform.py use scripts/install_substrate.py.
  platform_config = {
    context = var.cluster_name
    teams   = [for id in keys(var.teams) : { id = id }]
    workers = {
      replicas     = var.worker_desired_size
      cpu          = tostring(var.actors_per_worker * 4)
      cpuRequest   = "12"                                  # of 16, so that Kubernetes places one worker per node
      memory       = "${var.actors_per_worker * 6 + 2}Gi"  # + 2: the worker's own
      nodeSelector = { "ate.dev/sandboxClass" = "gvisor" } # its toleration comes from Substrate
    }
    substrate = {
      installer        = "aws"
      snapshotLocation = "s3://${aws_s3_bucket.this["snapshots"].bucket}/snapshots/"
    }
    # Pods, nodes and the control plane's interfaces, and the Services.
    network = { clusterCidrs = [var.vpc_cidr, "172.20.0.0/16"] }
  }
}

output "platform_yaml" {
  value = yamlencode(local.platform_config)
}

# Team id => Helm values for charts/slipway.
output "team_values" {
  value = {
    for id, t in var.teams : id => merge(
      {
        team     = id
        hostname = t.hostname
        postgres = { storageClass = "gp3", backup = { storageClass = "gp3" } } # k8s/platform/monitoring/storageclass.yaml
      },
      t.bedrock ? { bedrock = { enabled = true, region = var.region } } : {},
    )
  }
}

# Team id => Helm values for charts/slipway-bedrock.
output "team_bedrock_values" {
  value = {
    for id in local.bedrock_teams : id => {
      region          = var.region
      modelProfiles   = local.bedrock_app_profiles
      invokerRoleArn  = aws_iam_role.bedrock_invoker[0].arn
      promptLogBucket = aws_s3_bucket.prompt_logs[0].bucket
      credentials     = { type = "podIdentity" }
    }
  }
}
