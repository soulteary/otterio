# OtterIO policy condition hardening

This release follows
[RELEASE.2026-12-11T19-27-54Z](https://github.com/soulteary/otterio/releases/tag/RELEASE.2026-12-11T19-27-54Z)
and closes a policy condition-source mismatch in the server
([#60](https://github.com/soulteary/otterio/pull/60)). Storage, configuration
and S3 wire formats are unchanged.

## What changed

Condition evaluation now uses the request values that the S3 handler actually
executes:

- Listing handlers use only the first `prefix`, `delimiter`, and `max-keys`
  query value. Policy evaluation now uses the same first value. A `Prefix`
  header no longer satisfies an `s3:prefix` condition, and duplicate query
  values are not combined to satisfy it.
- Condition lookup resolves exact condition key names before canonical
  request-header spellings. Server-derived values (`aws:SourceIp`,
  `aws:SecureTransport`, `aws:CurrentTime`, `aws:username`, ...) retain
  precedence. Client headers contribute only to header-backed `x-amz-*`
  condition keys; supported JWT/LDAP claims remain available for their
  documented keys, and unsupported custom claims no longer populate condition
  values.
- Query parameters are no longer accepted as a substitute for object-lock
  request headers. Object-lock conditions use the headers or request body that
  the operation actually reads.
- ListObjects V1, ListObjects V2, ListObjects V2 metadata and
  ListObjectVersions use the same effective prefix for authorization and
  listing.

The lookup-order change aligns with upstream
[minio/pkg#226](https://github.com/minio/pkg/pull/226).

## Impact

A caller whose `s3:ListBucket` or `s3:ListBucketVersions` permission was limited
by `s3:prefix` could receive sibling object names and listing metadata outside
that scope. The listing exposes keys, sizes, ETags, timestamps and, for V2
metadata, the object's user metadata; it does not expose object contents. The
same lookup-order issue let a client header shadow a server-derived condition
value such as `aws:SourceIp`, so policies relying on those conditions must be
treated as affected until the server is upgraded. The issue was reported
privately; no OtterIO CVE has been assigned.

## Upgrade and rollback

Upgrade all server nodes. No storage, bucket-metadata or configuration
migration is required. Review policies that use `s3:prefix`, `s3:delimiter`,
`s3:max-keys`, `aws:SourceIp`, `aws:SecureTransport`, `aws:CurrentTime`,
`aws:username`, and supported JWT/LDAP condition keys, and ensure requests
carry the values the policy expects. Do not add client-side workarounds for the
affected headers or duplicate query parameters.

Retain the previous exact server/OC programs and images and back up
configuration before rollout. The
[Console migration and rollback guide](docs/console-migration-preparation.md)
and the [release procedure](docs/releasing.md) continue to apply. The release
body includes the full English Console migration announcement. Publication
requires acceptance of the exact packaged OtterIO/OC pair, immutable images,
manifests, release notes and the existing native/HTTPS/OIDC, permissions,
S3/Range, readiness and migration/rollback scope.
