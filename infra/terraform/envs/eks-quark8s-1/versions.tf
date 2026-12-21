terraform {
  required_version = ">= 1.11" # write-only attributes (secret_string_wo) need 1.11

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
    # ephemeral "random_password" (3.7+): DB passwords never enter state or plan files.
    random = {
      source  = "hashicorp/random"
      version = "~> 3.7"
    }
  }

  # Bucket is created by `just tf-bootstrap`. S3 native locking (no DynamoDB table).
  backend "s3" {
    key          = "eks-quark8s-1/terraform.tfstate"
    region       = "us-east-1"
    profile      = "default"
    encrypt      = true
    use_lockfile = true
  }
}

provider "aws" {
  region  = var.region
  profile = var.aws_profile

  default_tags {
    tags = {
      Project     = "agent-platform"
      Environment = var.cluster_name
      Owner       = var.owner
      ManagedBy   = "terraform"
      Repo        = "quark8s"
    }
  }
}
