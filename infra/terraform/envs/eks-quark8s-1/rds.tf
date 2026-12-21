variable "substrate_database" {
  description = "Substrate's PostgreSQL: rds, or bundled (one pod on an EBS volume: cheaper, but without backups, and the cluster can't hibernate)."
  type        = string
  default     = "rds"

  validation {
    condition     = contains(["rds", "bundled"], var.substrate_database)
    error_message = "substrate_database must be rds or bundled."
  }

  validation {
    condition     = var.substrate_database == "rds" || !var.hibernate
    error_message = "With the bundled database, hibernating would delete Substrate's record of every workspace."
  }
}

locals {
  rds = var.substrate_database == "rds" ? 1 : 0
}

moved {
  from = aws_db_subnet_group.substrate
  to   = aws_db_subnet_group.substrate[0]
}

resource "aws_db_subnet_group" "substrate" {
  count = local.rds

  name       = "${var.cluster_name}-substrate"
  subnet_ids = module.vpc.private_subnets
}

moved {
  from = aws_security_group.rds
  to   = aws_security_group.rds[0]
}

resource "aws_security_group" "rds" {
  count = local.rds

  name_prefix = "${var.cluster_name}-rds-"
  description = "Substrate RDS PostgreSQL: 5432 from EKS nodes only"
  vpc_id      = module.vpc.vpc_id

  lifecycle { create_before_destroy = true }
}

moved {
  from = aws_vpc_security_group_ingress_rule.rds_from_nodes
  to   = aws_vpc_security_group_ingress_rule.rds_from_nodes[0]
}

# Pods use the node ENIs (vpc-cni default), so this also covers the in-cluster bootstrap Job.
# Gone while hibernated (the node SG goes with the cluster); RDS then accepts no connections at all.
resource "aws_vpc_security_group_ingress_rule" "rds_from_nodes" {
  count                        = var.hibernate ? 0 : local.rds
  security_group_id            = aws_security_group.rds[0].id
  referenced_security_group_id = module.eks[0].node_security_group_id
  ip_protocol                  = "tcp"
  from_port                    = 5432
  to_port                      = 5432
  description                  = "PostgreSQL from EKS nodes"
}

moved {
  from = aws_db_parameter_group.substrate
  to   = aws_db_parameter_group.substrate[0]
}

resource "aws_db_parameter_group" "substrate" {
  count = local.rds

  name_prefix = "${var.cluster_name}-pg17-"
  family      = "postgres17"

  parameter {
    name         = "rds.force_ssl"
    value        = "1"
    apply_method = "pending-reboot" # what RDS reports back; avoids perpetual diff
  }

  lifecycle { create_before_destroy = true }
}

moved {
  from = aws_db_instance.substrate
  to   = aws_db_instance.substrate[0]
}

resource "aws_db_instance" "substrate" {
  count = local.rds

  identifier     = "${var.cluster_name}-substrate"
  engine         = "postgres"
  engine_version = "17" # major only: RDS picks the default minor, auto minor upgrades stay on
  instance_class = var.rds_instance_class

  allocated_storage = var.rds_allocated_storage_gib
  storage_type      = "gp3"
  storage_encrypted = true
  kms_key_id        = aws_kms_key.substrate.arn

  db_name  = var.substrate_db_name
  username = "postgres"
  # RDS-managed master secret in Secrets Manager (output rds_master_secret_arn); no password ever in state.
  manage_master_user_password   = true
  master_user_secret_kms_key_id = aws_kms_key.substrate.arn

  db_subnet_group_name   = aws_db_subnet_group.substrate[0].name
  vpc_security_group_ids = [aws_security_group.rds[0].id]
  parameter_group_name   = aws_db_parameter_group.substrate[0].name
  publicly_accessible    = false
  multi_az               = false # Single-AZ by default; enable Multi-AZ for production HA.

  backup_retention_period   = 7
  copy_tags_to_snapshot     = true
  deletion_protection       = true
  skip_final_snapshot       = false
  final_snapshot_identifier = "${var.cluster_name}-substrate-final"

  # Substrate's system of record (atespaces, actors, templates, policies). Stays up while hibernated.
  lifecycle { prevent_destroy = true }
}

# Substrate login users for setup.sql (k8s/substrate/README.md). Passwords are ephemeral: generated per run, written to Secrets
# Manager through write-only arguments, never stored in state or plan. They are only (re)sent when
# var.substrate_db_secret_version changes.
locals {
  substrate_db_logins = local.rds == 0 ? {} : {
    owner     = var.substrate_owner_login
    readwrite = var.substrate_readwrite_login
  }
}

ephemeral "random_password" "substrate_db" {
  for_each = local.substrate_db_logins
  length   = 40
  special  = false # URL-safe: embedded verbatim in the postgres:// DSN
}

resource "aws_secretsmanager_secret" "substrate_db" {
  for_each                = local.substrate_db_logins
  name                    = "${var.cluster_name}/substrate/postgres-${each.key}"
  description             = "Substrate Postgres login ${each.value} (${each.key})"
  kms_key_id              = aws_kms_key.substrate.arn
  recovery_window_in_days = 7

  lifecycle { prevent_destroy = true }
}

resource "aws_secretsmanager_secret_version" "substrate_db" {
  for_each  = local.substrate_db_logins
  secret_id = aws_secretsmanager_secret.substrate_db[each.key].id

  secret_string_wo = jsonencode({
    username = each.value
    password = ephemeral.random_password.substrate_db[each.key].result
    host     = aws_db_instance.substrate[0].address
    port     = aws_db_instance.substrate[0].port
    dbname   = var.substrate_db_name
    dsn      = "postgres://${each.value}:${ephemeral.random_password.substrate_db[each.key].result}@${aws_db_instance.substrate[0].address}:${aws_db_instance.substrate[0].port}/${var.substrate_db_name}?sslmode=verify-full"
  })
  secret_string_wo_version = var.substrate_db_secret_version
}
