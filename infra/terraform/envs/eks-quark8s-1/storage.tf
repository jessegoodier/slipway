data "aws_caller_identity" "current" {}

locals {
  account_id = data.aws_caller_identity.current.account_id
  # Deterministic names (account id keeps them globally unique); <= 63 chars, see k8s/substrate/README.md §4.
  snapshot_bucket = "${var.cluster_name}-snapshots-${local.account_id}"
  assets_bucket   = "${var.cluster_name}-assets-${local.account_id}"
}

resource "aws_kms_key" "substrate" {
  description             = "${var.cluster_name}: Substrate snapshots, assets, RDS and secrets"
  enable_key_rotation     = true
  deletion_window_in_days = 30
  # No explicit policy: the default grants the account root, so IAM policies on the roles below are what authorize use.

  # Losing this key makes the snapshots, assets, prompt logs, RDS and the DB secrets unreadable.
  lifecycle { prevent_destroy = true }
}

resource "aws_kms_alias" "substrate" {
  name          = "alias/${var.cluster_name}-substrate"
  target_key_id = aws_kms_key.substrate.key_id
}

# Snapshot bucket (read/write for ate-api-server and atelet) and assets bucket (gVisor mirror, read-only for atelet).
resource "aws_s3_bucket" "this" {
  for_each = {
    snapshots = local.snapshot_bucket
    assets    = local.assets_bucket
  }
  bucket = each.value

  lifecycle { prevent_destroy = true } # actor snapshots (/home/dev) and the golden assets
}

resource "aws_s3_bucket_ownership_controls" "this" {
  for_each = aws_s3_bucket.this
  bucket   = each.value.id
  rule { object_ownership = "BucketOwnerEnforced" }
}

resource "aws_s3_bucket_public_access_block" "this" {
  for_each                = aws_s3_bucket.this
  bucket                  = each.value.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_versioning" "this" {
  for_each = aws_s3_bucket.this
  bucket   = each.value.id
  versioning_configuration { status = "Enabled" }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "this" {
  for_each = aws_s3_bucket.this
  bucket   = each.value.id
  rule {
    bucket_key_enabled = true
    apply_server_side_encryption_by_default {
      sse_algorithm     = "aws:kms"
      kms_master_key_id = aws_kms_key.substrate.arn
    }
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "this" {
  for_each = aws_s3_bucket.this
  bucket   = each.value.id

  # Substrate deletes orphaned snapshots itself; without this every delete would stay as a billed noncurrent version.
  rule {
    id     = "expire-noncurrent-and-abort-multipart"
    status = "Enabled"
    filter {}

    abort_incomplete_multipart_upload { days_after_initiation = 7 }
    noncurrent_version_expiration { noncurrent_days = 30 }
    expiration { expired_object_delete_marker = true }
  }

  depends_on = [aws_s3_bucket_versioning.this]
}

data "aws_iam_policy_document" "tls_only" {
  for_each = aws_s3_bucket.this
  statement {
    sid       = "DenyInsecureTransport"
    effect    = "Deny"
    actions   = ["s3:*"]
    resources = [each.value.arn, "${each.value.arn}/*"]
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

resource "aws_s3_bucket_policy" "tls_only" {
  for_each = aws_s3_bucket.this
  bucket   = each.value.id
  policy   = data.aws_iam_policy_document.tls_only[each.key].json

  depends_on = [aws_s3_bucket_public_access_block.this]
}

# Gateway endpoint: snapshot traffic is multi-GiB and would otherwise cross the single NAT. Free; adds routes, touches no existing resource.
resource "aws_vpc_endpoint" "s3" {
  vpc_id            = module.vpc.vpc_id
  service_name      = "com.amazonaws.${var.region}.s3"
  vpc_endpoint_type = "Gateway"
  route_table_ids   = module.vpc.private_route_table_ids
}
