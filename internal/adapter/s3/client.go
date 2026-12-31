package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/redantworks/vaultix/internal/domain"
)

// Grant is a short-lived, single-object access grant minted for the data
// plane. The URL carries SigV4 query authentication and expires at
// ExpiresAt; it must be delivered to the authorized agent only and never
// logged (see RedactURL).
type Grant struct {
	Method    string
	URL       string
	Headers   map[string]string
	ExpiresAt time.Time
	Bucket    string
	ObjectKey string
}

// Client is a per-destination S3-compatible client. Every I/O call carries a
// context timeout (the configured default when the caller sets no deadline)
// and retries transient failures with exponential backoff.
type Client struct {
	scheme        string
	baseHost      string
	region        string
	bucket        string
	prefix        string
	access        string
	secret        string
	virtualHosted bool
	timeout       time.Duration
	httpClient    *http.Client
	maxTries      uint
	retryInitial  time.Duration
	maxTTL        time.Duration
	now           func() time.Time
}

// New builds a Client from cfg.
func New(cfg Config) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()
	scheme := "https"
	baseHost := "s3." + cfg.Region + ".amazonaws.com"
	if cfg.Endpoint != "" {
		u, _ := url.Parse(cfg.Endpoint) // validated above
		scheme = u.Scheme
		baseHost = u.Host
	}
	c := &Client{
		scheme:       scheme,
		baseHost:     baseHost,
		region:       cfg.Region,
		bucket:       cfg.Bucket,
		prefix:       strings.Trim(cfg.Prefix, "/"),
		access:       cfg.AccessKeyID,
		secret:       cfg.SecretAccessKey,
		timeout:      cfg.Timeout,
		httpClient:   cfg.HTTPClient,
		maxTries:     uint(cfg.MaxAttempts), //nolint:gosec // validated positive
		retryInitial: cfg.RetryInitialInterval,
		maxTTL:       cfg.MaxTTL,
		now:          cfg.Now,
	}
	// Virtual-hosted style needs wildcard DNS; IP/literal hosts and MinIO
	// style endpoints without it must use path style.
	c.virtualHosted = !cfg.UsePathStyle && dnsCompatibleBucket(cfg.Bucket) && !isIPHost(baseHost)
	return c, nil
}

// Prefix returns the destination key prefix the client scopes grants under.
func (c *Client) Prefix() string { return c.prefix }

// Bucket returns the destination bucket.
func (c *Client) Bucket() string { return c.bucket }

// target resolves host and raw path for key under the addressing style.
func (c *Client) target(key string) (host, path string) {
	if c.virtualHosted {
		return c.bucket + "." + c.baseHost, "/" + key
	}
	return c.baseHost, "/" + c.bucket + "/" + key
}

// bucketTarget resolves host and raw path for bucket-level calls.
func (c *Client) bucketTarget() (host, path string) {
	if c.virtualHosted {
		return c.bucket + "." + c.baseHost, "/"
	}
	return c.baseHost, "/" + c.bucket
}

// PresignPut mints a short-lived PUT grant for key, which must belong to
// jobID's scope. A zero ttl selects the default. The grant signs host only;
// the PUT must not carry any x-amz-* headers (strict SigV4 servers reject
// unsigned ones), so callers that stamp user metadata must use
// PresignPutWithChecksum instead.
func (c *Client) PresignPut(ctx context.Context, jobID, key string, ttl time.Duration) (Grant, error) {
	if err := ctx.Err(); err != nil {
		return Grant{}, fmt.Errorf("s3: presign PUT: %w", err)
	}
	if err := ValidateScopedKey(c.prefix, jobID, key); err != nil {
		return Grant{}, err
	}
	g, err := c.presign(http.MethodPut, key, nil, ttl, nil)
	if err != nil {
		return Grant{}, fmt.Errorf("s3: presign PUT: %w", err)
	}
	return g, nil
}

// ChecksumHeader is the user-metadata header carrying the staged payload's
// checksum ("sha256:<hex>"). The manager signs it into PUT grants and the
// agent sends it verbatim; signing (rather than merely sending) is what
// strict SigV4 servers require. The agent package mirrors this name.
const ChecksumHeader = "x-amz-meta-checksum"

// PresignPutWithChecksum mints a short-lived PUT grant for key with the
// checksum header signed in. sha256Hex is the bare hex sha256 of the exact
// bytes the agent will PUT; the returned Headers must be sent verbatim on
// the PUT (a signed header the request omits fails verification, and any
// other x-amz-* header fails strict servers as unsigned).
func (c *Client) PresignPutWithChecksum(ctx context.Context, jobID, key, sha256Hex string, ttl time.Duration) (Grant, error) {
	if err := ctx.Err(); err != nil {
		return Grant{}, fmt.Errorf("s3: presign PUT: %w", err)
	}
	if err := ValidateScopedKey(c.prefix, jobID, key); err != nil {
		return Grant{}, err
	}
	headers, err := signedChecksumHeaders(sha256Hex)
	if err != nil {
		return Grant{}, fmt.Errorf("s3: presign PUT: %w", err)
	}
	g, err := c.presign(http.MethodPut, key, nil, ttl, headers)
	if err != nil {
		return Grant{}, fmt.Errorf("s3: presign PUT: %w", err)
	}
	return g, nil
}

// signedChecksumHeaders validates a bare hex sha256 digest and renders the
// signed checksum header. Malformed digests fail closed: a grant must never
// pin metadata the verifier cannot reproduce.
func signedChecksumHeaders(sha256Hex string) (map[string]string, error) {
	digest := strings.ToLower(strings.TrimSpace(sha256Hex))
	if len(digest) != 64 || !isHexDigest(digest) {
		return nil, fmt.Errorf("s3: sha256 must be 64 hex chars")
	}
	return map[string]string{ChecksumHeader: "sha256:" + digest}, nil
}

// isHexDigest reports whether s is all ASCII hex digits.
func isHexDigest(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F' {
			continue
		}
		return false
	}
	return true
}

// PresignGet mints a short-lived GET grant for key, which must belong to
// jobID's scope. A zero ttl selects the default.
func (c *Client) PresignGet(ctx context.Context, jobID, key string, ttl time.Duration) (Grant, error) {
	if err := ctx.Err(); err != nil {
		return Grant{}, fmt.Errorf("s3: presign GET: %w", err)
	}
	if err := ValidateScopedKey(c.prefix, jobID, key); err != nil {
		return Grant{}, err
	}
	g, err := c.presign(http.MethodGet, key, nil, ttl, nil)
	if err != nil {
		return Grant{}, fmt.Errorf("s3: presign GET: %w", err)
	}
	return g, nil
}

// presignPutShaped mints a PUT grant for a job-scoped key without binding a
// specific job; used by the port-level Registry where the authorized job is
// unknown and the use-case layer enforces the binding instead.
func (c *Client) presignPutShaped(key string, ttl time.Duration) (Grant, error) {
	if err := ValidateJobScopedShape(c.prefix, key); err != nil {
		return Grant{}, err
	}
	return c.presign(http.MethodPut, key, nil, ttl, nil)
}

// presignPutShapedWithChecksum is the checksum-signed counterpart of
// presignPutShaped: the checksum header is folded into SignedHeaders and
// returned for the PUT to send verbatim.
func (c *Client) presignPutShapedWithChecksum(key, sha256Hex string, ttl time.Duration) (Grant, error) {
	if err := ValidateJobScopedShape(c.prefix, key); err != nil {
		return Grant{}, err
	}
	headers, err := signedChecksumHeaders(sha256Hex)
	if err != nil {
		return Grant{}, err
	}
	return c.presign(http.MethodPut, key, nil, ttl, headers)
}

// presignGetShaped is the GET counterpart of presignPutShaped.
func (c *Client) presignGetShaped(key string, ttl time.Duration) (Grant, error) {
	if err := ValidateJobScopedShape(c.prefix, key); err != nil {
		return Grant{}, err
	}
	return c.presign(http.MethodGet, key, nil, ttl, nil)
}

// presign builds a SigV4 query-authenticated URL for method + key, signing
// host plus any extra headers. Extra headers are part of the signature: the
// request must send them verbatim, and must not send any other x-amz-*
// headers (strict servers reject unsigned ones). A nil extras map signs host
// only, exactly as before.
func (c *Client) presign(method, key string, sub map[string]string, ttl time.Duration, headers map[string]string) (Grant, error) {
	ttl, err := normalizeTTL(ttl, c.maxTTL)
	if err != nil {
		return Grant{}, err
	}
	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := dateStamp + "/" + c.region + "/" + s3Service + "/" + aws4Request

	host, rawPath := c.target(key)
	canonicalURI := encodePath(rawPath)

	canonicalHeaders, signedHeaders, err := canonicalSignedHeaders(host, headers)
	if err != nil {
		return Grant{}, err
	}
	params := make(url.Values, len(sub)+5)
	for k, v := range sub {
		params.Set(k, v)
	}
	params.Set("X-Amz-Algorithm", amzAlgorithm)
	params.Set("X-Amz-Credential", c.access+"/"+scope)
	params.Set("X-Amz-Date", amzDate)
	params.Set("X-Amz-Expires", strconv.FormatInt(int64(ttl/time.Second), 10))
	params.Set("X-Amz-SignedHeaders", signedHeaders)
	canonicalQS := canonicalQuery(params)

	canonicalRequest := strings.Join([]string{
		method, canonicalURI, canonicalQS, canonicalHeaders, signedHeaders, "UNSIGNED-PAYLOAD",
	}, "\n")
	stringToSign := amzAlgorithm + "\n" + amzDate + "\n" + scope + "\n" + sha256Hex(canonicalRequest)
	signature := hexEncode(hmacSHA256(deriveSigningKey(c.secret, dateStamp, c.region), stringToSign))

	rawURL := c.scheme + "://" + host + canonicalURI + "?" + canonicalQS + "&X-Amz-Signature=" + signature
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		out[strings.ToLower(strings.TrimSpace(k))] = canonicalHeaderValue(v)
	}
	return Grant{
		Method:    method,
		URL:       rawURL,
		Headers:   out,
		ExpiresAt: now.Add(ttl),
		Bucket:    c.bucket,
		ObjectKey: key,
	}, nil
}

// Head returns stored size/checksum metadata for key. A missing object
// reports Exists=false with no error.
func (c *Client) Head(ctx context.Context, key string) (domain.ObjectMeta, error) {
	host, rawPath := c.target(key)
	rawURL := c.scheme + "://" + host + encodePath(rawPath)
	resp, err := c.roundTrip(ctx, http.MethodHead, rawURL, nil, "")
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && se.status == http.StatusNotFound {
			return domain.ObjectMeta{Exists: false}, nil
		}
		return domain.ObjectMeta{}, err
	}
	return domain.ObjectMeta{
		Size:     parseContentLength(resp.header.Get("Content-Length")),
		Checksum: checksumFromHeaders(resp.header),
		Exists:   true,
	}, nil
}

// Delete removes key; a missing object is success (idempotent prune).
func (c *Client) Delete(ctx context.Context, key string) error {
	host, rawPath := c.target(key)
	rawURL := c.scheme + "://" + host + encodePath(rawPath)
	_, err := c.roundTrip(ctx, http.MethodDelete, rawURL, nil, "")
	if err != nil {
		var se *statusError
		if errors.As(err, &se) && se.status == http.StatusNotFound {
			return nil
		}
		return err
	}
	return nil
}

// Ping tests destination connectivity and credentials with a HEAD Bucket
// call. The bucket name is safe to retain; credentials never are.
func (c *Client) Ping(ctx context.Context) error {
	host, rawPath := c.bucketTarget()
	rawURL := c.scheme + "://" + host + encodePath(rawPath)
	if _, err := c.roundTrip(ctx, http.MethodHead, rawURL, nil, ""); err != nil {
		return fmt.Errorf("s3: ping bucket %q: %w", c.bucket, err)
	}
	return nil
}

// signHeader applies SigV4 header authentication to a direct request.
func (c *Client) signHeader(req *http.Request, payloadHash string, now time.Time) {
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := dateStamp + "/" + c.region + "/" + s3Service + "/" + aws4Request

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalHeaders := "host:" + host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	canonicalRequest := strings.Join([]string{
		req.Method, req.URL.EscapedPath(), canonicalQuery(req.URL.Query()),
		canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")
	stringToSign := amzAlgorithm + "\n" + amzDate + "\n" + scope + "\n" + sha256Hex(canonicalRequest)
	signature := hexEncode(hmacSHA256(deriveSigningKey(c.secret, dateStamp, c.region), stringToSign))
	req.Header.Set("Authorization", amzAlgorithm+" Credential="+c.access+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
}

// response is a fully-read HTTP response.
type response struct {
	status int
	header http.Header
	body   []byte
}

// statusError is a non-retryable-by-default HTTP failure. url must already
// be redacted at construction.
type statusError struct {
	method string
	url    string
	status int
	body   string
}

func (e *statusError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("s3: %s %s: unexpected status %d", e.method, e.url, e.status)
	}
	return fmt.Sprintf("s3: %s %s: unexpected status %d: %s", e.method, e.url, e.status, e.body)
}

// roundTrip executes one request with per-call timeout and retry with
// backoff on transient failures (network errors, 408, 429, 5xx).
func (c *Client) roundTrip(ctx context.Context, method, rawURL string, body []byte, contentType string) (response, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	payload := body
	if payload == nil {
		payload = []byte{}
	}
	op := func() (response, error) {
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(payload))
		if err != nil {
			return response{}, backoff.Permanent(fmt.Errorf("s3: build request: %w", err))
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		c.signHeader(req, sha256HexBytes(payload), c.now().UTC())
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return response{}, err // network failure: retryable
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		header := resp.Header.Clone()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return response{status: resp.StatusCode, header: header, body: respBody}, nil
		}
		serr := &statusError{
			method: method,
			url:    RedactURL(rawURL),
			status: resp.StatusCode,
			body:   strings.TrimSpace(string(respBody)),
		}
		if resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusRequestTimeout ||
			resp.StatusCode >= 500 {
			if secs, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
				return response{}, errors.Join(serr, backoff.RetryAfter(secs))
			}
			return response{}, serr
		}
		return response{}, backoff.Permanent(serr)
	}
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = c.retryInitial
	return backoff.Retry(ctx, op,
		backoff.WithBackOff(bo),
		backoff.WithMaxTries(c.maxTries),
	)
}

// withTimeout applies the client default when the caller set no deadline.
func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout)
}

// parseRetryAfter parses a delta-seconds Retry-After value.
func parseRetryAfter(value string) (int, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	secs, err := strconv.Atoi(value)
	if err != nil || secs < 0 {
		return 0, false
	}
	return secs, true
}

// parseContentLength parses a Content-Length header, leniently.
func parseContentLength(value string) uint64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// isIPHost reports whether hostport names a literal IP (with optional port).
func isIPHost(hostport string) bool {
	h := hostport
	if hh, _, err := net.SplitHostPort(hostport); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	return net.ParseIP(h) != nil
}

// dnsCompatibleBucket reports whether bucket can be a DNS label for
// virtual-hosted style addressing.
func dnsCompatibleBucket(bucket string) bool {
	if len(bucket) < 3 || len(bucket) > 63 {
		return false
	}
	for i := 0; i < len(bucket); i++ {
		ch := bucket[i]
		if ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '.' {
			continue
		}
		return false
	}
	if bucket[0] == '.' || bucket[0] == '-' || bucket[len(bucket)-1] == '.' || bucket[len(bucket)-1] == '-' {
		return false
	}
	if strings.Contains(bucket, "..") {
		return false
	}
	return net.ParseIP(bucket) == nil
}
