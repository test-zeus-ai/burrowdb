# burrowDB on Google Cloud: a GKE Autopilot cluster, Cloud SQL for PostgreSQL 17 on a private IP, and a GCS bucket
# reached through its S3-compatible XML API with an HMAC key, then the Helm chart.
#
#   TF_VAR_project=my-project burrow up gcp
#   TF_VAR_project=my-project burrow up gcp --apply --yes

terraform {
  required_version = ">= 1.6"
  required_providers {
    google = { source = "hashicorp/google", version = "~> 7.0" }
    helm   = { source = "hashicorp/helm", version = "~> 2.17" }
    random = { source = "hashicorp/random", version = "~> 3.6" }
  }
}

variable "project" {
  type = string
}
variable "region" {
  type    = string
  default = "us-central1"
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
variable "db_tier" {
  type    = string
  default = "db-custom-2-7680"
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
  description = "Protect the GKE cluster and the Cloud SQL instance from deletion. Set false (and apply) before `burrow down gcp`."
  type        = bool
  default     = true
}
variable "force_destroy_bucket" {
  description = "Let `terraform destroy` delete the files bucket with every file and backup in it."
  type        = bool
  default     = false
}

provider "google" {
  project = var.project
  region  = var.region
}

locals {
  # repo[:tag][@digest]; a ":" before the last "/" is a registry port, not a tag.
  image_parts = regex("^(?P<repo>[^@]+?)(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(?:@(?P<digest>sha256:[a-f0-9]{64}))?$", var.image)
  image = {
    repository = local.image_parts.repo
    tag        = local.image_parts.tag == null ? "latest" : local.image_parts.tag
    digest     = local.image_parts.digest == null ? "" : local.image_parts.digest
  }
  lb_annotations = var.public_lb ? {} : { "networking.gke.io/load-balancer-type" = "Internal" }
}

resource "google_project_service" "apis" {
  for_each           = toset(["container.googleapis.com", "sqladmin.googleapis.com", "servicenetworking.googleapis.com", "storage.googleapis.com"])
  service            = each.value
  disable_on_destroy = false
}

resource "google_compute_network" "vpc" {
  name                    = var.name
  auto_create_subnetworks = false
  depends_on              = [google_project_service.apis]
}

resource "google_compute_subnetwork" "nodes" {
  name          = "${var.name}-nodes"
  network       = google_compute_network.vpc.id
  region        = var.region
  ip_cidr_range = "10.42.0.0/20"
}

# Private services access, so Cloud SQL gets an address inside the VPC.
resource "google_compute_global_address" "sql" {
  name          = "${var.name}-sql"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 20
  network       = google_compute_network.vpc.id
}

resource "google_service_networking_connection" "sql" {
  network                 = google_compute_network.vpc.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.sql.name]
}

resource "google_container_cluster" "gke" {
  name                = var.name
  location            = var.region
  enable_autopilot    = true
  network             = google_compute_network.vpc.id
  subnetwork          = google_compute_subnetwork.nodes.id
  deletion_protection = var.deletion_protection
  master_authorized_networks_config {
    dynamic "cidr_blocks" {
      for_each = var.api_allowed_cidrs
      content {
        cidr_block   = cidr_blocks.value
        display_name = "allowed-${cidr_blocks.key}"
      }
    }
  }
  depends_on = [google_project_service.apis]
}

# The built-in user burrow_admin (cloudsqlsuperuser) is used only by the chart's db-bootstrap init container to create
# the app role "burrow" (LOGIN CREATEDB, not a superuser) and its databases; burrowDB always connects as "burrow".
resource "random_password" "db_admin" {
  length  = 32
  special = false
}
resource "random_password" "db" {
  length  = 32
  special = false
}

resource "google_sql_database_instance" "pg" {
  name                = var.name
  database_version    = "POSTGRES_17"
  region              = var.region
  deletion_protection = var.deletion_protection
  depends_on          = [google_service_networking_connection.sql]
  settings {
    tier              = var.db_tier
    edition           = "ENTERPRISE"
    availability_type = "REGIONAL"
    disk_autoresize   = true
    ip_configuration {
      ipv4_enabled    = false
      private_network = google_compute_network.vpc.id
    }
    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
    }
    database_flags {
      name  = "max_connections"
      value = "400"
    }
    # Same tuning as the AWS and Azure modules (docs/guide/kubernetes.md).
    database_flags {
      name  = "jit"
      value = "off"
    }
    database_flags {
      name  = "idle_in_transaction_session_timeout"
      value = "60000"
    }
  }
}

resource "google_sql_user" "admin" {
  name     = "burrow_admin"
  instance = google_sql_database_instance.pg.name
  password = random_password.db_admin.result
}

resource "google_storage_bucket" "files" {
  name                        = "${var.project}-${var.name}-files"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = var.force_destroy_bucket
  versioning {
    enabled = true
  }
  lifecycle_rule {
    condition {
      days_since_noncurrent_time = 30
    }
    action {
      type = "Delete"
    }
  }
}

resource "google_service_account" "s3" {
  account_id   = "${trimsuffix(substr(var.name, 0, 23), "-")}-files" # service account ids are at most 30 characters
  display_name = "burrowDB file storage"
}

resource "google_storage_bucket_iam_member" "s3" {
  bucket = google_storage_bucket.files.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.s3.email}"
}

resource "google_storage_hmac_key" "s3" {
  service_account_email = google_service_account.s3.email
}

data "google_client_config" "current" {}

provider "helm" {
  kubernetes {
    host                   = "https://${google_container_cluster.gke.endpoint}"
    token                  = data.google_client_config.current.access_token
    cluster_ca_certificate = base64decode(google_container_cluster.gke.master_auth[0].cluster_ca_certificate)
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
  depends_on       = [google_sql_user.admin, google_storage_bucket_iam_member.s3]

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
      host     = google_sql_database_instance.pg.private_ip_address
      password = random_password.db.result
      sslmode  = "require"
      admin    = { user = google_sql_user.admin.name, password = random_password.db_admin.result }
    }
    pgbouncer = { replicas = 2 }
    s3 = {
      endpoint       = "https://storage.googleapis.com"
      bucket         = google_storage_bucket.files.name
      region         = "auto"
      accessKey      = google_storage_hmac_key.s3.access_id
      secret         = google_storage_hmac_key.s3.secret
      forcePathStyle = true
    }
  })]
}

output "kubeconfig_command" {
  value = "gcloud container clusters get-credentials ${var.name} --region ${var.region} --project ${var.project}"
}
output "postgres_host" {
  value = google_sql_database_instance.pg.private_ip_address
}
output "bucket" {
  value = google_storage_bucket.files.name
}
