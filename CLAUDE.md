# rade

Private container registry (OCI Distribution) storing everything in an
S3-compatible bucket. See README.md for the design and status.

## Conventions

- Commit messages follow Conventional Commits
  (https://www.conventionalcommits.org): `type(scope): summary`, with types
  such as `feat`, `fix`, `refactor`, `test`, `docs`, `build`, `ci`, `chore`.
  Scope is optional (e.g. `storage`, `probe`, `registry`). Mark breaking
  changes with `!` or a `BREAKING CHANGE:` footer.
- Go 1.27 or later; use current idioms (`go fix ./...` applies them).
- Standard library first. Dependencies: the AWS SDK for Go v2 (`aws`,
  `credentials`, `service/s3`, and smithy-go, which it pulls in). Nothing
  else without a good reason.
- Registry behaviour is checked against real clients, not just the spec:
  anything touching auth, uploads or manifests needs `test/e2e/run.sh` to
  pass.
- Code outside `internal/storage` uses the `storage.Storage` interface, never
  the SDK. `storage.Memory` stands in for S3 in unit tests; it enforces the
  S3 rules the registry relies on.
- Behaviour must hold on S3-compatible services, not just AWS: no SDK
  default checksums, path-style addressing, and only the S3 calls
  `rade probe` checks.

## Checks

```bash
gofmt -l .
```

```bash
go vet ./...
```

```bash
go test -race ./...
```

```bash
golangci-lint run ./...
```

S3 tests against versitygw and SeaweedFS (needs Docker): `test/s3/run.sh`.
End to end with the docker and podman clients (needs both):
`test/e2e/run.sh`.
