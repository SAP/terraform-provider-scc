#!/usr/bin/env bash
# Fetches the SAP Cloud Connector authentication data of a subaccount using only the
# GitHub OIDC token of the running job (no username, password or client secret stored).
#
# Flow:
#   1. GitHub OIDC token (refresh_btp_assertion.sh)  -> btp CLI login (--jwt)
#   2. btp CLI creates a short-lived service binding on the Connectivity `api_access` instance
#   3. GitHub token -> SAP Cloud Identity Services (JWT bearer + JWT client assertion)
#   4. IAS token    -> subaccount XSUAA (JWT bearer, binding credentials) -> user exchange JWT
#   5. PUT <connectivity url><authentication_metadata_path> -> authentication data
#   6. The binding is ALWAYS deleted again (EXIT trap), also on failure
#
# The authentication data can be used several times but is only valid for ~5 minutes, so run
# this right before the Terraform steps that need it, and only once per job.
#
# Result: TF_VAR_authentication_data is appended to $GITHUB_ENV (masked) for later steps.
# Only non-secret diagnostics are printed; tokens, credentials and the data are masked.
#
# Requires `permissions: id-token: write` and the btp CLI, curl and jq on the PATH.
#
# Required environment variables:
#   BTP_IDP                        custom IdP host, e.g. <tenant>.accounts.ondemand.com
#   BTP_GLOBALACCOUNT              global account subdomain
#   BTP_TARGET_SUBACCOUNT_ID       subaccount whose authentication data is requested
#   BTP_CONNECTIVITY_INSTANCE_ID   ID of the Connectivity `api_access` service instance in it
#   BTP_XSUAA_ORIGIN               origin key of the IAS trust in that subaccount
#   BTP_IAS_APP_CLIENT_ID              client ID of the IAS application that trusts the GitHub issuer
# Optional:
#   BTP_CLI_URL                    btp CLI server URL (default: https://cli.btp.cloud.sap)

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./refresh_btp_assertion.sh
source "${SCRIPT_DIR}/refresh_btp_assertion.sh"

BTP_CLI_URL="${BTP_CLI_URL:-https://cli.btp.cloud.sap}"
BINDING_NAME="gha-scc-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-$$}"
BINDING_CREATED=0
WORKDIR="$(mktemp -d)"

log() { echo "$*"; }
fail() { echo "::error::$*" >&2; exit 1; }

cleanup() {
  local rc=$?
  if [ "$BINDING_CREATED" = "1" ]; then
    btp delete services/binding \
      --subaccount "$BTP_TARGET_SUBACCOUNT_ID" \
      --name "$BINDING_NAME" \
      --confirm >/dev/null 2>&1 \
      || echo "::warning::Could not delete binding $BINDING_NAME, remove it manually"
  fi
  rm -rf "$WORKDIR"
  return $rc
}
trap cleanup EXIT

require_env() {
  local missing=0 name
  for name in "$@"; do
    if [ -z "${!name:-}" ]; then
      echo "::error::Required variable/secret $name is empty or not defined" >&2
      missing=1
    fi
  done
  [ "$missing" = "0" ] || exit 1
}

# Prints selected non-secret claims of a JWT
claims() {
  local jq_filter="$2"
  printf '%s' "$1" | cut -d. -f2 | tr '_-' '/+' \
    | awk '{while(length($0)%4)$0=$0"=";print}' | base64 -d 2>/dev/null | jq "$jq_filter"
}

# Prints the response body of a failed call (files are removed by the EXIT trap)
fail_with_body() {
  local what="$1" file="$2"
  echo "$what failed. Response body:" >&2
  cat "$file" >&2
  echo >&2
  exit 1
}

new_assertion() {
  refresh_btp_assertion "https://${BTP_IDP}" || exit 1
}

login() {
  new_assertion
  btp login \
    --url "$BTP_CLI_URL" \
    --subdomain "$BTP_GLOBALACCOUNT" \
    --idp "$BTP_IDP" \
    --jwt "$BTP_ASSERTION" || fail "btp login failed"
}

create_binding() {
  # Set before creating so the EXIT trap also cleans up after a partial failure
  BINDING_CREATED=1
  btp create services/binding \
    --subaccount "$BTP_TARGET_SUBACCOUNT_ID" \
    --binding "$BINDING_NAME" \
    --service-instance "$BTP_CONNECTIVITY_INSTANCE_ID" \
    --wait || fail "Creating the service binding failed"
}

read_binding() {
  local creds
  creds=$(btp --format json get services/binding \
    --subaccount "$BTP_TARGET_SUBACCOUNT_ID" --name "$BINDING_NAME" \
    | jq -c '.credentials | if type == "string" then fromjson else . end') \
    || fail "Reading the service binding failed"
  echo "::add-mask::$creds"

  CLIENT_ID=$(jq -r '.clientid' <<<"$creds")
  CLIENT_SECRET=$(jq -r '.clientsecret' <<<"$creds")
  TOKEN_URL=$(jq -r '.token_service_url' <<<"$creds")
  AUTH_URL=$(jq -r '.connectivity_service.url + .connectivity_service.authentication_metadata_path' <<<"$creds")
  echo "::add-mask::$CLIENT_ID"
  echo "::add-mask::$CLIENT_SECRET"

  local v
  for v in "$CLIENT_ID" "$CLIENT_SECRET" "$TOKEN_URL" "$AUTH_URL"; do
    if [ -z "$v" ] || [ "$v" = "null" ]; then
      echo "Binding credentials are missing an expected field. Available top-level keys:" >&2
      jq -r 'keys[]' <<<"$creds" >&2
      exit 1
    fi
  done
}

# GitHub token -> IAS token of the repo user (client authenticates with the GitHub token, no secret)
exchange_at_ias() {
  new_assertion
  log "Assertion claims:"
  claims "$BTP_ASSERTION" '{iss, aud, sub, repository, ref, environment}'

  local out="$WORKDIR/ias.json" status
  status=$(curl -s -o "$out" -w '%{http_code}' \
    -X POST "https://${BTP_IDP}/oauth2/token" \
    -H 'Accept: application/json' \
    -d grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer \
    --data-urlencode "assertion=$BTP_ASSERTION" \
    -d "client_id=$BTP_IAS_APP_CLIENT_ID" \
    -d client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
    --data-urlencode "client_assertion=$BTP_ASSERTION")
  log "IAS token status: $status"
  [ "$status" = "200" ] || fail_with_body "IAS token request" "$out"

  # Only key names are printed, never values
  log "IAS response keys: $(jq -r 'keys | join(", ")' "$out")"

  local access_token id_token
  access_token=$(jq -r '.access_token // empty' "$out")
  id_token=$(jq -r '.id_token // empty' "$out")
  echo "::add-mask::$access_token"
  echo "::add-mask::$id_token"

  # Prefer a JWT access token; IAS issues an opaque one by default, so fall back to the id_token
  IAS_TOKEN="$access_token"
  if [[ "$IAS_TOKEN" != *.*.* && "$id_token" == *.*.* ]]; then
    log "::notice::IAS access_token is opaque, using the id_token"
    IAS_TOKEN="$id_token"
  fi
  [[ "$IAS_TOKEN" == *.*.* ]] \
    || fail "IAS returned no JWT (opaque access_token and no JWT id_token). Set the access token format to JWT in the IAS application."

  log "IAS token claims:"
  claims "$IAS_TOKEN" '{iss, aud, sub, email, exp}'
}

# IAS token -> user exchange JWT of the subaccount (binding credentials)
exchange_at_xsuaa() {
  local out="$WORKDIR/exchange.json" status
  status=$(curl -s -o "$out" -w '%{http_code}' \
    -X POST "$TOKEN_URL" \
    -H 'Accept: application/json' \
    -d grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer \
    --data-urlencode "assertion=$IAS_TOKEN" \
    -d "client_id=$CLIENT_ID" \
    --data-urlencode "client_secret=$CLIENT_SECRET" \
    --data-urlencode "login_hint={\"origin\":\"$BTP_XSUAA_ORIGIN\"}")
  log "Token exchange status: $status"
  [ "$status" = "200" ] || fail_with_body "XSUAA token exchange" "$out"

  EXCHANGE=$(jq -r .access_token "$out")
  echo "::add-mask::$EXCHANGE"

  log "Exchange token claims:"
  claims "$EXCHANGE" '{user_name, origin, zdn: .ext_attr.zdn, scope}'
}

fetch_authentication_data() {
  local out="$WORKDIR/metadata.json" status
  status=$(curl -s -o "$out" -w '%{http_code}' \
    -X PUT "$AUTH_URL" \
    -H 'Accept: application/json' \
    -H "Authorization: Bearer $EXCHANGE")
  log "Authentication metadata status: $status"
  [ "$status" = "200" ] || fail_with_body "Authentication metadata request" "$out"

  AUTH_DATA=$(jq -r .authenticationMetadata "$out")
  echo "::add-mask::$AUTH_DATA"
  if [ -z "$AUTH_DATA" ] || [ "$AUTH_DATA" = "null" ] || [[ "$AUTH_DATA" == *$'\n'* ]]; then
    fail "Authentication metadata is missing or not a single line"
  fi
  log "Authentication data length: ${#AUTH_DATA}"
  log "Authentication data fetched at $(date -u +%H:%M:%SZ), valid for about 5 minutes"
}

export_result() {
  if [ -n "${GITHUB_ENV:-}" ]; then
    echo "TF_VAR_authentication_data=$AUTH_DATA" >> "$GITHUB_ENV"
    log "Exported TF_VAR_authentication_data for the following steps"
  else
    log "GITHUB_ENV is not set, the authentication data is not exported"
  fi
}

main() {
  require_env BTP_IDP BTP_GLOBALACCOUNT BTP_TARGET_SUBACCOUNT_ID \
    BTP_CONNECTIVITY_INSTANCE_ID BTP_XSUAA_ORIGIN BTP_IAS_APP_CLIENT_ID
  command -v btp >/dev/null || fail "btp CLI not found on the PATH"
  command -v jq >/dev/null || fail "jq not found on the PATH"

  set -e
  login
  create_binding
  read_binding
  exchange_at_ias
  exchange_at_xsuaa
  fetch_authentication_data
  export_result
}

main "$@"
#!/usr/bin/env bash
# Fetches the SAP Cloud Connector authentication data of a subaccount using only the
# GitHub OIDC token of the running job (no username, password or client secret stored).
#
# Flow:
#   1. GitHub OIDC token (refresh_btp_assertion.sh)  -> btp CLI login (--jwt)
#   2. btp CLI creates a short-lived service binding on the Connectivity `api_access` instance
#   3. GitHub token -> SAP Cloud Identity Services (JWT bearer + JWT client assertion)
#   4. IAS token    -> subaccount XSUAA (JWT bearer, binding credentials) -> user exchange JWT
#   5. PUT <connectivity url><authentication_metadata_path> -> authentication data
#   6. The binding is ALWAYS deleted again (EXIT trap), also on failure
#
# The authentication data can be used several times but is only valid for ~5 minutes, so run
# this right before the Terraform steps that need it, and only once per job.
#
# Result: TF_VAR_authentication_data is appended to $GITHUB_ENV (masked) for later steps.
# Only non-secret diagnostics are printed; tokens, credentials and the data are masked.
#
# Requires `permissions: id-token: write` and the btp CLI, curl and jq on the PATH.
#
# Required environment variables:
#   BTP_IDP                        custom IdP host, e.g. <tenant>.accounts.ondemand.com
#   BTP_GLOBALACCOUNT              global account subdomain
#   BTP_TARGET_SUBACCOUNT_ID       subaccount whose authentication data is requested
#   BTP_CONNECTIVITY_INSTANCE_ID   ID of the Connectivity `api_access` service instance in it
#   BTP_XSUAA_ORIGIN               origin key of the IAS trust in that subaccount
#   BTP_IAS_APP_CLIENT_ID              client ID of the IAS application that trusts the GitHub issuer
# Optional:
#   BTP_CLI_URL                    btp CLI server URL (default: https://cli.btp.cloud.sap)

set -uo pipefail
# Never trace commands: with `set -x` every expanded secret would end up in the log
{ set +x; } 2>/dev/null

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=./refresh_btp_assertion.sh
source "${SCRIPT_DIR}/refresh_btp_assertion.sh"

BTP_CLI_URL="${BTP_CLI_URL:-https://cli.btp.cloud.sap}"
BINDING_NAME="gha-scc-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-$$}"
BINDING_CREATED=0
WORKDIR="$(mktemp -d)"

log() { echo "$*"; }

# Registers a value as masked in the GitHub log. Always call this BEFORE the value is used or
# printed anywhere. Empty values are ignored.
mask() {
  if [ -n "${1:-}" ]; then
    echo "::add-mask::$1"
  fi
}
fail() { echo "::error::$*" >&2; exit 1; }

cleanup() {
  local rc=$?
  if [ "$BINDING_CREATED" = "1" ]; then
    btp delete services/binding \
      --subaccount "$BTP_TARGET_SUBACCOUNT_ID" \
      --name "$BINDING_NAME" \
      --confirm >/dev/null 2>&1 \
      || echo "::warning::Could not delete binding $BINDING_NAME, remove it manually"
  fi
  rm -rf "$WORKDIR"
  return $rc
}
trap cleanup EXIT

require_env() {
  local missing=0 name
  for name in "$@"; do
    if [ -z "${!name:-}" ]; then
      echo "::error::Required variable/secret $name is empty or not defined" >&2
      missing=1
    fi
  done
  [ "$missing" = "0" ] || exit 1
}

# Prints selected non-secret claims of a JWT
claims() {
  local jq_filter="$2"
  printf '%s' "$1" | cut -d. -f2 | tr '_-' '/+' \
    | awk '{while(length($0)%4)$0=$0"=";print}' | base64 -d 2>/dev/null | jq "$jq_filter"
}

# Reports a failed HTTP call. Raw response bodies are never printed, because a server error can
# echo request values. Only the HTTP status and the standard error fields of a JSON body
# (error, error_description, message) are shown, capped to 500 characters.
fail_with_body() {
  local what="$1" file="$2" status="$3" detail
  echo "::error::$what failed (HTTP $status)" >&2
  detail=$(jq -r 'select(type == "object") | [.error, .error_description, .message]
    | map(select(type == "string")) | join(" - ")' "$file" 2>/dev/null | head -c 500) || detail=""
  if [ -n "$detail" ]; then
    echo "Reason: $detail" >&2
  else
    echo "(response body not shown)" >&2
  fi
  exit 1
}

# Runs a btp CLI command without showing its output on success (it could contain details of
# the binding). On failure the first lines of the CLI's error message are shown.
run_btp() {
  local label="$1"
  shift
  local out="$WORKDIR/btp-output.txt"
  if ! btp "$@" >"$out" 2>&1; then
    echo "::error::$label failed. btp CLI output:" >&2
    head -n 30 "$out" >&2
    exit 1
  fi
  log "$label: OK"
}

new_assertion() {
  refresh_btp_assertion "https://${BTP_IDP}" || exit 1
}

login() {
  new_assertion
  run_btp "btp login" login \
    --url "$BTP_CLI_URL" \
    --subdomain "$BTP_GLOBALACCOUNT" \
    --idp "$BTP_IDP" \
    --jwt "$BTP_ASSERTION"
}

create_binding() {
  # Set before creating so the EXIT trap also cleans up after a partial failure
  BINDING_CREATED=1
  run_btp "Create service binding" create services/binding \
    --subaccount "$BTP_TARGET_SUBACCOUNT_ID" \
    --binding "$BINDING_NAME" \
    --service-instance "$BTP_CONNECTIVITY_INSTANCE_ID" \
    --wait
}

read_binding() {
  local creds
  creds=$(btp --format json get services/binding \
    --subaccount "$BTP_TARGET_SUBACCOUNT_ID" --name "$BINDING_NAME" 2>/dev/null \
    | jq -c '.credentials | if type == "string" then fromjson else . end') \
    || fail "Reading the service binding failed"
  mask "$creds"

  CLIENT_ID=$(jq -r '.clientid' <<<"$creds")
  CLIENT_SECRET=$(jq -r '.clientsecret' <<<"$creds")
  TOKEN_URL=$(jq -r '.token_service_url' <<<"$creds")
  AUTH_URL=$(jq -r '.connectivity_service.url + .connectivity_service.authentication_metadata_path' <<<"$creds")
  mask "$CLIENT_ID"
  mask "$CLIENT_SECRET"

  local v
  for v in "$CLIENT_ID" "$CLIENT_SECRET" "$TOKEN_URL" "$AUTH_URL"; do
    if [ -z "$v" ] || [ "$v" = "null" ]; then
      echo "Binding credentials are missing an expected field. Available top-level keys:" >&2
      jq -r 'keys[]' <<<"$creds" >&2
      exit 1
    fi
  done
}

# GitHub token -> IAS token of the repo user (client authenticates with the GitHub token, no secret)
exchange_at_ias() {
  new_assertion
  log "Assertion claims:"
  claims "$BTP_ASSERTION" '{iss, aud, sub, repository, ref, environment}'

  local out="$WORKDIR/ias.json" status
  status=$(curl -s -o "$out" -w '%{http_code}' \
    -X POST "https://${BTP_IDP}/oauth2/token" \
    -H 'Accept: application/json' \
    -d grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer \
    --data-urlencode "assertion=$BTP_ASSERTION" \
    -d "client_id=$BTP_IAS_APP_CLIENT_ID" \
    -d client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
    --data-urlencode "client_assertion=$BTP_ASSERTION")
  log "IAS token status: $status"
  [ "$status" = "200" ] || fail_with_body "IAS token request" "$out" "$status"

  # Only key names are printed, never values
  log "IAS response keys: $(jq -r 'keys | join(", ")' "$out")"

  local access_token id_token
  access_token=$(jq -r '.access_token // empty' "$out")
  id_token=$(jq -r '.id_token // empty' "$out")
  mask "$access_token"
  mask "$id_token"

  # Prefer a JWT access token; IAS issues an opaque one by default, so fall back to the id_token
  IAS_TOKEN="$access_token"
  if [[ "$IAS_TOKEN" != *.*.* && "$id_token" == *.*.* ]]; then
    log "::notice::IAS access_token is opaque, using the id_token"
    IAS_TOKEN="$id_token"
  fi
  [[ "$IAS_TOKEN" == *.*.* ]] \
    || fail "IAS returned no JWT (opaque access_token and no JWT id_token). Set the access token format to JWT in the IAS application."

  log "IAS token claims:"
  claims "$IAS_TOKEN" '{iss, aud, sub, email, exp}'
}

# IAS token -> user exchange JWT of the subaccount (binding credentials)
exchange_at_xsuaa() {
  local out="$WORKDIR/exchange.json" status
  status=$(curl -s -o "$out" -w '%{http_code}' \
    -X POST "$TOKEN_URL" \
    -H 'Accept: application/json' \
    -d grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer \
    --data-urlencode "assertion=$IAS_TOKEN" \
    -d "client_id=$CLIENT_ID" \
    --data-urlencode "client_secret=$CLIENT_SECRET" \
    --data-urlencode "login_hint={\"origin\":\"$BTP_XSUAA_ORIGIN\"}")
  log "Token exchange status: $status"
  [ "$status" = "200" ] || fail_with_body "XSUAA token exchange" "$out" "$status"

  EXCHANGE=$(jq -r .access_token "$out")
  mask "$EXCHANGE"

  log "Exchange token claims:"
  claims "$EXCHANGE" '{user_name, origin, zdn: .ext_attr.zdn, scope}'
}

fetch_authentication_data() {
  local out="$WORKDIR/metadata.json" status
  status=$(curl -s -o "$out" -w '%{http_code}' \
    -X PUT "$AUTH_URL" \
    -H 'Accept: application/json' \
    -H "Authorization: Bearer $EXCHANGE")
  log "Authentication metadata status: $status"
  [ "$status" = "200" ] || fail_with_body "Authentication metadata request" "$out" "$status"

  AUTH_DATA=$(jq -r .authenticationMetadata "$out")
  mask "$AUTH_DATA"
  if [ -z "$AUTH_DATA" ] || [ "$AUTH_DATA" = "null" ] || [[ "$AUTH_DATA" == *$'\n'* ]]; then
    fail "Authentication metadata is missing or not a single line"
  fi
  log "Authentication data length: ${#AUTH_DATA}"
  log "Authentication data fetched at $(date -u +%H:%M:%SZ), valid for about 5 minutes"
}

export_result() {
  if [ -n "${GITHUB_ENV:-}" ]; then
    echo "TF_VAR_authentication_data=$AUTH_DATA" >> "$GITHUB_ENV"
    log "Exported TF_VAR_authentication_data for the following steps"
  else
    log "GITHUB_ENV is not set, the authentication data is not exported"
  fi
}

main() {
  require_env BTP_IDP BTP_GLOBALACCOUNT BTP_TARGET_SUBACCOUNT_ID \
    BTP_CONNECTIVITY_INSTANCE_ID BTP_XSUAA_ORIGIN BTP_IAS_APP_CLIENT_ID
  command -v btp >/dev/null || fail "btp CLI not found on the PATH"
  command -v jq >/dev/null || fail "jq not found on the PATH"

  set -e
  login
  create_binding
  read_binding
  exchange_at_ias
  exchange_at_xsuaa
  fetch_authentication_data
  export_result
}

main "$@"
