# Single Bucket API Key Design

## Intent

Archio had two kinds of bearer credential: a group API key (`ak_...`) that managed buckets and objects in every bucket of its group, and a per-bucket search key (`sk_...`) that could only search one bucket. Callers needed both to upload and then search the same documents. This change normalizes them into **one API key**: it is scoped to **a single bucket** and allows **uploads and search** (and everything else on that bucket).

## Decisions

- **One key type, `ak_...`, belongs to exactly one bucket.** The `api_keys` table has a required bucket edge; the group edge and the `search_keys` table are gone. The key's group is the bucket's group.
- **The key covers every bucket-level route:** `GET /v1/buckets/{bucket}`, object upload/list/versions/delete, `GET /v1/search`, `POST /v1/search/{searchId}/feedback` and `GET /v1/buckets/{bucket}/search-metrics`.
- **Any bucket other than the key's own answers `404 bucket_not_found`**, including another bucket of the same group. Search and feedback take the bucket from the key, never from the request.
- **Bucket and key management move to the admin (HTTP Basic auth)**, since a bucket-scoped key cannot create buckets:
  - `POST`/`GET /v1/admin/groups/{groupId}/buckets`, `DELETE /v1/admin/groups/{groupId}/buckets/{bucket}`
  - `POST`/`GET /v1/admin/groups/{groupId}/buckets/{bucket}/keys`, `DELETE .../keys/{keyId}`
  - An unknown or malformed group is `404 group_not_found`; a bucket outside that group is `404 bucket_not_found`.
- **Removed routes:** `POST`/`GET /v1/buckets`, `DELETE /v1/buckets/{bucket}`, `/v1/admin/groups/{groupId}/keys[/{keyId}]` and `/v1/buckets/{bucket}/search-keys[/{id}]`.
- **Unchanged:** the paths of object, search, feedback and metrics routes; the key format (`ak_` + 32 random bytes, base64url), SHA-256 hashing, display prefix and one-time plaintext; revocation by `revoked_at` (idempotent, keeps the original time); the public read URL.
- **Searches reference the API key** that ran them (`searches.api_key_searches`). Keys are only revoked, so the reference stays valid; deleting a bucket cascades to its keys, searches, results and feedback.
- **No data migration.** A database from before this change needs a fresh volume (`docker compose down -v`).

## Implementation

- `internal/auth`: one `Principal{KeyID, GroupID, BucketID, BucketName}` in the request context (`WithPrincipal` / `PrincipalFrom`); `GenerateKey` only.
- `internal/middlewares.APIKeyAuth`: accepts only `Bearer ak_...`, resolves the key through `admin.NewKeyAuthenticator` (non-revoked, with its bucket and group), bumps `last_used_at` at most once a minute, and stores the principal.
- `buckets.ForKey` resolves a path bucket against the principal; objects, `GET /v1/buckets/{bucket}` and metrics use it.

## Testing

- Middleware: malformed, `sk_` and non-`ak_` tokens are 401; a valid key sets the principal.
- Admin: key lifecycle under a bucket, authenticate returns the bucket principal, revoked and unknown keys are 401, another group's bucket is 404, unknown group is 404.
- Buckets: admin CRUD, cross-group 404, a key reads only its own bucket, deleting a bucket deletes its keys.
- Objects: a key of one bucket cannot upload, list, read versions or delete in a sibling bucket of the same group.
- Search: the same key searches, rates and reads metrics; revoked, unknown, `sk_` and uppercase-prefix tokens are 401; another bucket's key on metrics is 404.
- End to end: admin creates group, bucket and key; the key uploads and searches; another bucket's key gets 404; revocation gives 401 while read URLs stay public.
