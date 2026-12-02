#!/usr/bin/env bash
# Publishes the packaged plugin to the marketplace vendor upload API and saves
# the response (incl. release_id) to dist/publish-response.json for the
# approve step.
#
# Environment:
#   MARKETPLACE_BASE_URL      e.g. https://marketplace.example
#   MARKETPLACE_UPLOAD_TOKEN  bearer token when the marketplace enforces one
#   MARKETPLACE_LISTING_ID    optional: attach the release to a known listing
#   MARKETPLACE_CHANNEL       default: beta (this plugin is test_only)
#
# A test_only build (manifest "test_only": true, ut-docs#6988) is never
# published to the production channel `stable`: it may go to `alpha` or `beta`
# only, where the cloud still lists it for test shops alone. Same gate as the
# Deliverect plugin's scripts/publish.sh. The check runs before anything is
# read from or sent to the network. Tested by scripts/publish.test.sh.
set -euo pipefail
cd "$(dirname "$0")/.."

: "${MARKETPLACE_BASE_URL:?MARKETPLACE_BASE_URL is required}"
CHANNEL=${MARKETPLACE_CHANNEL:-beta}
UPLOAD_URL="${MARKETPLACE_BASE_URL%/}/ui/api/vendor/releases/upload"

TEST_ONLY=$(python3 -I -c "import json;v=json.load(open('manifest.json')).get('test_only', False);print({True: 'True', False: 'False'}.get(v, 'bad') if isinstance(v, bool) else 'bad')")
case "$TEST_ONLY:$CHANNEL" in
  True:alpha|True:beta|False:*) ;;
  True:*) echo "ERROR: this build is test_only: it is never published to the '${CHANNEL}' channel (alpha or beta only, ut-docs#6988)"; exit 1 ;;
  *) echo "ERROR: cannot read test_only from manifest.json"; exit 1 ;;
esac

ID=$(python3 -c "import json;print(json.load(open('manifest.json'))['id'])")
VERSION=$(python3 -c "import json;print(json.load(open('manifest.json'))['version'])")
ARTIFACT="dist/${ID}_${VERSION}_universal.tar.gz"
[ -f "$ARTIFACT" ] || { echo "ERROR: $ARTIFACT missing (run scripts/package.sh)"; exit 1; }
CHECKSUM=$(cut -d' ' -f1 "${ARTIFACT}.sha256")

args=(
  --silent --show-error --write-out '\n%{http_code}'
  --form "artifact=@${ARTIFACT};type=application/gzip"
  --form "manifest=<manifest.json"
  --form "plugin_id=${ID}"
  --form "version=${VERSION}"
  --form "channel=${CHANNEL}"
  --form "expected_hash=${CHECKSUM}"
  --form "release_notes=Release ${VERSION}"
)
[ -n "${MARKETPLACE_LISTING_ID:-}" ] && args+=(--form "listing_id=${MARKETPLACE_LISTING_ID}")
[ -n "${MARKETPLACE_UPLOAD_TOKEN:-}" ] && args+=(--header "Authorization: Bearer ${MARKETPLACE_UPLOAD_TOKEN}")

echo "==> Publishing ${ID} ${VERSION} (${CHANNEL}) to ${UPLOAD_URL}"
RESPONSE=$(curl "${args[@]}" "$UPLOAD_URL")
CODE=${RESPONSE##*$'\n'}
BODY=${RESPONSE%$'\n'*}
echo "    HTTP ${CODE}"
echo "$BODY"
[[ "$CODE" == 2* ]] || { echo "ERROR: upload failed"; exit 1; }
printf '%s' "$BODY" > dist/publish-response.json
