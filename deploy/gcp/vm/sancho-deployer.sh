#!/usr/bin/env bash
# Sancho deployer agent for GCE (runs as a systemd service on the VM).
#
# Watches the instance metadata and rolls out whenever "sancho-version" or "sancho-deploy-id"
# changes (deploy/gcp/deploy.sh sets both; a new deploy-id forces a rollout of the same
# version, e.g. to apply a new domain or a new Secret Manager version of the .env):
#   1. downloads the release bundle gs://<bucket>/releases/<version>/bundle.tgz
#   2. loads the .env from Secret Manager, generating and storing it on first run, and resolves
#      sm:// references to secrets in other projects (resolve_refs)
#   3. re-reads the domain, logs Docker in to Artifact Registry and runs `compose up -d`,
#      which recreates every container whose configuration changed
#   4. reports the outcome in guest attribute sancho/status:
#      "deployed <version> id=<deploy-id>" / "failed <version> id=<deploy-id>: ..."
#
# Every minute it also writes host health to Cloud Monitoring (custom.googleapis.com/sancho/vm/*,
# alerted on by deploy/gcp/terraform/alerts.tf): disk and memory use, and check_ok{check=...},
# 1 or 0 per container plus `healthz` (Caddy, its certificate and the monitor answer
# https://<domain>/healthz on this host), `migrations` (the one-shot migrate jobs exited 0) and
# `docker`. A service listed in $DATA_DIR/monitoring-skip (one name per line) was stopped on
# purpose and reports no check.
#
# Container logs go to Cloud Logging (Docker's gcplogs driver, log "gcplogs-docker-driver"),
# unless the instance metadata key sancho-cloud-logging is FALSE; `docker logs` keeps working.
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

# Resolves secret references in the .env on stdin and prints it. A line
#   NAME=sm://projects/<project>/secrets/<secret>/versions/<version>
# is replaced by NAME='<that version's value>', read as the service account in instance
# metadata sancho-secrets-account (Terraform's "<name>-secrets"), which the VM impersonates.
# That account has no roles in this project: other projects grant it access to their secrets,
# so a secret can stay in the project that owns it. Other lines pass through unchanged.
resolve_refs() {
  local sa vm_token
  sa=$(attr sancho-secrets-account 2>/dev/null || true)
  vm_token=$(token) || return 1
  SA=$sa VM_TOKEN=$vm_token python3 -c '
import base64, json, os, re, sys, urllib.request
REF = re.compile(r"^([A-Za-z_][A-Za-z0-9_]*)=sm://(projects/[A-Za-z0-9-]+/secrets/[A-Za-z0-9_-]+/versions/[A-Za-z0-9]+)\s*$")
def call(url, token, body=None):
    req = urllib.request.Request(url, data=None if body is None else json.dumps(body).encode(),
                                 headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=30) as r:
        return json.load(r)
token = None
for line in sys.stdin.read().splitlines():
    m = REF.match(line)
    if not m:
        if re.match(r"^[A-Za-z_][A-Za-z0-9_]*=sm://", line):
            sys.exit(line.split("=", 1)[0] + ": malformed secret reference (sm://projects/P/secrets/S/versions/V)")
        print(line)
        continue
    if not os.environ["SA"]:
        sys.exit(m.group(1) + ": secret reference but no sancho-secrets-account metadata")
    if token is None:
        token = call("https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" + os.environ["SA"] + ":generateAccessToken",
                     os.environ["VM_TOKEN"], {"scope": ["https://www.googleapis.com/auth/cloud-platform"], "lifetime": "300s"})["accessToken"]
    try:
        value = base64.b64decode(call("https://secretmanager.googleapis.com/v1/" + m.group(2) + ":access", token)["payload"]["data"]).decode()
    except Exception as e:
        sys.exit(m.group(1) + ": cannot read " + m.group(2) + ": " + str(e))
    value = value.rstrip("\r\n")
    if "\n" in value or "\r" in value or "\x27" in value:
        sys.exit(m.group(1) + ": secret value has a newline or a single quote")
    print(m.group(1) + "=\x27" + value + "\x27")
'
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
    # References to secrets in other projects are resolved here and never stored back.
    content=$(printf '%s\n' "$content" | resolve_refs) || { echo "resolving secret references failed"; return 1; }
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
  if [[ $(attr sancho-cloud-logging 2>/dev/null || true) != FALSE ]]; then
    gcplogs_overlay "$dir" "${compose[@]}" || { echo "logging overlay failed"; return 1; }
    compose+=(-f "$dir/compose.gcplogs.yaml")
  fi
  "${compose[@]}" pull --quiet 2>&1 | tail -5 || { echo "image pull failed"; return 1; }
  "${compose[@]}" up -d --remove-orphans 2>&1 | tail -5 || { echo "compose up failed"; return 1; }

  ln -sfn "$dir" "$RELEASES/current"
  echo "$version" > "$STATE"
  echo "$deploy_id" > "$STATE_ID"
  # Keep the five most recent releases on disk.
  ls -1dt "$RELEASES"/*/ 2>/dev/null | tail -n +6 | xargs -r rm -rf
}

# Writes $1/compose.gcplogs.yaml: every service of the release logs to Cloud Logging. Docker
# keeps a local copy, so `docker logs` still works; non-blocking, so a Cloud Logging outage never
# stalls a container.
gcplogs_overlay() {
  local dir=$1 services s
  shift
  services=$("$@" config --services) || return 1
  {
    echo "services:"
    for s in $services; do
      printf '  %s:\n    logging:\n      driver: gcplogs\n      options: { mode: non-blocking, max-buffer-size: 4m }\n' "$s"
    done
  } > "$dir/compose.gcplogs.yaml"
}

# One sample of host health to Cloud Monitoring (see the header). Never fails the deployer.
write_metrics() {
  DATA_DIR=$DATA_DIR python3 - <<'PY'
import json, os, subprocess, time, urllib.error, urllib.request
MD = "http://metadata.google.internal/computeMetadata/v1/"
def md(path):
    req = urllib.request.Request(MD + path, headers={"Metadata-Flavor": "Google"})
    with urllib.request.urlopen(req, timeout=5) as r:
        return r.read().decode()
data_dir = os.environ["DATA_DIR"]
project = md("project/project-id")
resource = {"type": "gce_instance", "labels": {
    "project_id": project, "instance_id": md("instance/id"), "zone": md("instance/zone").rsplit("/", 1)[-1]}}
now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
series = []
def point(name, value, labels=None):
    series.append({"metric": {"type": "custom.googleapis.com/sancho/vm/" + name, "labels": labels or {}},
                   "resource": resource, "points": [{"interval": {"endTime": now}, "value": value}]})
for mount, path in (("root", "/"), ("data", data_dir)):
    if os.path.ismount(path) or path == "/":
        st = os.statvfs(path)
        point("disk_used_percent", {"doubleValue": 100.0 * (1 - st.f_bavail / st.f_blocks)}, {"mount": mount})
mem = {l.split(":")[0]: int(l.split()[1]) for l in open("/proc/meminfo")}
point("memory_used_percent", {"doubleValue": 100.0 * (1 - mem["MemAvailable"] / mem["MemTotal"])})
checks = {}
try:
    skip = {l.strip() for l in open(os.path.join(data_dir, "monitoring-skip")) if l.strip()}
except OSError:
    skip = set()
try:
    ids = subprocess.run(["docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=sancho"],
                         capture_output=True, text=True, timeout=20, check=True).stdout.split()
    info = json.loads(subprocess.run(["docker", "inspect", *ids], capture_output=True, text=True,
                                     timeout=20, check=True).stdout) if ids else []
    oneshot_ok = True
    for c in info:
        svc = c["Config"]["Labels"].get("com.docker.compose.service", c["Name"].lstrip("/"))
        if svc in skip:
            continue
        if c["HostConfig"]["RestartPolicy"]["Name"] in ("", "no"):
            oneshot_ok &= c["State"]["Running"] or c["State"]["ExitCode"] == 0
        else:
            checks[svc] = c["State"]["Running"] and not c["State"]["Restarting"]
    checks["migrations"] = oneshot_ok
except Exception:
    checks["docker"] = False
try:
    domain = md("instance/attributes/sancho-domain")
    r = subprocess.run(["curl", "-sS", "--max-time", "10", "--resolve", domain + ":443:127.0.0.1",
                        "https://" + domain + "/healthz"], capture_output=True, text=True, timeout=15)
    checks["healthz"] = r.returncode == 0 and '"status":"ok"' in r.stdout.replace(" ", "")
except Exception:
    checks["healthz"] = False
for name, ok in checks.items():
    point("check_ok", {"int64Value": "1" if ok else "0"}, {"check": name})
token = json.loads(md("instance/service-accounts/default/token"))["access_token"]
req = urllib.request.Request(
    "https://monitoring.googleapis.com/v3/projects/%s/timeSeries" % project,
    data=json.dumps({"timeSeries": series}).encode(), method="POST",
    headers={"Content-Type": "application/json", "Authorization": "Bearer " + token})
try:
    urllib.request.urlopen(req, timeout=20).read()
except urllib.error.HTTPError as e:
    raise SystemExit("timeSeries.create %d: %s" % (e.code, e.read()[:300]))
PY
}

metrics_loop() {
  local failing=""
  while true; do
    if err=$(write_metrics 2>&1); then
      [[ -n $failing ]] && log "metrics: writing again"
      failing=""
    elif [[ -z $failing ]]; then
      failing=1
      log "metrics: $(echo "$err" | tail -1)"
    fi
    sleep 60
  done
}

# Prints the version and deploy id (one per line) from an instance/attributes/?recursive=true
# JSON document.
wanted() {
  python3 -c 'import sys,json
a=json.load(sys.stdin)
print(a.get("sancho-version",""))
print(a.get("sancho-deploy-id",""))'
}

# Not `... | grep -q .`: grep exits at the first line, compose can then die of SIGPIPE and, with
# pipefail, a healthy stack looked stopped and was redeployed every few minutes.
running() { [[ -n $(docker compose -p sancho ps --status running -q 2>/dev/null) ]]; }

metrics_loop &
metrics_pid=$!
trap 'kill "$metrics_pid" 2>/dev/null' EXIT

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
