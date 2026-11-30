# rade

rade is a private container registry that keeps everything in an S3
bucket. It is one stateless Go binary: `docker` and `podman` push to it and
pull from it, while blobs, manifests, tags and even the user list live as
plain objects in any S3-compatible service.

The name is the French for a roadstead, the sheltered water where ships lie
at anchor; the Rade de Genève is Geneva's.

## Status

Usable. `docker` and `podman` login, push and pull, multi-arch images,
chunked uploads, anonymous pulls of chosen repositories, and pull-only
users all work, and are tested end to end against SeaweedFS.

Not yet: garbage collection. Deleting tags or manifests leaves their blobs
in the bucket until it exists.

## Quick start

Create a bucket, then point rade at it:

```bash
export RADE_S3_ENDPOINT=https://s3.example.com RADE_S3_REGION=us-east-1 RADE_S3_BUCKET=images RADE_S3_ACCESS_KEY=... RADE_S3_SECRET_KEY=...
```

```bash
go build ./cmd/rade
```

Check the bucket does what rade needs, and add the rule that clears
abandoned uploads:

```bash
./rade probe
```

```bash
./rade lifecycle -apply
```

Make a token for each user. `rade token` prints the token, for the user,
and the line to put in `auth.json`:

```bash
./rade token ci
```

Write `auth.json` (see [Users and access](#users-and-access)) and upload it:

```bash
./rade auth -set auth.json
```

Run the registry and use it. Docker and Podman accept plain HTTP on
`localhost` (Podman wants `--tls-verify=false`):

```bash
./rade serve -addr :5000
```

```bash
docker login -u ci localhost:5000
```

```bash
docker push localhost:5000/team/app:v1
```

## Users and access

`auth.json`, in the bucket, lists users with the SHA-256 of their token,
and who may pull and push what:

```json
{
  "anonymous": { "pull": ["public/*", "tools/caddy"] },
  "users": {
    "ci":     { "token_sha256": "…", "push": ["*"] },
    "server": { "token_sha256": "…", "pull": ["*"] },
    "team":   { "token_sha256": "…", "pull": ["*"], "push": ["team/*"] }
  }
}
```

- A pattern is `*` (every repository), `name/*` (everything under `name/`,
  at any depth) or an exact repository name.
- `push` includes `pull` and deleting. Anonymous clients can only pull, and
  only what `anonymous.pull` lists; everything else needs a login.
- Users log in with their name and token: `docker login -u ci`, the token
  as the password.
- rade reads `auth.json` again every minute: adding a user, revoking one or
  making a repository public is one `rade auth -set`. Without a valid
  `auth.json`, every request is denied.

Under the hood rade uses the registry token flow, like Docker Hub: `/v2/`
answers with a Bearer challenge, and clients get a short-lived token from
rade's `/token`, with their credentials if they have some. That is what
makes anonymous pulls and authenticated pushes work together. Tokens are
signed with a key derived from the S3 secret key, so there is nothing more
to configure.

## Deploying

`rade serve` speaks plain HTTP. Anywhere other than `localhost`, put a TLS
proxy such as Caddy in front:

```
registry.example.com {
	reverse_proxy localhost:5000
}
```

rade builds the token URL from the request's `Host` and
`X-Forwarded-Proto`; set `RADE_PUBLIC_URL` (or `-url`) if the proxy does
not pass them. `/healthz` answers 200 for health checks.

Pulls are redirected to presigned bucket URLs, so layers flow from the
bucket to clients and rade itself needs little bandwidth or memory: a
service with free egress makes pulls free. Clients must be able to reach
the bucket's endpoint; set `RADE_REDIRECT=false` to serve layers through
rade instead.

Each upload in progress holds up to 16 MiB in memory.

## Configuration

| Variable | |
|---|---|
| `RADE_S3_ENDPOINT` | service URL, such as `https://s3.example.com` |
| `RADE_S3_REGION` | region (default `us-east-1`) |
| `RADE_S3_BUCKET` | bucket name; rade expects a bucket of its own |
| `RADE_S3_ACCESS_KEY` | access key, or `RADE_S3_ACCESS_KEY_FILE` naming a file holding it |
| `RADE_S3_SECRET_KEY` | secret key, or `RADE_S3_SECRET_KEY_FILE` |
| `RADE_S3_PATH_STYLE` | `false` to put the bucket in the host name (default `true`) |
| `RADE_ADDR` | `rade serve` listen address (default `:5000`) |
| `RADE_PUBLIC_URL` | external base URL, such as `https://registry.example.com` |
| `RADE_REDIRECT` | `false` to serve layers through rade rather than redirect |

## Design

- **Stateless.** All state is in the bucket, so rade can be restarted,
  moved or run twice without coordination.
- **Uploads** are streamed into 16 MiB multipart parts and hashed as they
  arrive. Between chunks the parts list and SHA-256 state are saved in the
  bucket, so chunked uploads work across restarts and instances. On
  completion the digest is checked and the object copied server-side to its
  final key; a blob pushed before is not stored twice.
- **Blobs are shared but linked per repository.** Each repository serves
  only the blobs pushed or mounted into it, so a private layer's digest is
  no key to it through a public repository.
- **Manifests are checked** on push: every blob and child manifest they
  refer to must be in the repository.
- **Garbage collection** (planned) runs daily: everything reachable from a
  tag, through indexes, is kept; unreferenced blobs and manifests older than
  24 hours are deleted. The age cutoff stands in for locking: a push in
  progress never loses its blobs.

### Bucket layout

```
auth.json                               users, token hashes, rights
blobs/sha256/<hex>                      layers, configs and manifests, stored once
repos/<name>/_blobs/sha256/<hex>        empty: the repository may serve this blob
repos/<name>/_manifests/sha256/<hex>    empty: the repository has this manifest
repos/<name>/_tags/<tag>                the tag's digest
uploads/<id>/                           uploads in progress
```

## Checking a bucket

`rade probe` writes a few objects under `rade-probe/`, checks reads,
overwrites, listings, multipart uploads, copies, presigned URLs and
lifecycle rules, then deletes what it wrote. Each check prints `ok`,
`WARN` (rade works, with the caveat shown) or `FAIL` (it cannot); the exit
status is 1 if any check fails.

`rade lifecycle -apply` adds a rule expiring `uploads/` and unfinished
multipart uploads after a day, keeping the bucket's other rules. Services
without lifecycle rules are fine: garbage collection will clear old uploads
too.

## Development

```bash
go test -race ./...
```

The storage tests against versitygw and SeaweedFS, in Docker:

```bash
test/s3/run.sh
```

They also run against any service when `RADE_TEST_S3_ENDPOINT`,
`RADE_TEST_S3_ACCESS_KEY` and `RADE_TEST_S3_SECRET_KEY` are set
(`RADE_TEST_S3_BUCKET` defaults to `rade-test` and is created if missing).

End to end, with the real `docker` and `podman` clients against rade over
SeaweedFS:

```bash
test/e2e/run.sh
```
