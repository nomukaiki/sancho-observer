#!/usr/bin/env bash
# Creates $SANCHO_DATA_DIR/.env with random secrets, if it does not exist yet.
#
#   SANCHO_DATA_DIR=/srv/sancho SANCHO_DOMAIN=sancho.example.com deploy/vm/init-env.sh
#
# The file is the only copy of the secrets on a plain VM: back it up. (The GCP deployment
# keeps it in Secret Manager instead.)
set -euo pipefail

: "${SANCHO_DATA_DIR:?set SANCHO_DATA_DIR}"
: "${SANCHO_DOMAIN:?set SANCHO_DOMAIN (DNS name pointing at this host)}"
env_file="$SANCHO_DATA_DIR/.env"

mkdir -p "$SANCHO_DATA_DIR"
if [[ -s "$env_file" ]]; then
  echo "$env_file exists, keeping it"
  exit 0
fi

rand() { head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'; }

umask 077
cat > "$env_file" <<EOF
SANCHO_DOMAIN=$SANCHO_DOMAIN
SANCHO_DATA_DIR=$SANCHO_DATA_DIR
SANCHO_ADMIN_TOKEN=$(rand)
SANCHO_SECRET_KEY=$(rand)
POSTGRES_PASSWORD=$(rand)
CLICKHOUSE_PASSWORD=$(rand)
EOF
echo "wrote $env_file (admin token: grep SANCHO_ADMIN_TOKEN $env_file)"
