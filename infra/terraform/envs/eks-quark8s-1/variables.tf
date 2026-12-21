variable "region" {
  type    = string
  default = "us-east-1"
}

variable "aws_profile" {
  type    = string
  default = "default"
}

variable "owner" {
  type    = string
  default = "platform-team"
}

variable "hibernate" {
  description = "true removes EKS (control plane, nodes, Pod Identity associations) and the NAT gateway; data stores, KMS, secrets, ECR, RDS and the VPC stay. Set by `just sleep` / `just wake`, not by hand."
  type        = bool
  default     = false
}

variable "cluster_name" {
  type    = string
  default = "eks-quark8s-1"
}

variable "kubernetes_version" {
  type    = string
  default = "1.37"
}

variable "vpc_cidr" {
  type    = string
  default = "10.42.0.0/16"
}

variable "system_instance_type" {
  type    = string
  default = "m7i.xlarge"
}

variable "worker_instance_type" {
  description = "Instance type for gVisor worker nodes (r7a.4xlarge holds ~19 workspaces/node; r7i.8xlarge holds ~30)."
  type        = string
  default     = "r7a.4xlarge"
}

variable "worker_desired_size" {
  description = "gVisor worker nodes to run; at least the node group's min_size (2)."
  type        = number
  default     = 2
}

variable "worker_disk_gib" {
  description = "Root volume for gVisor workers; holds /var/lib/ate (live durableDirs + node-local snapshots), sized for ~19 actors x (20 GiB live + 20 GiB snapshot) + headroom."
  type        = number
  default     = 800
}

variable "substrate_image_tag" {
  description = "Substrate release to install (ATE_IMAGE_TAG)."
  type        = string
  default     = "v1.0.1"
}

variable "worker_dirty_bytes" {
  description = "vm.dirty_bytes on gVisor workers. Issue #2994 used 32 GiB on a 1.4 TiB-RAM node; keep it to ~1/8 of node RAM (r7a.4xlarge = 128 GiB)."
  type        = number
  default     = 17179869184 # 16 GiB
}

variable "rds_instance_class" {
  type    = string
  default = "db.t4g.medium"
}

variable "rds_allocated_storage_gib" {
  type    = number
  default = 50
}

variable "substrate_db_name" {
  type    = string
  default = "substrate"
}

variable "substrate_owner_login" {
  description = "LOGIN user created by setup.sql that owns the substrate schema (member of NOLOGIN role substrate_owner)."
  type        = string
  default     = "substrate_owner_login"
}

variable "substrate_readwrite_login" {
  description = "LOGIN user created by setup.sql for runtime read/write (member of NOLOGIN role substrate_readwrite)."
  type        = string
  default     = "substrate_readwrite_login"
}

variable "substrate_db_secret_version" {
  description = "Bump to regenerate both Substrate DB passwords / rewrite the secrets (e.g. after the RDS endpoint changes). Write-only secret values are only sent when this changes."
  type        = number
  default     = 1
}

variable "api_public_cidrs" {
  description = "CIDRs allowed to reach the public EKS API endpoint. Empty (the default) keeps the endpoint private-only. Set only for a read-only scanner's fixed egress addresses, as /32s; operators use the bastion."
  type        = list(string)
  default     = []

  validation {
    condition = alltrue([
      for c in var.api_public_cidrs :
      can(cidrhost(c, 0)) && !strcontains(c, ":") && endswith(c, "/32") && c != "0.0.0.0/32"
    ])
    error_message = "api_public_cidrs must be valid single-host IPv4 /32 CIDRs (e.g. 203.0.113.10/32)."
  }
}
