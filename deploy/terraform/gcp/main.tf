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
  type    = string
  default = "ghcr.io/test-zeus-ai/burrowdb:latest"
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

provider "google" {
  project = var.project
  region  = var.region
}

locals {
  image_repo = split(":", var.image)[0]
  image_tag  = try(split(":", var.image)[1], "latest")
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
  deletion_protection = true
  depends_on          = [google_project_service.apis]
}

resource "random_password" "db" {
  length  = 32
  special = false
}

resource "google_sql_database_instance" "pg" {
  name                = var.name
  database_version    = "POSTGRES_17"
  region              = var.region
  deletion_protection = true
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
  }
}

resource "google_sql_user" "burrow" {
  name     = "burrow"
  instance = google_sql_database_instance.pg.name
  password = random_password.db.result
}

resource "google_storage_bucket" "files" {
  name                        = "${var.project}-${var.name}-files"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
}

resource "google_service_account" "s3" {
  account_id   = "${var.name}-files"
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
  name             = "burrowdb"
  namespace        = "burrowdb"
  create_namespace = true
  chart            = "${path.module}/chart"
  wait             = true
  timeout          = 900
  depends_on       = [google_sql_user.burrow, google_storage_bucket_iam_member.s3]

  values = [yamlencode({
    image     = { repository = local.image_repo, tag = local.image_tag }
    api       = { replicas = var.api_replicas }
    appURL    = var.app_url
    superuser = { email = var.superuser_email }
    service   = { type = "LoadBalancer" }
    postgres  = { host = google_sql_database_instance.pg.private_ip_address, password = random_password.db.result, sslmode = "require" }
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
