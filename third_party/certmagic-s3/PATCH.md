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

Local patch: Exists is also true, with a warning, when the key could not be
listed, so ECH never reuses a config ID it could not check. Load no longer asks
Exists first: it reads the object and returns fs.ErrNotExist only for a real
"no such key" answer. Any other failure is returned as an error.

No changes to storage format, credentials, or module registration.

Local patch: Lock and Unlock are real. Upstream's did nothing, so servers sharing
a bucket could create ECH configs or order certificates at the same time. Each
contender writes a marker under locks/<name>/ and holds the lock only if a
listing shows no other live marker. A held marker is rewritten every 10 seconds
and counts as dead after 1 minute. This relies on read-after-write consistency:
Garage guarantees it in its default "consistent" mode, not in "degraded" or
"dangerous" mode.

Local patch: Delete leaves a directory alone while any object in it is younger
than 5 minutes, so a lock failure cannot make one server remove an ECH config
that another server is still writing.

Remove this replacement when the ss098 module releases an equivalent fix.
Run from the repository root (uses the build's dependency versions):

    go test github.com/ss098/certmagic-s3
