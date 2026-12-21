# Edge: AWS Load Balancer Controller (Pod Identity) provisions the NLB in front of Envoy Gateway; the NLB
# terminates TLS on 443 with these ACM certs (SNI). DNS: our records only; dns_zone_id may be shared.

variable "platform_domain" {
  type        = string
  default     = "quark8s.example.com"
  description = "Parent domain of every team's hostname; the cert covers *.<domain>."
}

variable "dns_zone_id" {
  type        = string
  description = "Route 53 public zone that holds platform_domain. No default: set it with platform_domain and teams."
}

module "aws_lb_controller_pod_identity" {
  source  = "terraform-aws-modules/eks-pod-identity/aws"
  version = "~> 2.11"

  name                            = "${var.cluster_name}-aws-lb-controller"
  attach_aws_lb_controller_policy = true

  # Empty while hibernated: the association goes with the cluster, the role stays.
  associations = var.hibernate ? {} : {
    this = {
      cluster_name    = module.eks[0].cluster_name
      namespace       = "kube-system"
      service_account = "aws-load-balancer-controller"
    }
  }
}

resource "aws_acm_certificate" "wildcard" {
  domain_name       = "*.${var.platform_domain}"
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

# ACM gives one account a single validation CNAME for a name and its wildcard. The apex
# record below publishes it; a second record with that name is rejected as already existing.
resource "aws_acm_certificate_validation" "wildcard" {
  certificate_arn = aws_acm_certificate.wildcard.arn
  validation_record_fqdns = [
    for option in aws_acm_certificate.wildcard.domain_validation_options :
    aws_route53_record.apex_acm_validation[trimprefix(option.domain_name, "*.")].fqdn
  ]
}

# Landing page at the bare platform_domain (website/), which *.<domain> doesn't cover. A second cert rather than a SAN
# on the wildcard so the cert the NLB already serves is not replaced. Without our record the name falls through the
# zone's wildcard, if it has one.
resource "aws_acm_certificate" "apex" {
  domain_name       = var.platform_domain
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

resource "aws_route53_record" "apex_acm_validation" {
  for_each = { for o in aws_acm_certificate.apex.domain_validation_options : o.domain_name => o }

  zone_id = var.dns_zone_id
  name    = each.value.resource_record_name
  type    = each.value.resource_record_type
  records = [each.value.resource_record_value]
  ttl     = 300
}

resource "aws_acm_certificate_validation" "apex" {
  certificate_arn         = aws_acm_certificate.apex.arn
  validation_record_fqdns = [for r in aws_route53_record.apex_acm_validation : r.fqdn]
}

# The NLB belongs to the AWS LB controller (k8s/platform/edge/gateway.yaml tags it). On a fresh build it doesn't
# exist until `just edge`, so the record is skipped; run tf-apply again afterwards.
data "aws_lbs" "edge" {
  tags = { "agent-platform/edge" = var.cluster_name }
}

data "aws_lb" "edge" {
  count = length(data.aws_lbs.edge.arns)
  arn   = one(data.aws_lbs.edge.arns)
}

resource "aws_route53_record" "team" {
  for_each = { for id, t in var.teams : id => t if !var.hibernate && length(data.aws_lb.edge) > 0 }

  zone_id = var.dns_zone_id
  name    = each.value.hostname
  type    = "CNAME"
  records = [data.aws_lb.edge[0].dns_name]
  ttl     = 300
}

# platform_domain must be a subdomain of the zone, not its apex, for a CNAME to be allowed.
resource "aws_route53_record" "apex" {
  count = var.hibernate ? 0 : length(data.aws_lb.edge)

  zone_id = var.dns_zone_id
  name    = var.platform_domain
  type    = "CNAME"
  records = [data.aws_lb.edge[0].dns_name]
  ttl     = 300
}

# The NLB's certificates, default first (`just edge` puts them on the Envoy Service annotation).
output "edge_acm_certificate_arns" {
  value = join(",", [
    aws_acm_certificate.wildcard.arn,
    aws_acm_certificate_validation.apex.certificate_arn,
  ])
}

output "acm_certificate_arn" {
  value = aws_acm_certificate.wildcard.arn
}

# Published by aws_route53_record.apex_acm_validation, which also covers the wildcard. ACM keeps renewing as long as it stays.
output "acm_validation_record" {
  value = [for o in aws_acm_certificate.wildcard.domain_validation_options : {
    name  = o.resource_record_name
    type  = o.resource_record_type
    value = o.resource_record_value
  }]
}

output "aws_lb_controller_role_arn" {
  value = module.aws_lb_controller_pod_identity.iam_role_arn
}

output "platform_domain" {
  value = var.platform_domain
}
