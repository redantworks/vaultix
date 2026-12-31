package auth

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redantworks/vaultix/internal/domain"
	authsvc "github.com/redantworks/vaultix/internal/usecase/auth"
)

// End-to-end regression test for the bare OIDC redirect URI (TECH_DEBT F6):
// StartOIDCLogin sends redirect_uri verbatim, and the IdP appends only
// code+state on return, so the callback must resolve the provider from the
// pending login (state) instead of requiring a ?provider= query param. This
// test wires the REAL usecase service with in-memory ports and a fake IdP,
// then drives the HTTP start → callback round trip and checks that a
// session is issued. A second round trip pins the legacy behavior:
// callbacks that still carry ?provider=<id> keep working for that one
// provider.

const e2eBareCallback = "https://app/api/auth/oidc/callback"

// --- minimal in-memory ports for the real service ---

type e2eUsers struct {
	mu      sync.Mutex
	users   map[string]*domain.User
	byName  map[string]string
	roles   map[string]*domain.Role
	byRole  map[string]string
	members map[string]map[string]struct{}
	seq     int
}

func newE2EUsers() *e2eUsers {
	u := &e2eUsers{
		users: map[string]*domain.User{}, byName: map[string]string{},
		roles: map[string]*domain.Role{}, byRole: map[string]string{},
		members: map[string]map[string]struct{}{},
	}
	for _, name := range []string{domain.RoleAdministrator, domain.RoleOperator, domain.RoleReadOnly} {
		id := "role-" + name
		u.roles[id] = &domain.Role{ID: id, Name: name}
		u.byRole[name] = id
	}
	return u
}

func (f *e2eUsers) CreateUser(_ context.Context, u *domain.User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.byName[u.Username]; dup {
		return domain.ErrConflict
	}
	f.seq++
	u.ID = "user-e2e-1"
	cp := *u
	f.users[u.ID] = &cp
	f.byName[u.Username] = u.ID
	return nil
}

func (f *e2eUsers) GetUser(_ context.Context, id string) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *u
	return &cp, nil
}

func (f *e2eUsers) GetUserByUsername(_ context.Context, username string) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byName[username]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *f.users[id]
	return &cp, nil
}

func (f *e2eUsers) UpdateUser(_ context.Context, u *domain.User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[u.ID]; !ok {
		return domain.ErrNotFound
	}
	cp := *u
	f.users[u.ID] = &cp
	f.byName[u.Username] = u.ID
	return nil
}

func (f *e2eUsers) ListUsers(_ context.Context, _ domain.ListOptions) (domain.ListResult[domain.User], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.User
	for _, u := range f.users {
		out = append(out, *u)
	}
	return domain.ListResult[domain.User]{Items: out, Total: len(out)}, nil
}

func (f *e2eUsers) GetRole(_ context.Context, id string) (*domain.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.roles[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *r
	return &cp, nil
}

func (f *e2eUsers) GetRoleByName(_ context.Context, name string) (*domain.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byRole[name]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *f.roles[id]
	return &cp, nil
}

func (f *e2eUsers) ListRoles(_ context.Context) ([]domain.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.Role
	for _, r := range f.roles {
		out = append(out, *r)
	}
	return out, nil
}

func (f *e2eUsers) ListUserRoles(_ context.Context, userID string) ([]domain.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.Role
	for roleID := range f.members[userID] {
		if r, ok := f.roles[roleID]; ok {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (f *e2eUsers) GrantRole(_ context.Context, userID, roleID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.members[userID] == nil {
		f.members[userID] = map[string]struct{}{}
	}
	f.members[userID][roleID] = struct{}{}
	return nil
}

func (f *e2eUsers) RevokeRole(_ context.Context, userID, roleID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.members[userID], roleID)
	return nil
}

func (f *e2eUsers) ReplaceUserRoles(_ context.Context, userID string, roleIDs []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members[userID] = map[string]struct{}{}
	for _, id := range roleIDs {
		f.members[userID][id] = struct{}{}
	}
	return nil
}

var _ domain.UserRepository = (*e2eUsers)(nil)

type e2eProviders struct {
	mu     sync.Mutex
	provs  map[string]*domain.OIDCProvider
	idents map[string]*domain.UserExternalIdentity
	bySub  map[string]string
	seq    int
}

func newE2EProviders() *e2eProviders {
	return &e2eProviders{
		provs:  map[string]*domain.OIDCProvider{},
		idents: map[string]*domain.UserExternalIdentity{},
		bySub:  map[string]string{},
	}
}

func (f *e2eProviders) CreateProvider(_ context.Context, p *domain.OIDCProvider) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	p.ID = "prov-e2e-1"
	cp := *p
	f.provs[p.ID] = &cp
	return nil
}

func (f *e2eProviders) GetProvider(_ context.Context, id string) (*domain.OIDCProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.provs[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *p
	return &cp, nil
}

func (f *e2eProviders) GetProviderByIssuer(_ context.Context, issuer string) (*domain.OIDCProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.provs {
		if p.Issuer == issuer {
			cp := *p
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (f *e2eProviders) UpdateProvider(_ context.Context, p *domain.OIDCProvider) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.provs[p.ID]; !ok {
		return domain.ErrNotFound
	}
	cp := *p
	f.provs[p.ID] = &cp
	return nil
}

func (f *e2eProviders) ListProviders(_ context.Context) ([]domain.OIDCProvider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.OIDCProvider
	for _, p := range f.provs {
		out = append(out, *p)
	}
	return out, nil
}

func (f *e2eProviders) LinkIdentity(_ context.Context, i *domain.UserExternalIdentity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.bySub[i.Issuer+"\x00"+i.Subject]; dup {
		return domain.ErrConflict
	}
	i.ID = "ident-e2e-1"
	cp := *i
	f.idents[i.ID] = &cp
	f.bySub[i.Issuer+"\x00"+i.Subject] = i.ID
	return nil
}

func (f *e2eProviders) GetIdentity(_ context.Context, issuer, subject string) (*domain.UserExternalIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.bySub[issuer+"\x00"+subject]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *f.idents[id]
	return &cp, nil
}

func (f *e2eProviders) ListUserIdentities(_ context.Context, userID string) ([]domain.UserExternalIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.UserExternalIdentity
	for _, i := range f.idents {
		if i.UserID == userID {
			out = append(out, *i)
		}
	}
	return out, nil
}

func (f *e2eProviders) UpdateIdentity(_ context.Context, i *domain.UserExternalIdentity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.idents[i.ID]; !ok {
		return domain.ErrNotFound
	}
	cp := *i
	f.idents[i.ID] = &cp
	return nil
}

func (f *e2eProviders) UnlinkIdentity(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.idents[id]
	if !ok {
		return domain.ErrNotFound
	}
	delete(f.bySub, i.Issuer+"\x00"+i.Subject)
	delete(f.idents, id)
	return nil
}

var _ domain.OIDCProviderRepository = (*e2eProviders)(nil)

type e2eSessions struct {
	mu   sync.Mutex
	byID map[string]*domain.Session
	byH  map[string]string
	seq  int
}

func newE2ESessions() *e2eSessions {
	return &e2eSessions{byID: map[string]*domain.Session{}, byH: map[string]string{}}
}

func (f *e2eSessions) Create(_ context.Context, s *domain.Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	s.ID = "sess-e2e-1"
	cp := *s
	f.byID[s.ID] = &cp
	f.byH[s.TokenHash] = s.ID
	return nil
}

func (f *e2eSessions) GetByTokenHash(_ context.Context, h string) (*domain.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byH[h]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *f.byID[id]
	return &cp, nil
}

func (f *e2eSessions) Touch(_ context.Context, id string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	s.LastSeenAt = at
	return nil
}

func (f *e2eSessions) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.byID[id]; ok {
		delete(f.byH, s.TokenHash)
		delete(f.byID, id)
	}
	return nil
}

func (f *e2eSessions) DeleteByTokenHash(_ context.Context, h string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.byH[h]; ok {
		delete(f.byH, h)
		delete(f.byID, id)
	}
	return nil
}

func (f *e2eSessions) DeleteUserSessions(_ context.Context, userID, exceptID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, s := range f.byID {
		if s.UserID == userID && id != exceptID {
			delete(f.byH, s.TokenHash)
			delete(f.byID, id)
		}
	}
	return nil
}

func (f *e2eSessions) DeleteExpired(_ context.Context, now time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, s := range f.byID {
		if s.Expired(now) {
			delete(f.byH, s.TokenHash)
			delete(f.byID, id)
			n++
		}
	}
	return n, nil
}

var _ domain.SessionStore = (*e2eSessions)(nil)

// e2eIdP is the fake IdP: it records the redirect_uri the service sends and
// returns scripted claims on exchange, like a real Authorization Code flow.
type e2eIdP struct {
	mu sync.Mutex
	// claims are returned by the next Exchange call.
	claims *domain.OIDCClaims
	// lastRedirectURI/lastState record the most recent AuthURL call.
	lastRedirectURI string
	lastState       string
}

func (f *e2eIdP) AuthURL(_ *domain.OIDCProvider, state, _, _, redirectURI string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastState, f.lastRedirectURI = state, redirectURI
	return "https://idp.example/auth?state=" + url.QueryEscape(state), nil
}

func (f *e2eIdP) Exchange(_ context.Context, _ *domain.OIDCProvider, _, _, _ /*code, verifier, redirect*/, _ string) (*domain.OIDCClaims, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claims == nil {
		return nil, authsvc.ErrInvalidState
	}
	cp := *f.claims
	return &cp, nil
}

func (f *e2eIdP) LogoutURL(_ *domain.OIDCProvider, _ string) string { return "" }

var _ domain.OIDCClient = (*e2eIdP)(nil)

type e2eSecrets struct {
	mu sync.Mutex
	m  map[string]string
}

func (f *e2eSecrets) GetProviderSecret(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[id]
	if !ok {
		return "", domain.ErrNotFound
	}
	return v, nil
}

func (f *e2eSecrets) SetProviderSecret(_ context.Context, id, ct string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]string{}
	}
	f.m[id] = ct
	return nil
}

func (f *e2eSecrets) DeleteProviderSecret(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, id)
	return nil
}

type e2eBox struct{}

func (e2eBox) Encrypt(pt []byte) (string, error) { return "enc:" + string(pt), nil }
func (e2eBox) Decrypt(env string) ([]byte, error) {
	if !strings.HasPrefix(env, "enc:") {
		return nil, errE2EBox
	}
	return []byte(strings.TrimPrefix(env, "enc:")), nil
}

type e2eBoxErr string

func (e e2eBoxErr) Error() string { return string(e) }

const errE2EBox = e2eBoxErr("e2ebox: decrypt failed")

type e2eHash struct{}

func (e2eHash) Hash(password string) (string, error) { return "hash:" + password, nil }
func (e2eHash) Verify(hash, password string) error {
	if hash != "hash:"+password {
		return authsvc.ErrInvalidCredentials
	}
	return nil
}

func TestOIDCBareRedirectURIEndToEnd(t *testing.T) {
	ctx := context.Background()
	users, provs, sess, idp := newE2EUsers(), newE2EProviders(), newE2ESessions(), &e2eIdP{}
	svc, err := authsvc.NewService(authsvc.Deps{
		Users: users, Providers: provs, Sessions: sess,
		OIDC: idp, Secrets: &e2eSecrets{}, Box: e2eBox{}, Hash: e2eHash{},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	p, err := svc.CreateProvider(ctx, authsvc.ProviderInput{
		Name: "e2e-idp", Issuer: "https://idp.example", ClientID: "cid",
		GroupClaimNames:  []string{"groups"},
		GroupRoleMapping: map[string]string{"ops": domain.RoleOperator},
	}, "test")
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	r := newFakeRouter()
	var events []authsvc.AuditEvent
	Mount(r, Deps{
		Auth: svc, Users: &fakeUsers{}, Audit: testAuditor{&events},
		OIDCRedirectURL: e2eBareCallback,
	})
	start, callback := r.call("GET", "/api/auth/oidc/start"), r.call("GET", "/api/auth/oidc/callback")

	roundTrip := func(t *testing.T, withProviderParam bool) string {
		t.Helper()
		// 1. Start the login through the HTTP route with the bare
		// redirect URI configured.
		rec := doRequest(start, "GET", "/api/auth/oidc/start?provider="+p.ID, "", "")
		if rec.Code != http.StatusFound {
			t.Fatalf("start code = %d, want 302: %s", rec.Code, rec.Body.String())
		}
		idp.mu.Lock()
		gotRU, state := idp.lastRedirectURI, idp.lastState
		idp.mu.Unlock()
		if gotRU != e2eBareCallback {
			t.Fatalf("redirect_uri sent = %q, want bare %q", gotRU, e2eBareCallback)
		}
		if state == "" {
			t.Fatal("fake IdP saw no state")
		}
		// 2. The fake IdP authenticates the user and redirects back.
		// A bare redirect URI gets only code+state; the legacy
		// ?provider=<id> URI preserves the provider param.
		idp.mu.Lock()
		idp.claims = &domain.OIDCClaims{
			Subject: "sub-e2e", Issuer: p.Issuer,
			Email: "oidc.bare@example.com", Name: "OIDC Bare",
			Groups: []string{"ops"},
		}
		idp.mu.Unlock()
		target := "/api/auth/oidc/callback?code=code-e2e&state=" + url.QueryEscape(state)
		if withProviderParam {
			target += "&provider=" + url.QueryEscape(p.ID)
		}
		rec = doRequest(callback, "GET", target, "", "")
		if rec.Code != http.StatusFound {
			t.Fatalf("callback code = %d, want 302: %s", rec.Code, rec.Body.String())
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == "vaultix_session" && c.Value != "" {
				return c.Value
			}
		}
		t.Fatal("callback must set the session cookie")
		return ""
	}

	// Bare redirect URI: code+state only, no provider param.
	token := roundTrip(t, false)
	info, err := svc.ValidateSession(ctx, token)
	if err != nil {
		t.Fatalf("bare-callback session does not validate: %v", err)
	}
	if info.User.Email != "oidc.bare@example.com" {
		t.Fatalf("JIT user email = %q", info.User.Email)
	}
	if len(info.Roles) != 1 || info.Roles[0].Name != domain.RoleOperator {
		t.Fatalf("JIT roles = %+v, want [operator]", info.Roles)
	}
	if info.Session.OIDCProviderID != p.ID {
		t.Fatalf("session provider = %q, want %q", info.Session.OIDCProviderID, p.ID)
	}
	if got := svc.PendingCount(); got != 0 {
		t.Fatalf("pending logins = %d, want 0 (state must be single-use)", got)
	}

	// Legacy ?provider=<id> redirect URIs still work for that provider.
	legacyToken := roundTrip(t, true)
	if _, err := svc.ValidateSession(ctx, legacyToken); err != nil {
		t.Fatalf("legacy provider-param callback session does not validate: %v", err)
	}
}
