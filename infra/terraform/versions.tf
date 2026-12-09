terraform {
  required_version = ">= 1.6"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
}

# Credentials come from `aws configure` / `aws login` (see docs/CLOUD.md).
provider "aws" {
  region = var.region

  default_tags {
    tags = {
      project = "pad-lab-cloud"
      app     = var.prefix
    }
  }
}
