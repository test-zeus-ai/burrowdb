# Clouds

`burrow up aws`, `burrow up gcp` and `burrow up azure` create a Kubernetes cluster, a managed PostgreSQL
and file storage with Terraform, then install the Helm chart into the new cluster.

> **Not yet applied against real accounts.** The three modules in `deploy/terraform/` pass
> `terraform validate`. Nobody has run `--apply` against a real cloud account yet. Read the plan
> carefully, expect fixes, and do not use them for production data until they have been proven.

## How it works

```bash
burrow up aws                   # terraform init + terraform plan; nothing is created
burrow up aws --apply --yes     # terraform apply; creates billable resources
```

1. The module and the chart are written to `~/.burrow/stacks/<target>` (`--dir` to change it).
   Terraform state stays in that directory, local to your machine. Keep it.
2. Without `--apply`, `burrow up` runs `terraform init` and `terraform plan -out=burrow.tfplan`, then
   stops. Review the plan.
3. `--apply` needs `--yes` as well. It runs `terraform apply -auto-approve` and prints
   `terraform output -json`.

Settings come from Terraform variables: `TF_VAR_*` in the environment, or a `terraform.tfvars` file in
the stack directory. Every module has `name` (default `burrowdb`), `image`
(default `ghcr.io/test-zeus-ai/burrowdb:latest`), `api_replicas` (default 3), `superuser_email` and
`app_url`. `burrow up` needs `terraform` on your `PATH`, plus the cloud's CLI for credentials.

The default image is not published yet. Build it (`docker build -t REGISTRY/burrowdb:TAG .`), push it to a
registry the cluster can pull from, and set `TF_VAR_image=REGISTRY/burrowdb:TAG`.

Tear down:

```bash
burrow down aws --yes           # terraform destroy -auto-approve in the stack directory
```

The databases are created with deletion protection (AWS, GCP). Turn it off in the console or the module
before `burrow down` can delete them; that is on purpose.

## AWS

```bash
aws configure            # or any credentials the AWS provider reads
TF_VAR_region=eu-west-1 TF_VAR_superuser_email=admin@example.com burrow up aws
```

Creates:

- A VPC (`10.42.0.0/16`) with private, public and database subnets in three zones, with one shared NAT for outbound traffic.
- EKS 1.34 with a managed node group of Graviton `t4g.large` nodes (2 to 6, 3 to start).
- RDS for PostgreSQL 17 (`db.t4g.medium`), gp3, encrypted, Multi-AZ, 7 days of automated backups,
  Performance Insights, deletion protection, a final snapshot, and a parameter group with `jit=0` and
  `idle_in_transaction_session_timeout=60000`. Only the cluster's nodes can reach it.
- An S3 bucket with public access blocked, and an IAM user with an access key limited to that bucket
  (the engine's S3 client signs with access keys).
- The Helm release: 3 API replicas, 2 pgbouncers, a LoadBalancer Service, PostgreSQL over TLS.

Variables: `region` (`us-east-1`), `db_instance_class` (`db.t4g.medium`), `node_instance_types`
(`["t4g.large"]`). Outputs: `kubeconfig_command`, `postgres_host`, `bucket`,
`superuser_password_command`.

## Google Cloud

```bash
gcloud auth application-default login
TF_VAR_project=my-project burrow up gcp
TF_VAR_project=my-project burrow up gcp --apply --yes
```

Creates:

- A VPC and subnet, with private services access so Cloud SQL gets an address inside the VPC.
- GKE Autopilot.
- Cloud SQL for PostgreSQL 17 (`db-custom-2-7680`), Enterprise edition, regional (high availability),
  private IP only, backups with point-in-time recovery, deletion protection, `max_connections=400`.
- A GCS bucket, a service account with access to it, and an HMAC key. Files and backups reach GCS
  through its S3-compatible XML API (`https://storage.googleapis.com`).
- The Helm release: 3 API replicas, 2 pgbouncers, a LoadBalancer Service.

Variables: `project` (required), `region` (`us-central1`), `db_tier`. Outputs: `kubeconfig_command`,
`postgres_host`, `bucket`.

## Azure

```bash
az login
ARM_SUBSCRIPTION_ID=00000000-0000-0000-0000-000000000000 burrow up azure
ARM_SUBSCRIPTION_ID=00000000-0000-0000-0000-000000000000 burrow up azure --apply --yes
```

Creates:

- A resource group, a VNet with a subnet for AKS and a delegated subnet for PostgreSQL, and a private
  DNS zone.
- AKS with an autoscaling node pool of `Standard_D4ds_v5` (2 to 6 nodes).
- Azure Database for PostgreSQL Flexible Server 17 (`GP_Standard_D2ds_v5`), private access only,
  storage auto-grow, 7 days of backups, `jit=off`.
- The Helm release: 3 API replicas, 2 pgbouncers, a LoadBalancer Service, and **in-cluster MinIO for
  files and backups** on a 100 GiB premium managed disk (`managed-csi-premium`).

**Why MinIO on Azure.** PocketBase's file storage speaks the S3 API, and Azure Blob Storage has no
S3-compatible API. So the Azure module runs the chart's bundled MinIO on premium disks instead. If you
have another S3-compatible store, point `s3.*` at it. A native Blob driver is on the
[roadmap](../../ROADMAP.md).

Variables: `location` (`eastus`), `db_sku`, `node_vm_size`. Outputs: `kubeconfig_command`,
`postgres_host`.

## After apply

```bash
cd ~/.burrow/stacks/aws
eval "$(terraform output -raw kubeconfig_command)"     # adds a kubectl context
kubectl -n burrowdb get svc burrowdb                    # EXTERNAL-IP is the LoadBalancer address
eval "$(terraform output -raw superuser_password_command)" \
  | burrow login --url http://<address> --email admin@example.com --password-stdin
burrow doctor
```

The kubectl context is named after `name` (`burrowdb`) on AWS and Azure; on GCP it is the usual
`gke_<project>_<region>_<name>`. Only the AWS module has a `superuser_password_command` output; on GCP
and Azure read the `superuser-password` key of the `burrowdb` Secret in namespace `burrowdb` the same
way.

Put TLS in front (an Ingress with a certificate, or your cloud's load balancer) before real traffic, and
set `app_url` to the public URL.
