# burrowDB on AWS: a VPC, an EKS cluster, RDS for PostgreSQL 17 and an S3 bucket, then the Helm chart.
#
#   burrow up aws                 # terraform init + plan
#   burrow up aws --apply --yes   # creates billable resources
#
# Settings come from variables (TF_VAR_* or terraform.tfvars next to this file).

terraform {
  required_version = ">= 1.6"
  required_providers {
    aws    = { source = "hashicorp/aws", version = "~> 6.0" }
    helm   = { source = "hashicorp/helm", version = "~> 2.17" }
    random = { source = "hashicorp/random", version = "~> 3.6" }
  }
}

variable "region" {
  type    = string
  default = "us-east-1"
}
variable "name" {
  type    = string
  default = "burrowdb"
}
variable "image" {
  description = "Image reference: repo:tag, repo@sha256:digest or repo:tag@sha256:digest (registry ports are fine)."
  type        = string
  default     = "ghcr.io/test-zeus-ai/burrowdb:0.1.2"
  validation {
    condition     = can(regex("^[^@\\s]+?(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$", var.image))
    error_message = "image must look like registry/repo[:tag][@sha256:digest]."
  }
}
variable "api_replicas" {
  type    = number
  default = 3
}
variable "superuser_email" {
  type    = string
  default = ""
}
variable "app_url" {
  type    = string
  default = ""
}
variable "db_instance_class" {
  type    = string
  default = "db.t4g.medium"
}
variable "node_instance_types" {
  type    = list(string)
  default = ["t4g.large"]
}
variable "public_lb" {
  description = "Expose the API on an internet-facing load balancer (plain HTTP on port 80). Off: an internal load balancer reachable only inside the VPC. Put TLS in front (an Ingress) before serving real users."
  type        = bool
  default     = false
}
variable "lb_source_ranges" {
  description = "Client CIDRs allowed to reach the load balancer. Required when public_lb is true (use [\"0.0.0.0/0\"] only on purpose)."
  type        = list(string)
  default     = []
}
variable "api_allowed_cidrs" {
  description = "CIDRs allowed to reach the Kubernetes API endpoint (Terraform and kubectl run from here). Narrow it to your own addresses."
  type        = list(string)
  default     = ["0.0.0.0/0"]
}
variable "deletion_protection" {
  description = "Protect the database from deletion. Set false (and apply) before `burrow down aws`."
  type        = bool
  default     = true
}
variable "force_destroy_bucket" {
  description = "Let `terraform destroy` delete the files bucket with every file and backup in it."
  type        = bool
  default     = false
}

provider "aws" {
  region = var.region
}

data "aws_availability_zones" "available" {
  state = "available"
}

locals {
  azs = slice(data.aws_availability_zones.available.names, 0, 3)
  # repo[:tag][@digest]; a ":" before the last "/" is a registry port, not a tag.
  image_parts = regex("^(?P<repo>[^@]+?)(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(?:@(?P<digest>sha256:[a-f0-9]{64}))?$", var.image)
  image = {
    repository = local.image_parts.repo
    tag        = local.image_parts.tag == null ? "latest" : local.image_parts.tag
    digest     = local.image_parts.digest == null ? "" : local.image_parts.digest
  }
  lb_annotations = var.public_lb ? {
    "service.beta.kubernetes.io/aws-load-balancer-scheme" = "internet-facing"
    } : {
    "service.beta.kubernetes.io/aws-load-balancer-internal" = "true"
    "service.beta.kubernetes.io/aws-load-balancer-scheme"   = "internal"
  }
}

module "vpc" {
  source  = "terraform-aws-modules/vpc/aws"
  version = "~> 6.0"

  name                         = var.name
  cidr                         = "10.42.0.0/16"
  azs                          = local.azs
  private_subnets              = ["10.42.0.0/19", "10.42.32.0/19", "10.42.64.0/19"]
  public_subnets               = ["10.42.96.0/22", "10.42.100.0/22", "10.42.104.0/22"]
  database_subnets             = ["10.42.112.0/24", "10.42.113.0/24", "10.42.114.0/24"]
  enable_nat_gateway           = true
  single_nat_gateway           = true
  public_subnet_tags           = { "kubernetes.io/role/elb" = 1 }
  private_subnet_tags          = { "kubernetes.io/role/internal-elb" = 1 }
  create_database_subnet_group = true
}

module "eks" {
  source  = "terraform-aws-modules/eks/aws"
  version = "~> 21.0"

  name                                     = var.name
  kubernetes_version                       = "1.34"
  vpc_id                                   = module.vpc.vpc_id
  subnet_ids                               = module.vpc.private_subnets
  endpoint_public_access                   = true
  endpoint_public_access_cidrs             = var.api_allowed_cidrs
  enable_cluster_creator_admin_permissions = true
  addons = {
    coredns                = {}
    kube-proxy             = {}
    vpc-cni                = { before_compute = true }
    eks-pod-identity-agent = { before_compute = true }
  }
  eks_managed_node_groups = {
    default = {
      ami_type       = "AL2023_ARM_64_STANDARD"
      instance_types = var.node_instance_types
      min_size       = 2
      max_size       = 6
      desired_size   = 3
    }
  }
}

# PostgreSQL: the pods reach it from the cluster's node security group only. The master login (burrow_admin) is used
# only by the chart's db-bootstrap init container to create the app role "burrow" (LOGIN CREATEDB, no rds_superuser)
# and its databases; burrowDB itself always connects as "burrow".
resource "random_password" "db_admin" {
  length  = 32
  special = false
}
resource "random_password" "db" {
  length  = 32
  special = false
}
resource "random_id" "final_snapshot" {
  byte_length = 4
}

resource "aws_security_group" "db" {
  name   = "${var.name}-postgres"
  vpc_id = module.vpc.vpc_id
  ingress {
    from_port       = 5432
    to_port         = 5432
    protocol        = "tcp"
    security_groups = [module.eks.node_security_group_id]
  }
}

resource "aws_db_parameter_group" "pg" {
  name   = "${var.name}-pg17"
  family = "postgres17"
  parameter {
    name  = "jit"
    value = "0"
  }
  parameter {
    name  = "idle_in_transaction_session_timeout"
    value = "60000"
  }
}

resource "aws_db_instance" "pg" {
  identifier                   = var.name
  engine                       = "postgres"
  engine_version               = "17"
  instance_class               = var.db_instance_class
  allocated_storage            = 50
  max_allocated_storage        = 500
  storage_type                 = "gp3"
  storage_encrypted            = true
  username                     = "burrow_admin"
  password                     = random_password.db_admin.result
  db_subnet_group_name         = module.vpc.database_subnet_group_name
  vpc_security_group_ids       = [aws_security_group.db.id]
  parameter_group_name         = aws_db_parameter_group.pg.name
  multi_az                     = true
  backup_retention_period      = 7
  performance_insights_enabled = true
  deletion_protection          = var.deletion_protection
  skip_final_snapshot          = false
  final_snapshot_identifier    = "${var.name}-final-${random_id.final_snapshot.hex}"
}

# Files and backups. The engine's S3 client signs with static access keys only (workload identity is on the roadmap),
# so a dedicated IAM user holds one, limited to this bucket. The key also sits in Terraform state: keep the state
# private (see docs/guide/clouds.md).
resource "aws_s3_bucket" "files" {
  bucket_prefix = "${var.name}-files-"
  force_destroy = var.force_destroy_bucket
}

# Versioning keeps overwritten or deleted files and backups recoverable for 30 days.
resource "aws_s3_bucket_versioning" "files" {
  bucket = aws_s3_bucket.files.id
  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "files" {
  bucket     = aws_s3_bucket.files.id
  depends_on = [aws_s3_bucket_versioning.files]
  rule {
    id     = "expire-old-versions"
    status = "Enabled"
    filter {}
    noncurrent_version_expiration {
      noncurrent_days = 30
    }
  }
}

resource "aws_s3_bucket_policy" "files" {
  bucket     = aws_s3_bucket.files.id
  depends_on = [aws_s3_bucket_public_access_block.files]
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "DenyInsecureTransport"
      Effect    = "Deny"
      Principal = "*"
      Action    = "s3:*"
      Resource  = [aws_s3_bucket.files.arn, "${aws_s3_bucket.files.arn}/*"]
      Condition = { Bool = { "aws:SecureTransport" = "false" } }
    }]
  })
}

resource "aws_s3_bucket_public_access_block" "files" {
  bucket                  = aws_s3_bucket.files.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_iam_user" "s3" {
  name = "${var.name}-s3"
}

resource "aws_iam_user_policy" "s3" {
  user = aws_iam_user.s3.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["s3:ListBucket"], Resource = [aws_s3_bucket.files.arn] },
      { Effect = "Allow", Action = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"], Resource = ["${aws_s3_bucket.files.arn}/*"] },
    ]
  })
}

resource "aws_iam_access_key" "s3" {
  user = aws_iam_user.s3.name
}

provider "helm" {
  kubernetes {
    host                   = module.eks.cluster_endpoint
    cluster_ca_certificate = base64decode(module.eks.cluster_certificate_authority_data)
    exec {
      api_version = "client.authentication.k8s.io/v1beta1"
      command     = "aws"
      args        = ["eks", "get-token", "--cluster-name", module.eks.cluster_name, "--region", var.region]
    }
  }
}

resource "helm_release" "burrowdb" {
  lifecycle {
    precondition {
      condition     = !var.public_lb || length(var.lb_source_ranges) > 0
      error_message = "public_lb = true needs lb_source_ranges (the client CIDRs allowed in)."
    }
  }

  name             = "burrowdb"
  namespace        = "burrowdb"
  create_namespace = true
  chart            = "${path.module}/chart"
  wait             = true
  timeout          = 900

  values = [yamlencode({
    image     = local.image
    api       = { replicas = var.api_replicas }
    appURL    = var.app_url
    superuser = { email = var.superuser_email }
    service = {
      type                     = "LoadBalancer"
      annotations              = local.lb_annotations
      loadBalancerSourceRanges = var.lb_source_ranges
    }
    postgres = {
      host     = aws_db_instance.pg.address
      password = random_password.db.result
      sslmode  = "require"
      admin    = { user = "burrow_admin", password = random_password.db_admin.result }
    }
    pgbouncer = { replicas = 2 }
    s3        = { bucket = aws_s3_bucket.files.bucket, region = var.region, accessKey = aws_iam_access_key.s3.id, secret = aws_iam_access_key.s3.secret }
  })]
}

output "kubeconfig_command" {
  value = "aws eks update-kubeconfig --name ${module.eks.cluster_name} --region ${var.region} --alias ${var.name}"
}
output "postgres_host" {
  value = aws_db_instance.pg.address
}
output "bucket" {
  value = aws_s3_bucket.files.bucket
}
output "superuser_password_command" {
  value = "kubectl --context ${var.name} -n burrowdb get secret burrowdb -o jsonpath='{.data.superuser-password}' | base64 -d"
}
