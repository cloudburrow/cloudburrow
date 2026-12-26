#!/bin/sh
# The second ready hook creates a bucket through the address the instance
# exported to it, as a user's seeding script would (#285), with the
# instance's credential (#3413): curl has none of its own, so the hook
# refreshes the gcloud credential the instance exported to it at the
# instance's token endpoint, as gcloud would. A hook with gcloud can use
# `gcloud auth print-access-token` instead; client libraries need nothing.
set -eu
refresh=$(sed -n 's/.*"refresh_token": *"\([^"]*\)".*/\1/p' "$CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE")
token=$(curl -fsS "$CLOUDSDK_AUTH_TOKEN_HOST" \
  --data-urlencode grant_type=refresh_token --data-urlencode "refresh_token=$refresh" |
  sed -n 's/.*"access_token": *"\([^"]*\)".*/\1/p')
[ -n "$token" ] || { echo "no access token from $CLOUDSDK_AUTH_TOKEN_HOST" >&2; exit 1; }
# 409 is the bucket from an earlier `up`: ready.d runs on every up.
code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $token" \
  "$STORAGE_EMULATOR_HOST/storage/v1/b?project=$GOOGLE_CLOUD_PROJECT" \
  -d '{"name":"cloudburrow-hook-bucket"}')
case $code in
200) echo "created cloudburrow-hook-bucket" ;;
409) echo "cloudburrow-hook-bucket exists already" ;;
*) echo "creating cloudburrow-hook-bucket: HTTP $code" >&2; exit 1 ;;
esac
