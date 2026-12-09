# Stage B - containers: the same services as Docker images on ECS Fargate.
#
#   internet --HTTP--> ALB --> proxy service (2 tasks) --> dw1 / dw2 / dw3 services (1 task each)
#                                    \--TLS--> ElastiCache                ^
#   source-a, source-b services -----> proxy.webproxy.local --------------/
#
# Tasks find each other with private DNS (Cloud Map): dw1.webproxy.local, ...

locals {
  ca_count  = var.enable_containers ? 1 : 0
  namespace = "${var.prefix}.local"
  dw_nodes  = var.enable_containers ? toset(["dw1", "dw2", "dw3"]) : toset([])
  sources = var.enable_containers ? {
    source-a = "data/source-a.json"
    source-b = "data/source-b.xml"
  } : {}
  image = { for k, r in aws_ecr_repository.svc : k => "${r.repository_url}:${var.image_tag}" }
}

resource "aws_ecs_cluster" "main" {
  count = local.ca_count
  name  = local.name
}

resource "aws_cloudwatch_log_group" "ecs" {
  count             = local.ca_count
  name              = "/ecs/${local.name}"
  retention_in_days = 7
}

resource "aws_service_discovery_private_dns_namespace" "main" {
  count = local.ca_count
  name  = local.namespace
  vpc   = aws_vpc.main.id
}

resource "aws_service_discovery_service" "svc" {
  for_each = var.enable_containers ? toset(["dw1", "dw2", "dw3", "proxy"]) : toset([])
  name     = each.key
  dns_config {
    namespace_id   = aws_service_discovery_private_dns_namespace.main[0].id
    routing_policy = "MULTIVALUE"
    dns_records {
      type = "A"
      ttl  = 10
    }
  }
  force_destroy = true
}

# ---- secret and roles ------------------------------------------------------

resource "aws_ssm_parameter" "redis_url" {
  count = local.ca_count
  name  = "/${local.name}/redis-url"
  type  = "SecureString"
  value = local.redis_url
}

# Used by ECS itself to pull images, write logs and read the secret.
resource "aws_iam_role" "ecs_exec" {
  count = local.ca_count
  name  = "${local.name}-ecs-exec"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ecs-tasks.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy_attachment" "ecs_exec" {
  count      = local.ca_count
  role       = aws_iam_role.ecs_exec[0].name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}

resource "aws_iam_role_policy" "ecs_exec_secret" {
  count = local.ca_count
  name  = "read-redis-url"
  role  = aws_iam_role.ecs_exec[0].id
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = ["ssm:GetParameters"], Resource = aws_ssm_parameter.redis_url[0].arn }]
  })
}

# ---- network ---------------------------------------------------------------

resource "aws_security_group" "alb" {
  count       = local.ca_count
  name        = "${var.prefix}-alb"
  description = "Load balancer: HTTP from anyone"
  vpc_id      = aws_vpc.main.id
}

resource "aws_vpc_security_group_ingress_rule" "alb_http" {
  count             = local.ca_count
  security_group_id = aws_security_group.alb[0].id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "tcp"
  from_port         = 80
  to_port           = 80
}

resource "aws_security_group" "tasks" {
  count       = local.ca_count
  name        = "${var.prefix}-tasks"
  description = "ECS tasks: proxy from the ALB, everything between tasks"
  vpc_id      = aws_vpc.main.id
}

resource "aws_vpc_security_group_ingress_rule" "tasks_from_alb" {
  count                        = local.ca_count
  security_group_id            = aws_security_group.tasks[0].id
  referenced_security_group_id = aws_security_group.alb[0].id
  ip_protocol                  = "tcp"
  from_port                    = 8080
  to_port                      = 8080
}

resource "aws_vpc_security_group_ingress_rule" "tasks_internal" {
  count                        = local.ca_count
  security_group_id            = aws_security_group.tasks[0].id
  referenced_security_group_id = aws_security_group.tasks[0].id
  ip_protocol                  = "tcp"
  from_port                    = 8080
  to_port                      = 8081
}

resource "aws_vpc_security_group_egress_rule" "ca_all" {
  for_each          = var.enable_containers ? { alb = aws_security_group.alb[0].id, tasks = aws_security_group.tasks[0].id } : {}
  security_group_id = each.value
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

resource "aws_lb" "proxy" {
  count              = local.ca_count
  name               = "${local.name}-alb"
  load_balancer_type = "application"
  subnets            = aws_subnet.public[*].id
  security_groups    = [aws_security_group.alb[0].id]
}

resource "aws_lb_target_group" "proxy" {
  count       = local.ca_count
  name        = "${local.name}-proxy"
  port        = 8080
  protocol    = "HTTP"
  target_type = "ip"
  vpc_id      = aws_vpc.main.id

  deregistration_delay = 10
  health_check {
    path                = "/proxy/stats" # answered by the proxy itself
    healthy_threshold   = 2
    unhealthy_threshold = 3
    interval            = 10
  }
}

resource "aws_lb_listener" "http" {
  count             = local.ca_count
  load_balancer_arn = aws_lb.proxy[0].arn
  port              = 80
  protocol          = "HTTP"
  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.proxy[0].arn
  }
}

# ---- task definitions ------------------------------------------------------

locals {
  log_options = var.enable_containers ? {
    "awslogs-group"         = aws_cloudwatch_log_group.ecs[0].name
    "awslogs-region"        = var.region
    "awslogs-stream-prefix" = "app"
  } : {}

  # name => container settings
  tasks = merge(
    { for n in local.dw_nodes : n => {
      image = local.image["dw"]
      port  = 8081
      command = [
        "-addr", ":8081", "-name", n, "-delay", var.dw_delay,
        "-peers", join(",", [for p in ["dw1", "dw2", "dw3"] : "http://${p}.${local.namespace}:8081" if p != n]),
      ]
      secrets = []
    } },
    var.enable_containers ? { proxy = {
      image = local.image["proxy"]
      port  = 8080
      command = [
        "-addr", ":8080", "-ttl", var.cache_ttl,
        "-backends", join(",", [for p in ["dw1", "dw2", "dw3"] : "http://${p}.${local.namespace}:8081"]),
        # the load balancer connects from inside the VPC and adds X-Forwarded-For
        "-trusted-proxies", aws_vpc.main.cidr_block,
      ]
      secrets = [{ name = "REDIS_URL", valueFrom = aws_ssm_parameter.redis_url[0].arn }]
    } } : {},
    { for n, file in local.sources : n => {
      image   = local.image["source"]
      port    = null
      command = ["-file", file, "-target", "http://proxy.${local.namespace}:8080", "-name", n]
      secrets = []
    } },
  )
}

resource "aws_ecs_task_definition" "svc" {
  for_each                 = local.tasks
  family                   = "${local.name}-${each.key}"
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = 256 # 0.25 vCPU, the smallest Fargate size
  memory                   = 512
  execution_role_arn       = aws_iam_role.ecs_exec[0].arn

  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "X86_64"
  }

  container_definitions = jsonencode([{
    name         = each.key
    image        = each.value.image
    essential    = true
    command      = each.value.command # arguments for the ENTRYPOINT /app/app
    secrets      = each.value.secrets
    portMappings = each.value.port == null ? [] : [{ containerPort = each.value.port, protocol = "tcp" }]
    logConfiguration = {
      logDriver = "awslogs"
      options   = local.log_options
    }
  }])
}

# ---- services --------------------------------------------------------------

resource "aws_ecs_service" "svc" {
  for_each        = local.tasks
  name            = each.key
  cluster         = aws_ecs_cluster.main[0].id
  task_definition = aws_ecs_task_definition.svc[each.key].arn
  launch_type     = "FARGATE"
  # DW nodes keep data in memory: one task each, they replicate to each other.
  desired_count = each.key == "proxy" ? var.proxy_count : 1

  network_configuration {
    subnets          = aws_subnet.public[*].id
    security_groups  = [aws_security_group.tasks[0].id]
    assign_public_ip = true # to pull from ECR without a (paid) NAT gateway
  }

  dynamic "service_registries" {
    for_each = contains(["dw1", "dw2", "dw3", "proxy"], each.key) ? [1] : []
    content {
      registry_arn = aws_service_discovery_service.svc[each.key].arn
    }
  }

  dynamic "load_balancer" {
    for_each = each.key == "proxy" ? [1] : []
    content {
      target_group_arn = aws_lb_target_group.proxy[0].arn
      container_name   = "proxy"
      container_port   = 8080
    }
  }

  depends_on = [aws_lb_listener.http, aws_iam_role_policy_attachment.ecs_exec]

  lifecycle {
    # The CD pipeline registers a new task definition (new image) on every deploy.
    ignore_changes = [task_definition]
  }
}
