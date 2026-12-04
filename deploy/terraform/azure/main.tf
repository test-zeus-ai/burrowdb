# burrowDB on Azure: an AKS cluster and Azure Database for PostgreSQL Flexible Server 17 on a delegated subnet,
# then the Helm chart.
#
# Azure Blob Storage has no S3-compatible API, so files and backups go to the chart's in-cluster MinIO on premium
# managed disks. Point s3.* at any external S3-compatible store instead if you have one.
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
variable "db_sku" {
  type    = string
  default = "GP_Standard_D2ds_v5"
}
variable "node_vm_size" {
  type    = string
  default = "Standard_D4ds_v5"
}

provider "azurerm" {
  features {}
}

locals {
  image_repo = split(":", var.image)[0]
  image_tag  = try(split(":", var.image)[1], "latest")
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
  administrator_login           = "burrow"
  administrator_password        = random_password.db.result
  zone                          = "1"
  depends_on                    = [azurerm_private_dns_zone_virtual_network_link.pg]
}

resource "azurerm_postgresql_flexible_server_configuration" "jit" {
  name      = "jit"
  server_id = azurerm_postgresql_flexible_server.pg.id
  value     = "off"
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
  name             = "burrowdb"
  namespace        = "burrowdb"
  create_namespace = true
  chart            = "${path.module}/chart"
  wait             = true
  timeout          = 900
  depends_on       = [azurerm_postgresql_flexible_server_configuration.jit]

  values = [yamlencode({
    image     = { repository = local.image_repo, tag = local.image_tag }
    api       = { replicas = var.api_replicas }
    appURL    = var.app_url
    superuser = { email = var.superuser_email }
    service   = { type = "LoadBalancer" }
    postgres  = { host = azurerm_postgresql_flexible_server.pg.fqdn, password = random_password.db.result, sslmode = "require" }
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
