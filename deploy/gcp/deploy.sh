#!/usr/bin/env bash
# Builds the current checkout with Cloud Build and rolls the GCE VM to it.
#
#   deploy/gcp/deploy.sh            # version = git commit (+ -dirty-<time> for local changes)
#   VERSION=v0.2.0 deploy/gcp/deploy.sh
#   SKIP_BUILD=1 VERSION=<existing> deploy/gcp/deploy.sh   # roll back / forward to a built version
#
# Every run sets a fresh sancho-deploy-id, so the VM always redeploys: running it with the
# current version applies a new domain (Terraform) or a new Secret Manager version of the .env.
#
# Reads project, bucket, instance, etc. from the Terraform outputs.
set -euo pipefail
cd "$(dirname "$0")/../.."
TERRAFORM=${TERRAFORM:-terraform}
TF_DIR=deploy/gcp/terraform

out() { "$TERRAFORM" -chdir="$TF_DIR" output -raw "$1"; }
PROJECT=$(out project_id)
REGION=$(out region)
ZONE=$(out zone)
INSTANCE=$(out instance_name)
BUCKET=$(out releases_bucket)
REPO=$(out artifact_repository)
BUILD_SA=$(out build_service_account)
URL=$(out url)

if [[ -z ${VERSION:-} ]]; then
  VERSION=$(git rev-parse --short=12 HEAD)
  [[ -z $(git status --porcelain) ]] || VERSION="$VERSION-dirty-$(date +%s)"
fi
[[ $VERSION =~ ^[A-Za-z0-9._-]+$ ]] || { echo "invalid VERSION: $VERSION" >&2; exit 1; }

if [[ -z ${SKIP_BUILD:-} ]]; then
  echo "building $VERSION with Cloud Build in $PROJECT"
  gcloud builds submit . \
    --project="$PROJECT" --region="$REGION" \
    --config=deploy/gcp/cloudbuild.yaml \
    --service-account="projects/$PROJECT/serviceAccounts/$BUILD_SA" \
    --substitutions="_REGION=$REGION,_REPO=$REPO,_BUCKET=$BUCKET,_VERSION=$VERSION,_COMMIT=$(git rev-parse HEAD)"
fi

DEPLOY_ID=$(date -u +%Y%m%dT%H%M%SZ)-$RANDOM
echo "rolling $INSTANCE to $VERSION (deploy $DEPLOY_ID)"
gcloud compute instances add-metadata "$INSTANCE" --project="$PROJECT" --zone="$ZONE" \
  --metadata="sancho-version=$VERSION,sancho-deploy-id=$DEPLOY_ID"

status=""
for _ in $(seq 1 90); do
  status=$(gcloud compute instances get-guest-attributes "$INSTANCE" --project="$PROJECT" --zone="$ZONE" \
    --query-path=sancho/status --format='value(value)' 2>/dev/null || true)
  case "$status" in
    "deployed $VERSION id=$DEPLOY_ID") echo "deployed $VERSION -> $URL"; exit 0 ;;
    "failed $VERSION id=$DEPLOY_ID"*) echo "$status" >&2; exit 1 ;;
  esac
  sleep 10
done
echo "timed out waiting for the VM (last status: ${status:-none}). Logs:" >&2
echo "  gcloud compute ssh $INSTANCE --zone=$ZONE --project=$PROJECT --tunnel-through-iap -- journalctl -u sancho-deployer -n 100" >&2
exit 1
