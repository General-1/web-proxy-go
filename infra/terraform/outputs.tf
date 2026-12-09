output "region" {
  value = var.region
}

output "ecr_repositories" {
  value = { for k, r in aws_ecr_repository.svc : k => r.repository_url }
}

output "cache_endpoint" {
  value = "${aws_elasticache_replication_group.cache.primary_endpoint_address}:${aws_elasticache_replication_group.cache.port}"
}

output "redis_url" {
  description = "terraform output -raw redis_url"
  value       = local.redis_url
  sensitive   = true
}

# Values for the GitHub repository variables used by .github/workflows/ci-cd.yml.
output "github_variables" {
  value = {
    AWS_ROLE_ARN = aws_iam_role.github_deploy.arn
    AWS_REGION   = var.region
    ECS_CLUSTER  = local.name
    ECR_REGISTRY = split("/", aws_ecr_repository.svc["dw"].repository_url)[0]
    ECR_PREFIX   = var.prefix
  }
}

output "gateway_public_ip" {
  value = var.enable_vms ? aws_eip.gateway[0].public_ip : null
}

output "vm_url" {
  value = var.enable_vms ? "http://${aws_eip.gateway[0].public_ip}" : null
}

output "dw_private_ip" {
  value = var.enable_vms ? local.dw_ip : null
}

output "containers_url" {
  value = var.enable_containers ? "http://${aws_lb.proxy[0].dns_name}" : null
}
