# EKS outputs are null while hibernated (var.hibernate).
output "cluster_name" {
  value = one(module.eks[*].cluster_name)
}

output "cluster_endpoint" {
  value = one(module.eks[*].cluster_endpoint)
}

output "cluster_version" {
  value = one(module.eks[*].cluster_version)
}

# Substrate EXPECTED_JWT_ISSUER.
output "cluster_oidc_issuer_url" {
  value = one(module.eks[*].cluster_oidc_issuer_url)
}

output "kubectl_context" {
  value = one(module.eks[*].cluster_name)
}

output "region" {
  value = var.region
}

output "vpc_id" {
  value = module.vpc.vpc_id
}

output "vpc_cidr" {
  value = module.vpc.vpc_cidr_block
}

output "private_subnets" {
  value = module.vpc.private_subnets
}

output "node_security_group_id" {
  value = one(module.eks[*].node_security_group_id)
}

output "eks_managed_node_groups_iam_role_arns" {
  value = { for k, v in try(module.eks[0].eks_managed_node_groups, {}) : k => v.iam_role_arn }
}

# --- Agent Substrate ---

output "substrate_snapshot_bucket" {
  value = aws_s3_bucket.this["snapshots"].bucket
}

# SNAPSHOT_LOCATION
output "substrate_snapshot_location" {
  value = "s3://${aws_s3_bucket.this["snapshots"].bucket}/snapshots/"
}

output "substrate_assets_bucket" {
  value = aws_s3_bucket.this["assets"].bucket
}

output "substrate_kms_key_arn" {
  value = aws_kms_key.substrate.arn
}

output "substrate_ate_api_server_role_arn" {
  value = aws_iam_role.substrate["ate-api-server"].arn
}

output "substrate_atelet_role_arn" {
  value = aws_iam_role.substrate["atelet"].arn
}

output "ecr_registry" {
  value = "${local.account_id}.dkr.ecr.${var.region}.amazonaws.com"
}

output "enable_ecr" {
  value = var.enable_ecr
}

# ATE_IMAGE_REPO
output "substrate_image_repo" {
  value = var.enable_ecr ? "${local.account_id}.dkr.ecr.${var.region}.amazonaws.com/substrate" : "ghcr.io/agent-substrate/substrate"
}

output "substrate_database" {
  value = var.substrate_database
}

# ATE_IMAGE_TAG
output "substrate_image_tag" {
  value = var.substrate_image_tag
}

output "substrate_ecr_repository_names" {
  value = [for n in local.substrate_images : "substrate/${n}"]
}

# All repos: name => URL.
output "ecr_repository_urls" {
  value = { for k, r in aws_ecr_repository.this : k => r.repository_url }
}

output "rds_endpoint" {
  value = one(aws_db_instance.substrate[*].address)
}

output "rds_port" {
  value = one(aws_db_instance.substrate[*].port)
}

output "rds_db_name" {
  value = one(aws_db_instance.substrate[*].db_name)
}

output "rds_master_secret_arn" {
  value = one(aws_db_instance.substrate[*].master_user_secret[0].secret_arn)
}

output "rds_owner_login" {
  value = var.substrate_owner_login
}

output "rds_readwrite_login" {
  value = var.substrate_readwrite_login
}

# Secret ARNs only; values are JSON {username,password,host,port,dbname,dsn}.
output "rds_login_secret_arns" {
  value = { for k, s in aws_secretsmanager_secret.substrate_db : k => s.arn }
}

# ATE_API_POSTGRES_SERVER_CA_FILE: download this bundle.
output "rds_ca_bundle_url" {
  value = "https://truststore.pki.rds.amazonaws.com/${var.region}/${var.region}-bundle.pem"
}

output "rds_security_group_id" {
  value = one(aws_security_group.rds[*].id)
}
