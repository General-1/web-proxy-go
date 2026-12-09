# Shared by both stages: ElastiCache (cache + client records of the proxy),
# the container registry, and the role GitHub Actions uses to deploy.

resource "random_string" "suffix" {
  length  = 5
  upper   = false
  special = false
}

locals {
  name = "${var.prefix}-${random_string.suffix.result}"
}

# ---- Amazon ElastiCache for Valkey (Redis-compatible), replaces our own Redis ----

resource "random_password" "cache" {
  length           = 32
  override_special = "!&#$^<>-" # characters ElastiCache allows in an AUTH token
}

resource "aws_security_group" "cache" {
  name        = "${var.prefix}-cache"
  description = "ElastiCache: only from the proxy (EC2 gateway and ECS tasks)"
  vpc_id      = aws_vpc.main.id
}

resource "aws_vpc_security_group_ingress_rule" "cache_from_gateway" {
  count                        = var.enable_vms ? 1 : 0
  security_group_id            = aws_security_group.cache.id
  referenced_security_group_id = aws_security_group.gateway[0].id
  ip_protocol                  = "tcp"
  from_port                    = 6379
  to_port                      = 6379
}

resource "aws_vpc_security_group_ingress_rule" "cache_from_tasks" {
  count                        = var.enable_containers ? 1 : 0
  security_group_id            = aws_security_group.cache.id
  referenced_security_group_id = aws_security_group.tasks[0].id
  ip_protocol                  = "tcp"
  from_port                    = 6379
  to_port                      = 6379
}

resource "aws_elasticache_subnet_group" "cache" {
  name       = "${local.name}-cache"
  subnet_ids = aws_subnet.public[*].id
}

resource "aws_elasticache_replication_group" "cache" {
  replication_group_id = "${local.name}-cache"
  description          = "web proxy cache and client records"
  engine               = "valkey"
  engine_version       = "8.0"
  node_type            = "cache.t4g.micro" # smallest node
  num_cache_clusters   = 1                 # one node: cheaper, fine for a lab
  port                 = 6379
  subnet_group_name    = aws_elasticache_subnet_group.cache.name
  security_group_ids   = [aws_security_group.cache.id]

  transit_encryption_enabled = true # TLS
  at_rest_encryption_enabled = true
  auth_token                 = random_password.cache.result
  apply_immediately          = true
}

locals {
  redis_url = format("rediss://:%s@%s:%d",
    urlencode(random_password.cache.result),
    aws_elasticache_replication_group.cache.primary_endpoint_address,
  aws_elasticache_replication_group.cache.port)
}

# ---- Amazon ECR: one repository per service --------------------------------

resource "aws_ecr_repository" "svc" {
  for_each             = toset(["dw", "proxy", "source"])
  name                 = "${var.prefix}-${each.key}"
  image_tag_mutability = "MUTABLE" # :latest moves with every deploy
  force_delete         = true      # terraform destroy also removes the images
}

resource "aws_ecr_lifecycle_policy" "svc" {
  for_each   = aws_ecr_repository.svc
  repository = each.value.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "keep the last 10 images"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 10 }
      action       = { type = "expire" }
    }]
  })
}

# ---- GitHub Actions -> AWS without stored keys (OIDC) ----------------------

resource "aws_iam_openid_connect_provider" "github" {
  count          = var.create_github_oidc_provider ? 1 : 0
  url            = "https://token.actions.githubusercontent.com"
  client_id_list = ["sts.amazonaws.com"]
}

data "aws_iam_openid_connect_provider" "github" {
  count = var.create_github_oidc_provider ? 0 : 1
  url   = "https://token.actions.githubusercontent.com"
}

locals {
  github_oidc_arn = var.create_github_oidc_provider ? aws_iam_openid_connect_provider.github[0].arn : data.aws_iam_openid_connect_provider.github[0].arn

  # Subjects GitHub may put in the token for the main branch: the immutable
  # form with ids (current default) and the older name-only form.
  github_owner = split("/", var.github_repo)[0]
  github_name  = split("/", var.github_repo)[1]
  github_ids   = split("/", var.github_repo_ids)
  github_subjects = [
    "repo:${local.github_owner}@${local.github_ids[0]}/${local.github_name}@${local.github_ids[1]}:ref:refs/heads/main",
    "repo:${var.github_repo}:ref:refs/heads/main",
  ]
}

resource "aws_iam_role" "github_deploy" {
  name = "${local.name}-github-deploy"
  # Only the main branch of this repository (checked by its immutable ids) may take this role.
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = local.github_oidc_arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = {
        StringEquals = {
          "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
          "token.actions.githubusercontent.com:sub" = local.github_subjects
        }
      }
    }]
  })
}

# Least privilege: push to our three repositories, roll out our ECS services.
resource "aws_iam_role_policy" "github_deploy" {
  name = "deploy"
  role = aws_iam_role.github_deploy.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["ecr:GetAuthorizationToken"], Resource = "*" },
      {
        Effect = "Allow"
        Action = [
          "ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:CompleteLayerUpload",
          "ecr:GetDownloadUrlForLayer", "ecr:InitiateLayerUpload", "ecr:PutImage", "ecr:UploadLayerPart",
        ]
        Resource = [for r in aws_ecr_repository.svc : r.arn]
      },
      {
        Effect = "Allow"
        Action = [
          "ecs:DescribeServices", "ecs:DescribeTaskDefinition", "ecs:RegisterTaskDefinition",
          "ecs:UpdateService", "ecs:ListServices", "elasticloadbalancing:DescribeLoadBalancers",
        ]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = "iam:PassRole"
        Resource = "arn:aws:iam::*:role/${local.name}-ecs-*"
      },
    ]
  })
}
