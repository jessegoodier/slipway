data "aws_availability_zones" "available" {
  filter {
    name   = "opt-in-status"
    values = ["opt-in-not-required"]
  }
}

locals {
  azs = slice(data.aws_availability_zones.available.names, 0, 3)

  # IMDSv2 only, hop limit 1: pods (and the Substrate egress gateway) cannot reach node credentials.
  imds_locked = {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  # Public EKS API endpoint is off unless api_public_cidrs names fixed /32 scanner addresses.
  # Passing null when disabled ensures the module's open 0.0.0.0/0 default is never applied.
  eks_endpoint_public_access       = length(var.api_public_cidrs) > 0
  eks_endpoint_public_access_cidrs = length(var.api_public_cidrs) > 0 ? var.api_public_cidrs : null
}

module "vpc" {
  source  = "terraform-aws-modules/vpc/aws"
  version = "~> 6.7"

  name = var.cluster_name
  cidr = var.vpc_cidr
  azs  = local.azs

  private_subnets = [for i, _ in local.azs : cidrsubnet(var.vpc_cidr, 3, i)]       # /19s
  public_subnets  = [for i, _ in local.azs : cidrsubnet(var.vpc_cidr, 8, 200 + i)] # /24s

  enable_nat_gateway = !var.hibernate # RDS needs no egress, so the NAT (and its EIP) go while hibernated.
  single_nat_gateway = true           # Single NAT gateway for cost; set false for per-AZ HA.

  public_subnet_tags  = { "kubernetes.io/role/elb" = 1 }
  private_subnet_tags = { "kubernetes.io/role/internal-elb" = 1 }
}

# Hibernation (`just sleep`): the whole cluster goes; everything it would need on `just wake` lives outside it.
moved {
  from = module.eks
  to   = module.eks[0]
}

module "eks" {
  source  = "terraform-aws-modules/eks/aws"
  version = "~> 21.29"
  count   = var.hibernate ? 0 : 1

  name               = var.cluster_name
  kubernetes_version = var.kubernetes_version

  # Nodes reach the private endpoint directly, operators through the bastion (bastion.tf). The public endpoint is
  # off unless api_public_cidrs names the /32 addresses allowed to reach it (a read-only scanner, never operators).
  endpoint_private_access      = true
  endpoint_public_access       = local.eks_endpoint_public_access
  endpoint_public_access_cidrs = local.eks_endpoint_public_access_cidrs
  security_group_additional_rules = {
    bastion_to_api = {
      description              = "Operators to the Kubernetes API, through the SSM bastion"
      from_port                = 443
      to_port                  = 443
      source_security_group_id = aws_security_group.bastion.id
    }
  }

  authentication_mode                      = "API" # IAM access entries only; the aws-auth ConfigMap is ignored
  enable_cluster_creator_admin_permissions = true

  vpc_id     = module.vpc.vpc_id
  subnet_ids = module.vpc.private_subnets

  addons = {
    coredns    = {}
    kube-proxy = {}
    vpc-cni = {
      before_compute = true
      # Required for NetworkPolicy enforcement; without it NetworkPolicies are ignored.
      configuration_values = jsonencode({ enableNetworkPolicy = "true" })
    }
    eks-pod-identity-agent = {
      before_compute = true
    }
    # gp3 PVCs (k8s/platform/monitoring/storageclass.yaml). The association is set on the addon so the
    # controller has credentials from its first start.
    aws-ebs-csi-driver = {
      pod_identity_association = [{
        role_arn        = module.ebs_csi_pod_identity.iam_role_arn
        service_account = "ebs-csi-controller-sa"
      }]
    }
  }

  # The module's default node SG only allows node<->node TCP 1025-65535 and DNS. Substrate pods talk
  # pod-to-pod on privileged ports (ate-api-server :443, worker atunnel :443/:8443, router, egress),
  # so atelet/workers on one node cannot reach the control plane on another without this.
  node_security_group_additional_rules = {
    ingress_self_all_tcp = {
      description = "Node to node all TCP (Substrate pod-to-pod on 443/8443/80)"
      protocol    = "tcp"
      from_port   = 0
      to_port     = 65535
      type        = "ingress"
      self        = true
    }
  }

  eks_managed_node_groups = {
    system = {
      ami_type       = "AL2023_x86_64_STANDARD"
      instance_types = [var.system_instance_type]
      min_size       = 2
      max_size       = 4
      desired_size   = 2

      metadata_options = local.imds_locked
    }

    workers-gvisor = {
      ami_type       = "AL2023_x86_64_STANDARD"
      instance_types = [var.worker_instance_type]
      min_size       = 2
      max_size       = 3
      desired_size   = var.worker_desired_size

      # Runs before nodeadm. Sysctls follow agent-substrate/substrate#2994 (byte-based dirty limits; the NVMe
      # scheduler is already `none` on AL2023).
      cloudinit_pre_nodeadm = [{
        content_type = "text/x-shellscript; charset=\"us-ascii\""
        content      = <<-EOT
          #!/bin/bash
          set -euo pipefail
          mkdir -p /var/lib/ate && chmod 755 /var/lib/ate
          cat > /etc/sysctl.d/99-ate-io.conf <<EOF
          vm.dirty_background_bytes = 1073741824
          vm.dirty_bytes = ${var.worker_dirty_bytes}
          vm.dirty_expire_centisecs = 500
          vm.dirty_writeback_centisecs = 100
          EOF
          sysctl --system
        EOT
      }]

      labels = { "ate.dev/sandboxClass" = "gvisor" }
      taints = {
        sandbox = {
          key    = "ate.dev/sandboxClass"
          value  = "gvisor"
          effect = "NO_SCHEDULE"
        }
      }

      block_device_mappings = {
        xvda = {
          device_name = "/dev/xvda"
          ebs = {
            volume_size           = var.worker_disk_gib
            volume_type           = "gp3"
            iops                  = 6000
            throughput            = 500
            encrypted             = true
            delete_on_termination = true
          }
        }
      }

      metadata_options = local.imds_locked
    }
  }
}

module "ebs_csi_pod_identity" {
  source  = "terraform-aws-modules/eks-pod-identity/aws"
  version = "~> 2.11"

  name                      = "${var.cluster_name}-ebs-csi-controller"
  attach_aws_ebs_csi_policy = true
  # The association lives on the aws-ebs-csi-driver addon (module.eks), so it goes with the cluster on sleep.
}
