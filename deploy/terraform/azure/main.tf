# burrowDB on Azure: an AKS cluster and Azure Database for PostgreSQL Flexible Server 17 on a delegated subnet,
# then the Helm chart.
#
# Azure Blob Storage has no S3-compatible API, so files and backups go to the chart's in-cluster MinIO: one replica on
# one premium managed disk, holding every file and every backup, from an image that no longer receives updates. That
# is dev-grade storage: losing the disk loses both. For production, point s3.* at an external S3-compatible store and
# keep backups somewhere else (docs/guide/clouds.md).
#
#   ARM_SUBSCRIPTION_ID=... burrow up azure
#   ARM_SUBSCRIPTION_ID=... burrow up azure --apply --yes

terraform {
  required_version = ">= 1.6"
  required_providers {
    azurerm = { source = "hashicorp/azurerm", version = "~> 4.0" }
    helm    = { source = "hashicorp/helm", version = "~> 2.17" }
    random  = { source = "hashicorp/random", version = "~> 3.6" }
  }
}

variable "location" {
  type    = string
  default = "eastus"
}
variable "name" {
  type    = string
  default = "burrowdb"
}
variable "image" {
  description = "Image reference: repo:tag, repo@sha256:digest or repo:tag@sha256:digest (registry ports are fine)."
  type        = string
  default     = "ghcr.io/test-zeus-ai/burrowdb:0.1.1"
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
variable "db_sku" {
  type    = string
  default = "GP_Standard_D2ds_v5"
}
variable "node_vm_size" {
  type    = string
  default = "Standard_D4ds_v5"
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
variable "high_availability" {
  description = "Zone-redundant high availability for the PostgreSQL server (a standby in a second zone, roughly doubles its cost)."
  type        = bool
  default     = false
}

provider "azurerm" {
  features {}
}

locals {
  # repo[:tag][@digest]; a ":" before the last "/" is a registry port, not a tag.
  image_parts = regex("^(?P<repo>[^@]+?)(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(?:@(?P<digest>sha256:[a-f0-9]{64}))?$", var.image)
  image = {
    repository = local.image_parts.repo
    tag        = local.image_parts.tag == null ? "latest" : local.image_parts.tag
    digest     = local.image_parts.digest == null ? "" : local.image_parts.digest
  }
  lb_annotations = var.public_lb ? {} : { "service.beta.kubernetes.io/azure-load-balancer-internal" = "true" }
}

resource "azurerm_resource_group" "rg" {
  name     = var.name
  location = var.location
}

resource "azurerm_virtual_network" "vnet" {
  name                = var.name
  location            = azurerm_resource_group.rg.location
  resource_group_name = azurerm_resource_group.rg.name
  address_space       = ["10.42.0.0/16"]
}

resource "azurerm_subnet" "aks" {
  name                 = "aks"
  resource_group_name  = azurerm_resource_group.rg.name
  virtual_network_name = azurerm_virtual_network.vnet.name
  address_prefixes     = ["10.42.0.0/20"]
}

resource "azurerm_subnet" "pg" {
  name                 = "postgres"
  resource_group_name  = azurerm_resource_group.rg.name
  virtual_network_name = azurerm_virtual_network.vnet.name
  address_prefixes     = ["10.42.16.0/24"]
  delegation {
    name = "postgres"
    service_delegation {
      name    = "Microsoft.DBforPostgreSQL/flexibleServers"
      actions = ["Microsoft.Network/virtualNetworks/subnets/join/action"]
    }
  }
}

resource "azurerm_private_dns_zone" "pg" {
  name                = "${var.name}.private.postgres.database.azure.com"
  resource_group_name = azurerm_resource_group.rg.name
}

resource "azurerm_private_dns_zone_virtual_network_link" "pg" {
  name                  = var.name
  resource_group_name   = azurerm_resource_group.rg.name
  private_dns_zone_name = azurerm_private_dns_zone.pg.name
  virtual_network_id    = azurerm_virtual_network.vnet.id
}

resource "azurerm_kubernetes_cluster" "aks" {
  name                = var.name
  location            = azurerm_resource_group.rg.location
  resource_group_name = azurerm_resource_group.rg.name
  dns_prefix          = var.name
  default_node_pool {
    name                 = "default"
    vm_size              = var.node_vm_size
    vnet_subnet_id       = azurerm_subnet.aks.id
    auto_scaling_enabled = true
    min_count            = 2
    max_count            = 6
  }
  network_profile {
    network_plugin = "azure"
    service_cidr   = "10.43.0.0/16"
    dns_service_ip = "10.43.0.10"
  }
  identity {
    type = "SystemAssigned"
  }
  # An allow-list for the API server; ["0.0.0.0/0"] leaves it open (AKS takes no block for that).
  dynamic "api_server_access_profile" {
    for_each = contains(var.api_allowed_cidrs, "0.0.0.0/0") ? [] : [1]
    content {
      authorized_ip_ranges = var.api_allowed_cidrs
    }
  }
}

# The administrator login (burrow_admin, azure_pg_admin) is used only by the chart's db-bootstrap init container to
# create the app role "burrow" (LOGIN CREATEDB) and its databases; burrowDB always connects as "burrow".
resource "random_password" "db_admin" {
  length  = 32
  special = false
}
resource "random_password" "db" {
  length  = 32
  special = false
}

resource "azurerm_postgresql_flexible_server" "pg" {
  name                          = "${var.name}-pg"
  location                      = azurerm_resource_group.rg.location
  resource_group_name           = azurerm_resource_group.rg.name
  version                       = "17"
  sku_name                      = var.db_sku
  storage_mb                    = 65536
  auto_grow_enabled             = true
  backup_retention_days         = 7
  delegated_subnet_id           = azurerm_subnet.pg.id
  private_dns_zone_id           = azurerm_private_dns_zone.pg.id
  public_network_access_enabled = false
  administrator_login           = "burrow_admin"
  administrator_password        = random_password.db_admin.result
  zone                          = "1"
  depends_on                    = [azurerm_private_dns_zone_virtual_network_link.pg]
  dynamic "high_availability" {
    for_each = var.high_availability ? [1] : []
    content {
      mode                      = "ZoneRedundant"
      standby_availability_zone = "2"
    }
  }
}

resource "azurerm_postgresql_flexible_server_configuration" "jit" {
  name      = "jit"
  server_id = azurerm_postgresql_flexible_server.pg.id
  value     = "off"
}

resource "azurerm_postgresql_flexible_server_configuration" "idle_in_transaction" {
  name      = "idle_in_transaction_session_timeout"
  server_id = azurerm_postgresql_flexible_server.pg.id
  value     = "60000"
}

# Azure only lets allow-listed extensions be created; burrowDB's migrations create pgcrypto.
resource "azurerm_postgresql_flexible_server_configuration" "extensions" {
  name      = "azure.extensions"
  server_id = azurerm_postgresql_flexible_server.pg.id
  value     = "PGCRYPTO"
}

provider "helm" {
  kubernetes {
    host                   = azurerm_kubernetes_cluster.aks.kube_config[0].host
    client_certificate     = base64decode(azurerm_kubernetes_cluster.aks.kube_config[0].client_certificate)
    client_key             = base64decode(azurerm_kubernetes_cluster.aks.kube_config[0].client_key)
    cluster_ca_certificate = base64decode(azurerm_kubernetes_cluster.aks.kube_config[0].cluster_ca_certificate)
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
  depends_on = [
    azurerm_postgresql_flexible_server_configuration.jit,
    azurerm_postgresql_flexible_server_configuration.idle_in_transaction,
    azurerm_postgresql_flexible_server_configuration.extensions,
  ]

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
      host     = azurerm_postgresql_flexible_server.pg.fqdn
      password = random_password.db.result
      sslmode  = "require"
      admin    = { user = "burrow_admin", password = random_password.db_admin.result }
    }
    pgbouncer = { replicas = 2 }
    s3 = {
      bucket         = "burrow"
      forcePathStyle = true
      bundled        = { enabled = true, storage = "100Gi", storageClass = "managed-csi-premium" }
    }
    backups = { bucket = "burrow-backups" }
  })]
}

output "kubeconfig_command" {
  value = "az aks get-credentials --resource-group ${azurerm_resource_group.rg.name} --name ${var.name} --context ${var.name}"
}
output "postgres_host" {
  value = azurerm_postgresql_flexible_server.pg.fqdn
}
