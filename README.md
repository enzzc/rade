# rade

rade is a private container registry that keeps everything in an S3
bucket. It is one stateless Go binary: `docker push`, `podman push` and
their pulls work against it, while blobs, manifests, tags and even the
user list live as plain objects in any S3-compatible service.

The name is the French for a roadstead, the sheltered water where ships lie
at anchor; the Rade de Genève is Geneva's.

## Status

Early. What exists:

- the storage layer, over the AWS SDK, tested against versitygw and
  SeaweedFS;
- `rade probe`, which checks that a bucket supports everything rade needs;
- `rade lifecycle`, which adds the bucket rule that clears abandoned
  uploads.

The registry itself (`rade serve`), garbage collection and user tokens are
next.

## Design

- **Stateless.** All state is in the bucket, so rade can be restarted,
  moved or run twice without coordination.
- **Pulls skip rade.** A blob `GET` answers with a redirect to a presigned
  URL valid for a few minutes, so layers flow from the bucket to the client.
  Pick a service with free or cheap egress.
- **Basic auth.** Every request needs credentials, so `docker login` and
  `podman login` work without a token server. Users are in `auth.json` in
  the bucket, cached for a minute: adding one is one upload. Credentials are
  random 32-byte tokens; the file holds their SHA-256 and each user's
  rights, `pull` or `pull` and `push`.
- **Uploads.** A layer is streamed into 16 MiB multipart parts and hashed as
  it arrives. The hash state is saved after each `PATCH`, so chunked uploads
  work across restarts and instances. On completion the digest is checked
  and the object copied server-side to its final key.
- **Garbage collection** runs daily: everything reachable from a tag
  (through indexes) is kept, and unreferenced blobs and manifests older than
  24 hours are deleted. The age cutoff stands in for locking: a push in
  progress never loses its blobs.

### Bucket layout

```
auth.json                              users, token hashes, rights
blobs/sha256/<hex>                     layers, configs and manifests, stored once
repos/<name>/manifests/sha256/<hex>    empty marker: this repository has this manifest
repos/<name>/tags/<tag>                the tag's digest
uploads/<uuid>/...                     uploads in progress
```

rade expects a bucket of its own.

## Configuration

The bucket comes from the environment:

| Variable | |
|---|---|
| `RADE_S3_ENDPOINT` | service URL, such as `https://s3.example.com` |
| `RADE_S3_REGION` | region (default `us-east-1`) |
| `RADE_S3_BUCKET` | bucket name |
| `RADE_S3_ACCESS_KEY` | access key, or `RADE_S3_ACCESS_KEY_FILE` naming a file holding it |
| `RADE_S3_SECRET_KEY` | secret key, or `RADE_S3_SECRET_KEY_FILE` |
| `RADE_S3_PATH_STYLE` | `false` to put the bucket in the host name (default `true`) |

## Checking a bucket

```bash
go build ./cmd/rade
```

```bash
./rade probe
```

The probe writes a few objects under `rade-probe/`, checks reads,
overwrites, listings, multipart uploads, copies, presigned URLs and
lifecycle rules, then deletes what it wrote. Each check prints `ok`,
`WARN` (rade works, with the caveat shown) or `FAIL` (it cannot); the exit
status is 1 if any check fails.

Then add the rule that expires abandoned uploads after a day, keeping the
bucket's other rules:

```bash
./rade lifecycle -apply
```

Services without lifecycle rules are fine: garbage collection clears old
uploads too.

## Development

```bash
go test -race ./...
```

The S3 tests run against versitygw and SeaweedFS in Docker:

```bash
test/s3/run.sh
```

They also run against any service when `RADE_TEST_S3_ENDPOINT`,
`RADE_TEST_S3_ACCESS_KEY` and `RADE_TEST_S3_SECRET_KEY` are set
(`RADE_TEST_S3_BUCKET` defaults to `rade-test` and is created if missing).
