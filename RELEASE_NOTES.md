# OtterIO SDK and dependency update

This release follows [RELEASE.2026-12-15T19-14-38Z](https://github.com/soulteary/otterio/releases/tag/RELEASE.2026-12-15T19-14-38Z).

## What changed

- The server and Mint use [OtterIO SDK v7.3.6](https://github.com/soulteary/otterio-sdk/releases/tag/v7.3.6), including fixes for buffered multipart checksums and S3 endpoint handling.
- OtterIO Kits now use highwayhash v1.0.10, sha256-simd v1.0.7, simdjson-go v0.4.12, sio v0.5.8, crc64nvme v1.1.7 and md5-simd v1.2.5.
- Updated Go dependencies include Fiber v3.8.0, fasthttp v1.85.0, compress v1.21.0, reedsolomon v1.15.0 and the etcd v3.7.5 client.
- Source builds still require Go 1.27.5. The Go builder images now use Alpine 3.25. CI uses golangci-lint v2.16.0, stringer v0.54.0 and govulncheck v1.11.0.

## Upgrade and rollback

Keep the previous server and OC binaries or image digests, and back up the configuration before upgrading. Deploy the accepted server and OC versions together. Verify readiness and normal S3 operations with your deployment's configuration before resuming writes.

Refer to the [Console migration and rollback guide](docs/console-migration-preparation.md) and the [release procedure](docs/releasing.md) for the supported rollback boundary and packaged-pair checks.
