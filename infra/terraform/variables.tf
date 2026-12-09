variable "region" {
  description = "AWS region. New AWS accounts (projects) are tied to the region chosen at sign-up; this one uses eu-north-1 (Stockholm)."
  type        = string
  default     = "eu-north-1"
}

variable "prefix" {
  description = "Prefix for every resource name."
  type        = string
  default     = "webproxy"
}

variable "github_repo" {
  description = "owner/name of the GitHub repository whose main branch may deploy (OIDC, no stored keys)."
  type        = string
  default     = "General-1/web-proxy-go"
}

variable "github_repo_ids" {
  description = <<-EOT
    "owner_id/repo_id" of that repository. GitHub puts these immutable ids in
    the OIDC subject (repo:owner@id/name@id:...), so a deleted and re-created
    repository with the same name cannot take the deploy role.
    gh api repos/OWNER/REPO --jq '"\(.owner.id)/\(.id)"'
  EOT
  type        = string
  default     = "51052252/1462593246"
}

variable "create_github_oidc_provider" {
  description = "An AWS account has one GitHub OIDC provider. Set false if it already exists."
  type        = bool
  default     = true
}

# ---- what to deploy --------------------------------------------------------

variable "enable_vms" {
  description = "Stage A (IaaS): two EC2 instances, nginx + Go proxy on one, DW nodes + data sources on the other."
  type        = bool
  default     = true
}

variable "enable_containers" {
  description = "Stage B (containers): the services on ECS Fargate behind an Application Load Balancer. Push the images first (see docs/CLOUD.md)."
  type        = bool
  default     = false
}

# ---- EC2 -------------------------------------------------------------------

variable "instance_type" {
  description = "t3.micro is Free Tier eligible."
  type        = string
  default     = "t3.micro"
}

variable "ssh_public_key_path" {
  description = "Public key installed on the instances."
  type        = string
  default     = "~/.ssh/id_ed25519.pub"
}

variable "admin_cidr" {
  description = "Who may SSH into the gateway instance, e.g. 203.0.113.7/32 (curl https://api.ipify.org)."
  type        = string
}

# ---- application -----------------------------------------------------------

variable "image_tag" {
  description = "Tag of the container images in the first task definitions. The CD pipeline then moves each service to the commit's tag."
  type        = string
  default     = "latest"
}

variable "proxy_count" {
  description = "Proxy tasks behind the load balancer (stateless thanks to ElastiCache)."
  type        = number
  default     = 2
}

variable "dw_delay" {
  description = "Artificial processing time of the DW nodes, to make caching visible."
  type        = string
  default     = "200ms"
}

variable "cache_ttl" {
  type    = string
  default = "10s"
}
