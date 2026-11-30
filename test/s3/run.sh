#!/usr/bin/env bash
# Runs the S3 storage tests and rade probe against local S3-compatible
# servers in Docker: versitygw and SeaweedFS. Neither is the service rade runs on in
# production; between them they catch code that only works on AWS.
#
#   test/s3/run.sh [versitygw|seaweedfs]...   (default: both)
set -euo pipefail

cd "$(dirname "$0")/../.."

VERSITYGW_IMAGE=docker.io/versity/versitygw:v1.11.0
SEAWEEDFS_IMAGE=docker.io/chrislusf/seaweedfs:4.56
ACCESS_KEY=rade
SECRET_KEY=radesecretkey

containers=()
cleanup() {
	for c in "${containers[@]}"; do
		docker rm -f "$c" >/dev/null 2>&1 || true
	done
	rm -rf "${tmp:-}"
}
trap cleanup EXIT
tmp=$(mktemp -d)

wait_for() {
	local url=$1
	for _ in $(seq 1 60); do
		if curl -s -o /dev/null "$url"; then
			return 0
		fi
		sleep 1
	done
	echo "$url did not come up" >&2
	return 1
}

start_versitygw() {
	local c
	c=$(docker run -d -p 127.0.0.1::7070 --tmpfs /data "$VERSITYGW_IMAGE" \
		--access "$ACCESS_KEY" --secret "$SECRET_KEY" --port :7070 posix /data)
	containers+=("$c")
	endpoint="http://$(docker port "$c" 7070/tcp | head -n1)"
}

start_seaweedfs() {
	local c
	cat >"$tmp/s3.json" <<JSON
{"identities": [{"name": "rade",
  "credentials": [{"accessKey": "$ACCESS_KEY", "secretKey": "$SECRET_KEY"}],
  "actions": ["Admin", "Read", "Write", "List", "Tagging"]}]}
JSON
	chmod 644 "$tmp/s3.json"
	c=$(docker run -d -p 127.0.0.1::8333 -v "$tmp/s3.json:/etc/rade-s3.json:ro" "$SEAWEEDFS_IMAGE" \
		server -dir=/data -s3 -s3.port=8333 -s3.config=/etc/rade-s3.json)
	containers+=("$c")
	endpoint="http://$(docker port "$c" 8333/tcp | head -n1)"
}

servers=("$@")
if [ ${#servers[@]} -eq 0 ]; then
	servers=(versitygw seaweedfs)
fi

status=0
for server in "${servers[@]}"; do
	echo "== $server"
	"start_$server"
	wait_for "$endpoint"
	if ! RADE_TEST_S3_ENDPOINT=$endpoint \
		RADE_TEST_S3_ACCESS_KEY=$ACCESS_KEY \
		RADE_TEST_S3_SECRET_KEY=$SECRET_KEY \
		go test -count=1 -v -run 'S3' ./internal/storage/; then
		status=1
	fi
	# The tests created the bucket. versitygw has no lifecycle rules, so
	# only SeaweedFS gets one; the probe warns about it on versitygw.
	export RADE_S3_ENDPOINT=$endpoint RADE_S3_BUCKET=rade-test \
		RADE_S3_ACCESS_KEY=$ACCESS_KEY RADE_S3_SECRET_KEY=$SECRET_KEY
	if [ "$server" = seaweedfs ] && ! go run ./cmd/rade lifecycle -apply; then
		status=1
	fi
	if ! go run ./cmd/rade probe; then
		status=1
	fi
done
exit $status
