package auth

import (
	"net/http"
	"strings"
	"testing"

	authsvc "github.com/redantworks/vaultix/internal/usecase/auth"
)

// Bare redirect URIs only get code+state back from the IdP: provider must
// be optional on the callback.
func TestOIDCCallbackWithoutProvider(t *testing.T) {
	r, fa, _, _ := testSetup()
	info := adminInfo()
	fa.completeRes = &authsvc.LoginResult{Token: "tok-bare", Session: info.Session, User: info.User, Roles: info.Roles}
	rec := doRequest(r.call("GET", "/api/auth/oidc/callback"), "GET",
		"/api/auth/oidc/callback?code=c&state=s", "", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("bare callback code = %d, want 302: %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == "vaultix_session" && c.Value == "tok-bare" {
			found = true
		}
	}
	if !found {
		t.Fatal("bare callback must set the session cookie")
	}
}

// IdP error redirects carry error+state with no code: they must surface the
// sanitized oidc_callback error (and an audit entry), not "missing parameters".
func TestOIDCCallbackErrorWithoutCode(t *testing.T) {
	r, _, _, events := testSetup()
	rec := doRequest(r.call("GET", "/api/auth/oidc/callback"), "GET",
		"/api/auth/oidc/callback?error=access_denied&state=s", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("idp error code = %d, want 400", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "oidc_callback") || !strings.Contains(body, "access_denied") {
		t.Fatalf("idp error body must carry sanitized code: %s", body)
	}
	if len(*events) == 0 {
		t.Fatal("idp error must audit")
	}

	// Unknown error codes are allowlisted to "error", never reflected.
	rec = doRequest(r.call("GET", "/api/auth/oidc/callback"), "GET",
		"/api/auth/oidc/callback?error=<script>alert(1)</script>&state=s", "", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("xss error code = %d, want 400", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<script>") {
		t.Fatalf("idp error code reflected: %s", rec.Body.String())
	}
}

// Missing state, or missing code with no error, is a 400.
func TestOIDCCallbackMissingParams(t *testing.T) {
	r, _, _, _ := testSetup()
	for name, target := range map[string]string{
		"missing state":     "/api/auth/oidc/callback?code=c",
		"missing code":      "/api/auth/oidc/callback?state=s",
		"missing both":      "/api/auth/oidc/callback",
		"provider only":     "/api/auth/oidc/callback?provider=p1",
		"provider and code": "/api/auth/oidc/callback?provider=p1&code=c",
	} {
		rec := doRequest(r.call("GET", "/api/auth/oidc/callback"), "GET", target, "", "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d, want 400", name, rec.Code)
		}
	}
}
