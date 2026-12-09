# Plans the infrastructure against a mocked AWS provider: no account or
# credentials needed, so CI can check the Terraform on every push.
#   terraform init -backend=false && terraform test

mock_provider "aws" {
  mock_data "aws_availability_zones" {
    defaults = { names = ["eu-north-1a", "eu-north-1b", "eu-north-1c"] }
  }
  mock_data "aws_ami" {
    defaults = { id = "ami-0123456789abcdef0" }
  }
  mock_resource "aws_ecr_repository" {
    defaults = {
      arn            = "arn:aws:ecr:eu-north-1:123456789012:repository/webproxy-x"
      repository_url = "123456789012.dkr.ecr.eu-north-1.amazonaws.com/webproxy-x"
    }
  }
  mock_resource "aws_iam_openid_connect_provider" {
    defaults = { arn = "arn:aws:iam::123456789012:oidc-provider/token.actions.githubusercontent.com" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::123456789012:role/mock" }
  }
  mock_resource "aws_ssm_parameter" {
    defaults = { arn = "arn:aws:ssm:eu-north-1:123456789012:parameter/mock" }
  }
  mock_resource "aws_lb" {
    defaults = { arn = "arn:aws:elasticloadbalancing:eu-north-1:123456789012:loadbalancer/app/mock/0123456789abcdef" }
  }
  mock_resource "aws_lb_target_group" {
    defaults = { arn = "arn:aws:elasticloadbalancing:eu-north-1:123456789012:targetgroup/mock/0123456789abcdef" }
  }
  mock_resource "aws_service_discovery_service" {
    defaults = { arn = "arn:aws:servicediscovery:eu-north-1:123456789012:service/srv-mock" }
  }
  mock_resource "aws_elasticache_replication_group" {
    defaults = { primary_endpoint_address = "master.mock.cache.amazonaws.com" }
  }
}

variables {
  admin_cidr          = "203.0.113.7/32"
  ssh_public_key_path = "tests/test_key.pub"
}

run "stage_a_vms" {
  command = apply # apply on mocks: computed values get filled in

  variables {
    enable_vms        = true
    enable_containers = false
  }

  assert {
    condition     = aws_instance.gateway[0].private_ip == "10.10.1.10" && aws_instance.dw[0].associate_public_ip_address == false
    error_message = "gateway must be 10.10.1.10 and the DW instance must have no public IP"
  }
  assert {
    condition     = strcontains(aws_instance.gateway[0].user_data, "-backends http://10.10.1.20:8081,http://10.10.1.20:8082,http://10.10.1.20:8083")
    error_message = "the gateway proxy must point at the three DW nodes"
  }
  assert {
    condition     = startswith(local.redis_url, "rediss://") && aws_elasticache_replication_group.cache.transit_encryption_enabled
    error_message = "the cache must be reached over TLS"
  }
  assert {
    condition     = strcontains(aws_iam_role.github_deploy.assume_role_policy, "repo:General-1@51052252/web-proxy-go@1462593246:ref:refs/heads/main")
    error_message = "the deploy role must accept GitHub's immutable OIDC subject for main"
  }
  assert {
    condition     = length(aws_ecs_service.svc) == 0
    error_message = "no ECS services in stage A"
  }
}

run "stage_b_containers" {
  command = apply

  variables {
    enable_vms        = false
    enable_containers = true
  }

  assert {
    condition     = toset(keys(aws_ecs_service.svc)) == toset(["dw1", "dw2", "dw3", "proxy", "source-a", "source-b"])
    error_message = "expected six ECS services"
  }
  assert {
    condition     = aws_ecs_service.svc["proxy"].desired_count == 2 && aws_ecs_service.svc["dw1"].desired_count == 1
    error_message = "proxy scales out, each DW node runs exactly one task"
  }
  assert {
    condition     = strcontains(aws_ecs_task_definition.svc["dw2"].container_definitions, "http://dw1.webproxy.local:8081,http://dw3.webproxy.local:8081")
    error_message = "dw2 must replicate to dw1 and dw3"
  }
  assert {
    condition     = strcontains(aws_ecs_task_definition.svc["proxy"].container_definitions, "\"-trusted-proxies\",\"10.10.0.0/16\"")
    error_message = "the proxy must trust X-Forwarded-For from the load balancer in the VPC"
  }
  assert {
    condition     = !strcontains(aws_ecs_task_definition.svc["proxy"].container_definitions, "rediss://")
    error_message = "the Redis password must come from SSM, not sit in the task definition"
  }
  assert {
    condition     = length(aws_instance.gateway) == 0
    error_message = "no EC2 instances in stage B"
  }
}
