# RustFS presigned-URL incompatibility (SigV4 query auth)

Upstream: [Vaultix issue #1](https://github.com/redantworks/vaultix/issues/1).

**Root cause (verified 2026-12-31, see record below): this was a Vaultix
bug, not a RustFS defect.** RustFS 1.0.0 query auth is conformant: bare
SigV4 presigned PUTs succeed. What it rejects — exactly like AWS S3 — is
a presigned request carrying an `x-amz-*` header outside
`X-Amz-SignedHeaders`, with `403 AccessDenied` (`There were headers
present in the request which were not signed`). The Vaultix agent used to
attach `x-amz-meta-checksum` to every presigned PUT unsigned
(`SignedHeaders=host`), so strict servers rejected every upload while
lenient ones (S3Mock, older builds) accepted it. The issue's
`SignatureDoesNotMatch` evidence came from the invalid `aws s3 presign`
(GET-only — not a presigned PUT) + PUT control, which fails on every
server including AWS.
Strict enforcement is intentional server hardening — RustFS
[PR #7425](https://github.com/rustfs/rustfs/pull/7425) (GHSA-g8w9-qw9q-fghr,
merged 2026-09-07, in the 1.0.0 build) — matching AWS S3, SeaweedFS, and
versitygw. Current Vaultix signs the checksum header into each PUT grant,
so presigned mode works on strict servers.

## What would break on a genuinely affected server

No server with broken bare query auth is currently known — RustFS 1.0.0
is NOT one (see record below). If such a server were found, anything
that uploads via a presigned URL (SigV4 **query** authentication)
against it would fail:

- Vaultix agent uploads in the default `presigned` upload mode (the manager
  mints short-lived presigned PUT grants; the agent PUTs bytes straight to
  storage — see `internal/adapter/s3/doc.go`).
- Interoperating tools doing the same thing: SDK PUT presigners
  (`aws-sdk-go-v2` `PutObject`, boto3 `put_object`, …) + `curl -X PUT` —
  anything that signs a PUT into the query string instead of headers.
  (Note: `aws s3 presign` mints GET-only URLs per the AWS CLI reference,
  so it cannot produce the PUT probe — step 2 below uses boto3.)

On such a hypothetical server, header-auth SigV4 (`aws s3 cp`, SDK
clients with static credentials) would keep working, which is exactly
what would make the defect confusing: credentials, buckets, and
networking would all be fine.

## Affected versions

No affected version is currently known.

- **RustFS 1.0.0 is NOT affected**: its query auth verifies (bare
  presigned PUTs return HTTP 200; see record below). Upgrade Vaultix
  instead of working around the server.
- RustFS versions are not exhaustively mapped — **verify for your build**
  by running the control test below against your own endpoint; do not
  trust version numbers alone.

## Control test (proves it on any S3 endpoint)

Run from any host with AWS CLI v2, `curl`, and python3 with boto3
(`pip install boto3` if missing — step 2 needs it). Uses placeholders
only — substitute your endpoint, bucket, and credentials. Use the same
region your destination is configured with (`us-east-1` below is the
common default for S3-compatible servers).

```bash
export AWS_ACCESS_KEY_ID=<your-access-key-id>
export AWS_SECRET_ACCESS_KEY=<your-secret-access-key>
export AWS_EC2_METADATA_DISABLED=true
ENDPOINT=http://<s3-host>:9000
BUCKET=<bucket>
echo hello > /tmp/vaultix-probe.txt

# 1. Positive control: header-auth upload. Expect success.
aws --endpoint-url "$ENDPOINT" --region us-east-1 s3 cp \
  /tmp/vaultix-probe.txt s3://$BUCKET/vaultix-probe/header-auth.txt

# 2. Query-auth probe: presigned PUT. Capture the HTTP status + body.
# `aws s3 presign` MUST NOT be used here: it mints GET-only URLs, and
# PUTing to a GET-signed URL fails with SignatureDoesNotMatch on every
# server (including AWS) — a false positive. Mint a real PUT URL:
URL=$(python3 - "$ENDPOINT" "$BUCKET" <<'EOF'
import boto3, os, sys
from botocore.config import Config
endpoint, bucket = sys.argv[1], sys.argv[2]
s3 = boto3.client('s3', endpoint_url=endpoint,
    region_name='us-east-1',
    aws_access_key_id=os.environ['AWS_ACCESS_KEY_ID'],
    aws_secret_access_key=os.environ['AWS_SECRET_ACCESS_KEY'],
    config=Config(signature_version='s3v4', s3={'addressing_style': 'path'}))
print(s3.generate_presigned_url('put_object',
    Params={'Bucket': bucket, 'Key': 'vaultix-probe/query-auth.txt'},
    ExpiresIn=300))
EOF
)
curl -sS -o /tmp/vaultix-presign-resp.txt -w 'HTTP %{http_code}\n' \
  -X PUT --upload-file /tmp/vaultix-probe.txt "$URL"
cat /tmp/vaultix-presign-resp.txt
```

Reading the outcome:

| Step 1 (`s3 cp`) | Step 2 (presigned PUT) | Meaning |
|---|---|---|
| succeeds | `HTTP 200` | Query auth works — server not affected. |
| succeeds | `HTTP 403` + `SignatureDoesNotMatch` | **Bare query auth broken on this server.** No such server is currently known (RustFS 1.0.0 returns `HTTP 200` here — see record below); if you reproduce this with the boto3-minted bare PUT above, no client-side fix (Vaultix included) can help — remediate below. |
| fails | anything | Inconclusive — fix credentials, bucket, region, or network first, then re-run. |

If step 2 returns `HTTP 200` here but Vaultix uploads fail with
`s3:AccessDenied` naming unsigned headers, the server is strict and
correct — the agent/manager predates checksum-signed grants. Upgrade
Vaultix (remediation step 1); do not switch to `direct` for this.

(If your endpoint uses a self-signed cert, add `--no-verify-ssl` to the
`aws` commands and `-k` to the `curl` command. If step 1 fails with an
addressing error, the CLI is attempting virtual-hosted style: run
`aws configure set s3.addressing_style path` first — there is no
`AWS_S3_ADDRESSING_STYLE` env var, the config file is the only switch.
The boto3 snippet in step 2 already pins path style.)

## Verification record (2026-12-31)

Probed a stock RustFS 1.0.0 (`rustfs 1.0.0`, build 2026-09-16, commit
`d47f54b`, tag `1.0.0`) with boto3 1.45.11 (header-auth `put_object`,
then presigned PUTs) and Vaultix-minted grants (`internal/adapter/s3`
presign), on direct (`127.0.0.1:9000`) and reverse-proxied endpoints —
identical outcomes on both, no credentials or signed URLs logged:

| Probe | Direct | Proxied |
|---|---|---|
| boto3 header-auth PUT + GET | OK | OK |
| boto3 presigned PUT, bare | HTTP 200 | HTTP 200 |
| boto3 presigned PUT, SIGNED `x-amz-meta-checksum` | HTTP 200 | HTTP 200 |
| boto3 presigned PUT, UNSIGNED `x-amz-meta-checksum` | 403 `AccessDenied` (unsigned headers) | same |
| Vaultix header-auth Ping | OK | OK |
| Vaultix grant PUT, bare | HTTP 200 | HTTP 200 |
| Vaultix grant PUT, pre-fix shape (unsigned checksum header) | 403 `AccessDenied` (unsigned headers) | same |
| Vaultix grant PUT, checksum-SIGNED (the fix) | HTTP 200 | HTTP 200 |
| Vaultix grant GET round-trip after fixed PUT | HTTP 200, bytes match | same |

Conclusion: RustFS 1.0.0 enforces strict SigV4 exactly like AWS;
bare and signed-header presigned PUTs pass, unsigned `x-amz-*` headers
fail. The Vaultix fix (signing the checksum header) verifies live on
both endpoints.

## Remediation decision tree

1. **Upgrade Vaultix first (agent + manager).** Checksum-signed PUT
grants make the default `presigned` upload mode work on strict SigV4
servers (RustFS 1.0.0, AWS), keeping destination credentials on the
manager behind short-lived grants. Re-run the failing backup after
upgrading — a strict-server 403 becomes a 200 with no config change.
2. **Else, only if the control test proves BARE query auth broken**
(step 2 above returns `HTTP 403` for a boto3-minted bare presigned
PUT — not reproducible on RustFS 1.0.0), opt the destination into
direct upload:
   - Set the destination's `upload_mode` to `direct` (default is
     `presigned`; sending the destination's full key pair with each job
     is the fallback path).
   - **Warnings — read before enabling:**
     - The manager sends the destination's FULL, long-lived S3 key pair
       to the agent with every job over the agent channel: anyone who can
       read a poll response (or compromise the agent host) owns the bucket.
       The keys stay valid after the job — rotate the destination's keys
       if exposure is suspected. Prefer keeping keys server-side behind
       short-lived presigned grants (the default `presigned` mode).
     - Transport must be TLS end to end (agent↔manager and agent↔storage);
       never enable `direct` over plain HTTP outside an isolated lab.
     - Audit implications: uploads authenticate as the destination identity
       rather than via single-purpose presigned grants, so per-URL
       attribution in storage-side access logs is weaker.
     - **Never enable `direct` unless step 2 of the control test above
       returns `403` for the bare presigned PUT.** It is a workaround
       for a genuinely broken server, not a performance or convenience
       option — and not the remedy for `s3:AccessDenied` unsigned-header
       failures, which mean Vaultix needs upgrading (step 1).

> Field-name note (verified at integration): the destination-level field
> is `upload_mode: presigned|direct` (default `presigned`, API + storage),
> and a polled direct-mode job carries `upload_mode: "direct"` plus a
> seven-field `destination_credential` (`access_key_id`,
> `secret_access_key`, `endpoint`, `region`, `bucket`, `use_path_style`,
> `prefix`).
