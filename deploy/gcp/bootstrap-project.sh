#!/usr/bin/env bash
# One-time setup of a dedicated GCP project for Sancho, then `terraform init`.
#
#   PROJECT_ID=sancho-prod-123 REGION=europe-west1 \
#     deploy/gcp/bootstrap-project.sh
#
# - Uses an existing project by default. To create one, set CREATE_PROJECT=1 (needs a user
#   account or an organization; service accounts cannot create projects without a parent).
#   BILLING_ACCOUNT links billing.
# - Enables the APIs Terraform needs to start, and creates the Terraform state bucket
#   gs://$PROJECT_ID-tfstate (versioned).
set -euo pipefail

: "${PROJECT_ID:?set PROJECT_ID}"
REGION=${REGION:-europe-west1}
TERRAFORM=${TERRAFORM:-terraform}
cd "$(dirname "$0")"

if [[ -n ${CREATE_PROJECT:-} ]]; then
  echo "creating project $PROJECT_ID"
  gcloud projects create "$PROJECT_ID" --name="Sancho" ${PARENT:+--folder="$PARENT"}
fi
if [[ -n ${BILLING_ACCOUNT:-} ]]; then
  gcloud billing projects link "$PROJECT_ID" --billing-account="$BILLING_ACCOUNT"
fi

# Service Usage works before other APIs are enabled; a failure here means the project is
# missing or the account has no access to it.
if ! gcloud services enable --project="$PROJECT_ID" --quiet \
  serviceusage.googleapis.com cloudresourcemanager.googleapis.com storage.googleapis.com \
  iam.googleapis.com compute.googleapis.com; then
  echo "cannot enable APIs in $PROJECT_ID: check the project id, billing, and that $(gcloud config get-value account 2>/dev/null) has roles/owner there" >&2
  exit 1
fi

STATE_BUCKET="$PROJECT_ID-tfstate"
if ! gcloud storage buckets describe "gs://$STATE_BUCKET" --project="$PROJECT_ID" >/dev/null 2>&1; then
  gcloud storage buckets create "gs://$STATE_BUCKET" --project="$PROJECT_ID" --location="$REGION" \
    --uniform-bucket-level-access --public-access-prevention
  gcloud storage buckets update "gs://$STATE_BUCKET" --versioning
fi

if [[ ! -f terraform/terraform.tfvars ]]; then
  cat > terraform/terraform.tfvars <<EOF
project_id = "$PROJECT_ID"
region     = "$REGION"
zone       = "$REGION-b"
# domain   = "sancho.example.com"   # optional: A record -> public_ip; default <ip>.sslip.io
EOF
  echo "wrote deploy/gcp/terraform/terraform.tfvars"
fi

"$TERRAFORM" -chdir=terraform init -backend-config="bucket=$STATE_BUCKET"
echo
echo "Next: $TERRAFORM -chdir=deploy/gcp/terraform apply   then   deploy/gcp/deploy.sh"
