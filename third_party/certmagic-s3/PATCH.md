Based on github.com/ss098/certmagic-s3 v0.0.0-20250922022452-8af482af5f39.

Local patch: List uses a directory-boundary prefix, returns storage-relative
keys without trailing slashes, propagates listing errors, and avoids allocating
empty keys from the length of a buffered channel. Cancel the listing on early
return so the producer can stop.

Related: https://github.com/techknowlogick/certmagic-s3/pull/26
That PR targets a different AWS SDK implementation; this fork uses MinIO and
already passes the recursive flag through. Its missing trailing slash causes
ECH discovery to see configs itself instead of the numbered config directories.

Local patch: Delete also removes every object under the key, and Exists is true
for a key that has objects under it. S3 has no directories, so without this ECH
never removes an expired config directory and cannot see that a config ID is
taken. Delete refuses an empty key, which would empty the whole prefix.

No changes to storage format, credentials, locking, or module registration.

Remove this replacement when the ss098 module releases an equivalent fix.
Run from the repository root (uses the build's dependency versions):

    go test github.com/ss098/certmagic-s3
