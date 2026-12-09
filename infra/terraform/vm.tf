# Stage A - IaaS: the project on two EC2 instances.
#
#   internet --80--> [gateway: nginx -> Go proxy :8080] --private--> [dw: dw1 :8081, dw2 :8082, dw3 :8083, source-a, source-b]
#                                  \--TLS--> ElastiCache (Valkey)
#
# cloud-init (user data) prepares each instance; scripts/deploy-vms.ps1 copies
# the Go binaries and starts the services.

locals {
  vm_count   = var.enable_vms ? 1 : 0
  gateway_ip = "10.10.1.10"
  dw_ip      = "10.10.1.20"
}

data "aws_ami" "ubuntu" {
  most_recent = true
  owners      = ["099720109477"] # Canonical
  filter {
    name   = "name"
    values = ["ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"]
  }
}

resource "aws_key_pair" "admin" {
  count      = local.vm_count
  key_name   = "${local.name}-admin"
  public_key = file(pathexpand(var.ssh_public_key_path))
}

# ---- firewalls (security groups) -------------------------------------------

resource "aws_security_group" "gateway" {
  count       = local.vm_count
  name        = "${var.prefix}-gateway"
  description = "Gateway: HTTP from anyone, SSH from the admin, proxy port from the DW instance"
  vpc_id      = aws_vpc.main.id
}

resource "aws_vpc_security_group_ingress_rule" "gateway_http" {
  count             = local.vm_count
  security_group_id = aws_security_group.gateway[0].id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "tcp"
  from_port         = 80
  to_port           = 80
}

resource "aws_vpc_security_group_ingress_rule" "gateway_ssh" {
  count             = local.vm_count
  security_group_id = aws_security_group.gateway[0].id
  cidr_ipv4         = var.admin_cidr
  ip_protocol       = "tcp"
  from_port         = 22
  to_port           = 22
}

# The data sources on the DW instance talk to the proxy directly.
resource "aws_vpc_security_group_ingress_rule" "gateway_proxy_from_dw" {
  count                        = local.vm_count
  security_group_id            = aws_security_group.gateway[0].id
  referenced_security_group_id = aws_security_group.dw[0].id
  ip_protocol                  = "tcp"
  from_port                    = 8080
  to_port                      = 8080
}

resource "aws_security_group" "dw" {
  count       = local.vm_count
  name        = "${var.prefix}-dw"
  description = "DW instance: only from the gateway (DW ports and SSH)"
  vpc_id      = aws_vpc.main.id
}

resource "aws_vpc_security_group_ingress_rule" "dw_nodes" {
  count                        = local.vm_count
  security_group_id            = aws_security_group.dw[0].id
  referenced_security_group_id = aws_security_group.gateway[0].id
  ip_protocol                  = "tcp"
  from_port                    = 8081
  to_port                      = 8083
}

resource "aws_vpc_security_group_ingress_rule" "dw_ssh" {
  count                        = local.vm_count
  security_group_id            = aws_security_group.dw[0].id
  referenced_security_group_id = aws_security_group.gateway[0].id
  ip_protocol                  = "tcp"
  from_port                    = 22
  to_port                      = 22
}

resource "aws_vpc_security_group_egress_rule" "vm_all" {
  for_each          = var.enable_vms ? { gateway = aws_security_group.gateway[0].id, dw = aws_security_group.dw[0].id } : {}
  security_group_id = each.value
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

# ---- instances -------------------------------------------------------------

resource "aws_instance" "gateway" {
  count                       = local.vm_count
  ami                         = data.aws_ami.ubuntu.id
  instance_type               = var.instance_type
  key_name                    = aws_key_pair.admin[0].key_name
  subnet_id                   = aws_subnet.public[0].id
  private_ip                  = local.gateway_ip
  vpc_security_group_ids      = [aws_security_group.gateway[0].id]
  associate_public_ip_address = true
  user_data_replace_on_change = true
  user_data = templatefile("${path.module}/cloud-init/gateway.yaml.tftpl", {
    redis_url = local.redis_url
    backends  = join(",", [for p in [8081, 8082, 8083] : "http://${local.dw_ip}:${p}"])
    cache_ttl = var.cache_ttl
  })

  metadata_options {
    http_tokens = "required" # IMDSv2 only
  }
  root_block_device {
    volume_size = 10
    volume_type = "gp3"
  }
  tags = { Name = "${var.prefix}-gateway" }
}

# The DW instance has no public IP: it is reached only through the gateway.
resource "aws_instance" "dw" {
  count                       = local.vm_count
  ami                         = data.aws_ami.ubuntu.id
  instance_type               = var.instance_type
  key_name                    = aws_key_pair.admin[0].key_name
  subnet_id                   = aws_subnet.public[0].id
  private_ip                  = local.dw_ip
  vpc_security_group_ids      = [aws_security_group.dw[0].id]
  associate_public_ip_address = false
  user_data_replace_on_change = true
  user_data = templatefile("${path.module}/cloud-init/dw.yaml.tftpl", {
    proxy_url = "http://${local.gateway_ip}:8080"
    dw_delay  = var.dw_delay
  })

  metadata_options {
    http_tokens = "required"
  }
  root_block_device {
    volume_size = 10
    volume_type = "gp3"
  }
  tags = { Name = "${var.prefix}-dw" }
}

# A fixed public address that survives stop/start of the gateway.
resource "aws_eip" "gateway" {
  count    = local.vm_count
  instance = aws_instance.gateway[0].id
  domain   = "vpc"
  tags     = { Name = "${var.prefix}-gateway" }
}
