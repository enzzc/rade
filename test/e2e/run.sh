#!/usr/bin/env bash
# End-to-end test: rade serve over SeaweedFS in Docker, driven by the real
# docker and podman clients. Needs Docker, and Podman for the second half.
#
#   test/e2e/run.sh
set -euo pipefail

cd "$(dirname "$0")/../.."

SEAWEEDFS_IMAGE=docker.io/chrislusf/seaweedfs:4.56
BASE_IMAGE=docker.io/library/alpine:3.20
ACCESS_KEY=rade
SECRET_KEY=radesecretkey
BUCKET=rade-e2e
PORT=${RADE_E2E_PORT:-5055}
REG=localhost:$PORT

tmp=$(mktemp -d)
container=""
rade_pid=""
cleanup() {
	[ -n "$rade_pid" ] && kill "$rade_pid" 2>/dev/null || true
	[ -n "$container" ] && docker rm -f "$container" >/dev/null 2>&1 || true
	docker logout "$REG" >/dev/null 2>&1 || true
	podman logout "$REG" >/dev/null 2>&1 || true
	if [ -n "${RADE_E2E_LOG:-}" ]; then
		cp "$tmp/rade.log" "$RADE_E2E_LOG" 2>/dev/null || true
	fi
	rm -rf "$tmp"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }
fail() {
	echo "FAIL: $*" >&2
	echo "--- rade log (last 40 lines)" >&2
	tail -n 40 "$tmp/rade.log" >&2 || true
	exit 1
}

step "start SeaweedFS"
cat >"$tmp/s3.json" <<JSON
{"identities": [{"name": "rade",
  "credentials": [{"accessKey": "$ACCESS_KEY", "secretKey": "$SECRET_KEY"}],
  "actions": ["Admin", "Read", "Write", "List", "Tagging"]}]}
JSON
chmod 644 "$tmp/s3.json"
container=$(docker run -d -p 127.0.0.1::8333 -v "$tmp/s3.json:/etc/rade-s3.json:ro" "$SEAWEEDFS_IMAGE" \
	server -dir=/data -s3 -s3.port=8333 -s3.config=/etc/rade-s3.json)
endpoint="http://$(docker port "$container" 8333/tcp | head -n1)"
for _ in $(seq 1 60); do
	curl -s -o /dev/null "$endpoint" && break
	sleep 1
done
for _ in $(seq 1 30); do
	echo "s3.bucket.create -name $BUCKET" | docker exec -i "$container" weed shell 2>&1 | grep -q "created bucket" && break
	sleep 1
done

export RADE_S3_ENDPOINT=$endpoint RADE_S3_BUCKET=$BUCKET RADE_S3_ACCESS_KEY=$ACCESS_KEY RADE_S3_SECRET_KEY=$SECRET_KEY

step "build rade and write auth.json"
go build -o "$tmp/rade" ./cmd/rade
ci_token=$("$tmp/rade" token ci | sed -n 's/^token: //p')
reader_token=$("$tmp/rade" token reader | sed -n 's/^token: //p')
hash() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }
cat >"$tmp/auth.json" <<JSON
{
  "anonymous": {"pull": ["public/*"]},
  "users": {
    "ci":     {"token_sha256": "$(hash "$ci_token")", "push": ["*"]},
    "reader": {"token_sha256": "$(hash "$reader_token")", "pull": ["*"]}
  }
}
JSON
"$tmp/rade" auth -set "$tmp/auth.json"

step "start rade serve on $REG"
"$tmp/rade" serve -addr "127.0.0.1:$PORT" >"$tmp/rade.log" 2>&1 &
rade_pid=$!
for _ in $(seq 1 30); do
	curl -s -o /dev/null "http://$REG/healthz" && break
	sleep 0.5
done

step "docker: build an image with a 40 MiB layer"
mkdir "$tmp/ctx"
head -c 40M /dev/urandom >"$tmp/ctx/blob"
want=$(sha256sum "$tmp/ctx/blob" | cut -d' ' -f1)
printf 'FROM %s\nCOPY blob /blob\n' "$BASE_IMAGE" >"$tmp/ctx/Dockerfile"
docker build -q -t "$REG/team/app:v1" "$tmp/ctx" >/dev/null

step "docker: push without logging in is refused"
if docker push "$REG/team/app:v1" >"$tmp/out" 2>&1; then
	fail "anonymous docker push succeeded"
fi
grep -qi "unauthorized\|authentication required\|denied" "$tmp/out" || fail "unexpected anonymous push error: $(cat "$tmp/out")"

step "docker: wrong token is refused at login"
if echo wrong | docker login -u ci --password-stdin "$REG" >/dev/null 2>&1; then
	fail "docker login with a wrong token succeeded"
fi

step "docker: login, push, pull"
echo "$ci_token" | docker login -u ci --password-stdin "$REG" >/dev/null
docker push -q "$REG/team/app:v1" >/dev/null || fail "docker push"
docker tag "$REG/team/app:v1" "$REG/public/app:v1"
docker push -q "$REG/public/app:v1" >/dev/null || fail "docker push to public/"
docker rmi -f "$REG/team/app:v1" "$REG/public/app:v1" >/dev/null
docker logout "$REG" >/dev/null
echo "$reader_token" | docker login -u reader --password-stdin "$REG" >/dev/null
docker pull -q "$REG/team/app:v1" >/dev/null || fail "docker pull"
cid=$(docker create "$REG/team/app:v1")
got=$(docker cp "$cid:/blob" - | tar -xO | sha256sum | cut -d' ' -f1)
docker rm "$cid" >/dev/null
[ "$got" = "$want" ] || fail "pulled layer differs: $got, want $want"
echo "layer content matches"

step "docker: reader cannot push"
docker tag "$REG/team/app:v1" "$REG/team/app:v2"
if docker push "$REG/team/app:v2" >/dev/null 2>&1; then
	fail "reader pushed"
fi
docker logout "$REG" >/dev/null
docker rmi -f "$REG/team/app:v1" "$REG/team/app:v2" >/dev/null

step "docker: anonymous pull of public/, not of team/"
docker pull -q "$REG/public/app:v1" >/dev/null || fail "anonymous docker pull of public/app"
if docker pull "$REG/team/app:v1" >/dev/null 2>&1; then
	fail "anonymous docker pull of team/app succeeded"
fi
docker rmi -f "$REG/public/app:v1" >/dev/null

if ! command -v podman >/dev/null; then
	echo "podman not installed: skipping the podman half"
	exit 0
fi

P=(podman --storage-driver vfs)
step "podman: login, pull, push to another repository"
echo "$ci_token" | "${P[@]}" login --tls-verify=false -u ci --password-stdin "$REG" >/dev/null
"${P[@]}" pull -q --tls-verify=false "$REG/team/app:v1" >/dev/null || fail "podman pull"
"${P[@]}" tag "$REG/team/app:v1" "$REG/team/copy:v1"
"${P[@]}" push -q --tls-verify=false "$REG/team/copy:v1" || fail "podman push"

step "podman: chunked push from a fresh image"
head -c 12M /dev/urandom >"$tmp/ctx/blob"
"${P[@]}" build -q --format oci -t "$REG/team/podman:v1" "$tmp/ctx" >/dev/null
"${P[@]}" push -q --tls-verify=false "$REG/team/podman:v1" || fail "podman push of a new image"

step "podman: multi-arch index"
"${P[@]}" manifest create "$REG/team/multi:v1" >/dev/null
"${P[@]}" manifest add --arch amd64 "$REG/team/multi:v1" "containers-storage:$REG/team/app:v1" >/dev/null
"${P[@]}" manifest add --arch arm64 "$REG/team/multi:v1" "containers-storage:$REG/team/podman:v1" >/dev/null
"${P[@]}" manifest push -q --all --tls-verify=false "$REG/team/multi:v1" "docker://$REG/team/multi:v1" || fail "podman manifest push"
"${P[@]}" manifest rm "$REG/team/multi:v1" >/dev/null
"${P[@]}" manifest inspect --tls-verify=false "$REG/team/multi:v1" >"$tmp/index.json" || fail "podman manifest inspect"
grep -q '"arm64"' "$tmp/index.json" || fail "index lacks arm64: $(cat "$tmp/index.json")"
echo "index has both platforms"

step "podman: anonymous pull of public/, not of team/"
"${P[@]}" logout "$REG" >/dev/null
"${P[@]}" rmi -af >/dev/null 2>&1 || true
"${P[@]}" pull -q --tls-verify=false "$REG/public/app:v1" >/dev/null || fail "anonymous podman pull of public/app"
if "${P[@]}" pull -q --tls-verify=false "$REG/team/app:v1" >/dev/null 2>&1; then
	fail "anonymous podman pull of team/app succeeded"
fi
"${P[@]}" rmi -af >/dev/null 2>&1 || true

step "redirects: pulls fetched layers from the bucket"
grep -q 'status=307' "$tmp/rade.log" || fail "no blob download was redirected"
if grep -q 'level=ERROR' "$tmp/rade.log"; then
	fail "rade logged errors"
fi

printf '\nall end-to-end checks passed\n'
