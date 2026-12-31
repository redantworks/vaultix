package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// SigV4 helpers for S3 query authentication (presigned URLs) and header
// authentication (direct Manager calls). The implementation covers exactly
// what this client needs: PUT/GET presigning with optional subresources and
// signed direct requests with a small fixed header set.

const (
	amzAlgorithm = "AWS4-HMAC-SHA256"
	s3Service    = "s3"
	aws4Request  = "aws4_request"
)

func hexEncode(b []byte) string {
	return hex.EncodeToString(b)
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(data))
	return h.Sum(nil)
}

func sha256Hex(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// deriveSigningKey builds kSigning = HMAC(HMAC(HMAC(HMAC("AWS4"+secret,
// date), region), service), "aws4_request").
func deriveSigningKey(secret, dateStamp, region string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, s3Service)
	return hmacSHA256(kService, aws4Request)
}

// encodeComponent percent-encodes s per SigV4 (RFC 3986 unreserved set plus
// uppercase hex). Slashes are preserved only for paths.
func encodeComponent(s string, isPath bool) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && isPath:
			b.WriteByte(c)
		default:
			const hexdigits = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hexdigits[c>>4])
			b.WriteByte(hexdigits[c&0x0f])
		}
	}
	return b.String()
}

// encodePath encodes an absolute request path, preserving slashes.
func encodePath(path string) string {
	return encodeComponent(path, true)
}

// canonicalSignedHeaders renders the canonical-headers block and the
// SignedHeaders value for host plus extra signed headers. Names are
// lowercased and sorted; values are trimmed with inner whitespace collapsed
// per SigV4. It rejects a "host" entry in extra (host is always signed)
// and empty values, failing closed on programmer error.
func canonicalSignedHeaders(host string, extra map[string]string) (block, signed string, err error) {
	names := make([]string, 0, len(extra)+1)
	values := make(map[string]string, len(extra)+1)
	names = append(names, "host")
	values["host"] = host
	for k, v := range extra {
		name := strings.ToLower(strings.TrimSpace(k))
		if name == "" {
			return "", "", fmt.Errorf("s3: signed header name is required")
		}
		if name == "host" {
			return "", "", fmt.Errorf("s3: signed header %q duplicates host", k)
		}
		value := canonicalHeaderValue(v)
		if value == "" {
			return "", "", fmt.Errorf("s3: signed header %q value is required", k)
		}
		if _, dup := values[name]; dup {
			return "", "", fmt.Errorf("s3: signed header %q is duplicated", k)
		}
		names = append(names, name)
		values[name] = value
	}
	slices.Sort(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n)
		b.WriteByte(':')
		b.WriteString(values[n])
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(names, ";"), nil
}

// canonicalHeaderValue trims surrounding whitespace and collapses inner
// runs to single spaces, per the SigV4 canonical-request rules.
func canonicalHeaderValue(v string) string {
	return strings.Join(strings.Fields(v), " ")
}

// canonicalQuery renders sorted, encoded k=v pairs joined by '&'.
func canonicalQuery(params url.Values) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for i, k := range keys {
		values := slices.Clone(params[k])
		slices.Sort(values)
		for j, v := range values {
			if i > 0 || j > 0 {
				b.WriteByte('&')
			}
			b.WriteString(encodeComponent(k, false))
			b.WriteByte('=')
			b.WriteString(encodeComponent(v, false))
		}
	}
	return b.String()
}
