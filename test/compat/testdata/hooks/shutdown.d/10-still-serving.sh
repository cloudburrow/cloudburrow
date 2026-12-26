#!/bin/sh
# Runs on `stop`, before the cluster stops: storage still answers, and the
# bucket list it returns is kept for CI to check. The credential is got as
# ready.d/20-bucket.sh gets it (#3413), so the instance's token endpoint
# must still answer too.
set -eu
refresh=$(sed -n 's/.*"refresh_token": *"\([^"]*\)".*/\1/p' "$CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE")
token=$(curl -fsS "$CLOUDSDK_AUTH_TOKEN_HOST" \
  --data-urlencode grant_type=refresh_token --data-urlencode "refresh_token=$refresh" |
  sed -n 's/.*"access_token": *"\([^"]*\)".*/\1/p')
[ -n "$token" ] || { echo "no access token from $CLOUDSDK_AUTH_TOKEN_HOST" >&2; exit 1; }
curl -fsS -H "Authorization: Bearer $token" \
  "$STORAGE_EMULATOR_HOST/storage/v1/b?project=$GOOGLE_CLOUD_PROJECT" > "${RUNNER_TEMP:-/tmp}/cb-shutdown-hook.json"
echo "storage answered at shutdown"
