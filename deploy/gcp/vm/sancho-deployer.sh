#!/usr/bin/env bash
# Sancho deployer agent for GCE (runs as a systemd service on the VM).
#
# Watches the instance metadata and rolls out whenever "sancho-version" or "sancho-deploy-id"
# changes (deploy/gcp/deploy.sh sets both; a new deploy-id forces a rollout of the same
# version, e.g. to apply a new domain or a new Secret Manager version of the .env):
#   1. downloads the release bundle gs://<bucket>/releases/<version>/bundle.tgz
#   2. loads the .env from Secret Manager, generating and storing it on first run
#   3. re-reads the domain, logs Docker in to Artifact Registry and runs `compose up -d`,
#      which recreates every container whose configuration changed
#   4. reports the outcome in guest attribute sancho/status:
#      "deployed <version> id=<deploy-id>" / "failed <version> id=<deploy-id>: ..."
#
# Uses only the metadata server and Google REST APIs (curl + python3); no gcloud needed.
set -uo pipefail

MD=http://metadata.google.internal/computeMetadata/v1
DATA_DIR=${SANCHO_DATA_DIR:-/mnt/sancho}
RELEASES=/opt/sancho/releases
STATE="$DATA_DIR/deployed-version"
STATE_ID="$DATA_DIR/deployed-deploy-id"
mkdir -p "$RELEASES"

log() { echo "sancho-deployer: $*" | systemd-cat -t sancho-deployer 2>/dev/null || echo "sancho-deployer: $*"; }
md() { curl -sf -H 'Metadata-Flavor: Google' "$MD/$1"; }
attr() { md "instance/attributes/$1"; }
token() { md "instance/service-accounts/default/token" | python3 -c 'import sys,json;print(json.load(sys.stdin)["access_token"])'; }
report() {
  curl -sf -X PUT -H 'Metadata-Flavor: Google' --data "$1" "$MD/instance/guest-attributes/sancho/status" >/dev/null || true
  log "$1"
}

PROJECT=$(md project/project-id)

# Prints the decoded .env from Secret Manager, or nothing if the secret has no version yet.
fetch_env() {
  local secret=$1 out code
  out=$(mktemp)
  code=$(curl -s -o "$out" -w '%{http_code}' -H "Authorization: Bearer $(token)" \
    "https://secretmanager.googleapis.com/v1/projects/$PROJECT/secrets/$secret/versions/latest:access")
  if [[ $code == 200 ]]; then
    python3 -c 'import sys,json,base64;print(base64.b64decode(json.load(open(sys.argv[1]))["payload"]["data"]).decode(),end="")' "$out"
  elif [[ $code != 404 ]]; then
    rm -f "$out"
    return 1
  fi
  rm -f "$out"
}

store_env() {
  local secret=$1 file=$2
  python3 -c 'import sys,json,base64;print(json.dumps({"payload":{"data":base64.b64encode(open(sys.argv[1],"rb").read()).decode()}}))' "$file" |
    curl -sf -X POST -H "Authorization: Bearer $(token)" -H 'Content-Type: application/json' --data @- \
      "https://secretmanager.googleapis.com/v1/projects/$PROJECT/secrets/$secret:addVersion" >/dev/null
}

deploy() {
  local version=$1 deploy_id=$2 bucket secret domain prefix registry dir env_file content
  bucket=$(attr sancho-releases-bucket) && secret=$(attr sancho-env-secret) && domain=$(attr sancho-domain) &&
    prefix=$(attr sancho-image-prefix) && registry=$(attr sancho-registry-host) || { echo "missing instance metadata"; return 1; }
  [[ $version =~ ^[A-Za-z0-9._-]+$ ]] || { echo "invalid version"; return 1; }

  dir="$RELEASES/$version"
  if [[ ! -f $dir/compose.yaml ]]; then
    mkdir -p "$dir"
    curl -sf -H "Authorization: Bearer $(token)" -o "$dir/bundle.tgz" \
      "https://storage.googleapis.com/storage/v1/b/$bucket/o/releases%2F$version%2Fbundle.tgz?alt=media" ||
      { echo "bundle download failed"; return 1; }
    tar -xzf "$dir/bundle.tgz" -C "$dir" || { echo "bundle extract failed"; return 1; }
  fi

  # Secrets: Secret Manager is the source of truth; the file on disk is a cache for compose.
  env_file="$DATA_DIR/.env"
  content=$(fetch_env "$secret") || { echo "secret manager unavailable"; return 1; }
  umask 077
  if [[ -n $content ]]; then
    printf '%s\n' "$content" > "$env_file"
  else
    rm -f "$env_file"
    SANCHO_DATA_DIR=$DATA_DIR SANCHO_DOMAIN=$domain bash "$dir/deploy/vm/init-env.sh" >/dev/null || { echo "init-env failed"; return 1; }
    store_env "$secret" "$env_file" || { echo "storing secrets failed"; return 1; }
    log "generated secrets and stored them in Secret Manager ($secret)"
  fi

  token | docker login -u oauth2accesstoken --password-stdin "https://$registry" >/dev/null 2>&1 ||
    { echo "registry login failed"; return 1; }

  # Shell variables override values from --env-file during compose interpolation.
  export SANCHO_VERSION=$version SANCHO_IMAGE_PREFIX=$prefix SANCHO_DOMAIN=$domain SANCHO_DATA_DIR=$DATA_DIR
  local compose=(docker compose -p sancho --project-directory "$dir" -f "$dir/compose.yaml" -f "$dir/deploy/compose/compose.prod.yaml" --env-file "$env_file")
  "${compose[@]}" pull --quiet 2>&1 | tail -5 || { echo "image pull failed"; return 1; }
  "${compose[@]}" up -d --remove-orphans 2>&1 | tail -5 || { echo "compose up failed"; return 1; }

  ln -sfn "$dir" "$RELEASES/current"
  echo "$version" > "$STATE"
  echo "$deploy_id" > "$STATE_ID"
  # Keep the five most recent releases on disk.
  ls -1dt "$RELEASES"/*/ 2>/dev/null | tail -n +6 | xargs -r rm -rf
}

# Prints the version and deploy id (one per line) from an instance/attributes/?recursive=true
# JSON document.
wanted() {
  python3 -c 'import sys,json
a=json.load(sys.stdin)
print(a.get("sancho-version",""))
print(a.get("sancho-deploy-id",""))'
}

running() { docker compose -p sancho ps --status running -q 2>/dev/null | grep -q .; }

etag=0 last_status=""
while true; do
  headers=$(mktemp)
  body=$(curl -s -D "$headers" -H 'Metadata-Flavor: Google' \
    "$MD/instance/attributes/?recursive=true&wait_for_change=true&timeout_sec=300&last_etag=$etag")
  code=$(head -1 "$headers" | awk '{print $2}')
  new_etag=$(grep -i '^etag:' "$headers" | awk '{print $2}' | tr -d '\r')
  rm -f "$headers"
  if [[ $code != 200 ]]; then
    sleep 5
    continue
  fi
  [[ -n $new_etag ]] && etag=$new_etag
  version="" deploy_id=""
  { read -r version; read -r deploy_id; } < <(printf '%s' "$body" | wanted) || true
  if [[ -z ${version:-} ]]; then
    continue # sancho-version not set yet: nothing to deploy
  fi
  [[ $deploy_id =~ ^[A-Za-z0-9._-]*$ ]] || deploy_id=invalid
  current=$(cat "$STATE" 2>/dev/null || true)
  current_id=$(cat "$STATE_ID" 2>/dev/null || true)
  if [[ $version == "$current" && $deploy_id == "$current_id" ]] && running; then
    status="deployed $version id=$deploy_id"
    if [[ $status != "$last_status" ]]; then
      report "$status"
      last_status=$status
    fi
    continue
  fi
  report "deploying $version id=$deploy_id"
  if err=$(deploy "$version" "$deploy_id" 2>&1); then
    last_status="deployed $version id=$deploy_id"
  else
    last_status="failed $version id=$deploy_id: $(echo "$err" | tail -1)"
    report "$last_status"
    sleep 30
    continue
  fi
  report "$last_status"
done
