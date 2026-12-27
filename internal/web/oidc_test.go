package web

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"

	"github.com/juev/freshgo/internal/store"
)

const (
	oidcTestClient = "freshgo-client"
	oidcTestSecret = "the secret of the client"
)

// provider is an OpenID Connect provider of a test. It signs in whoever the
// test says is sitting at the browser.
type provider struct {
	t      *testing.T
	server *httptest.Server
	key    *rsa.PrivateKey
	// user is the preferred_username of the next sign-in.
	user string
	// spoil changes the claims of the next ID token before it is signed;
	// signWith signs it with another key than the provider publishes.
	spoil    func(claims map[string]any)
	signWith *rsa.PrivateKey
	// codes are the sign-ins the provider has sent the browser back with.
	codes map[string]providerCode
	// hold, when set, keeps every request for what the provider says about
	// itself waiting until it is closed, and then fails it; held counts them.
	hold chan struct{}
	held atomic.Int32
	// scopes are the scopes the discovery document lists; scope is what the
	// client is expected to ask for.
	scopes []string
	scope  string
	// groups are the groups of the user; they are released in the ID token or
	// at the userinfo endpoint, as groupsAt says, and only to a client that
	// asked for the scope groups when scoped is set. userinfo, when set, puts
	// an endpoint of that name into the discovery document.
	groups   []string
	groupsAt string
	scoped   bool
	userinfo bool
	// lastCode is the sign-in the userinfo endpoint answers for.
	lastCode providerCode
	// spoilInfo changes the claims of the userinfo answer.
	spoilInfo func(claims map[string]any)
}

type providerCode struct {
	nonce, challenge, user, scope, maxAge string
	issued                                int64
}

// releases reports whether the provider gives the groups to the client of the
// sign-in at the place.
func (p *provider) releases(code providerCode, at string) bool {
	return p.groups != nil && p.groupsAt == at && (!p.scoped || slices.Contains(strings.Fields(code.scope), "groups"))
}

// userInfo answers the client that holds the access token of the last sign-in.
func (p *provider) userInfo(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer access" {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	claims := map[string]any{"sub": "subject of " + p.lastCode.user, "preferred_username": p.lastCode.user}
	if p.releases(p.lastCode, "userinfo") {
		claims["groups"] = p.groups
	}
	if p.spoilInfo != nil {
		p.spoilInfo(claims)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(claims)
}

func newProvider(t *testing.T) *provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{t: t, key: key, codes: map[string]providerCode{}}
	discovery := &oidctest.Server{
		PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "key", Algorithm: oidc.RS256}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userInfo)
	mux.Handle("/", discovery)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		if p.hold != nil {
			p.held.Add(1)
			<-p.hold
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		// What the provider says beyond the stub: the scopes, the endpoint.
		recorded := httptest.NewRecorder()
		discovery.ServeHTTP(recorded, r)
		var document map[string]any
		if err := json.Unmarshal(recorded.Body.Bytes(), &document); err != nil {
			t.Error(err)
			http.Error(w, "stub failed", http.StatusInternalServerError)
			return
		}
		if p.scopes != nil {
			document["scopes_supported"] = p.scopes
		}
		if p.userinfo {
			document["userinfo_endpoint"] = p.server.URL + "/userinfo"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(document)
	})
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	discovery.SetIssuer(p.server.URL)
	return p
}

// token trades a code for an ID token, as the provider does when the
// client proves it is the one that started the sign-in.
func (p *provider) token(w http.ResponseWriter, r *http.Request) {
	// In the header the two are form-encoded (RFC 6749, 2.3.1).
	id, secret, _ := r.BasicAuth()
	id, _ = url.QueryUnescape(id)
	secret, _ = url.QueryUnescape(secret)
	if id == "" {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	code, known := p.codes[r.PostFormValue("code")]
	delete(p.codes, r.PostFormValue("code"))
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if id != oidcTestClient || secret != oidcTestSecret || !known || r.PostFormValue("grant_type") != "authorization_code" ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != code.challenge {
		p.t.Errorf("the token request is not that of the client: client %q, code known %v, form %v", id, known, r.PostForm)
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	claims := map[string]any{
		"iss": p.server.URL, "aud": oidcTestClient, "sub": "subject of " + code.user,
		"exp": time.Now().Add(time.Hour).Unix(), "iat": code.issued, "auth_time": code.issued,
		"nonce": code.nonce, "preferred_username": code.user,
	}
	p.lastCode = code
	if p.releases(code, "id_token") {
		claims["groups"] = p.groups
	}
	if p.spoil != nil {
		p.spoil(claims)
	}
	raw, _ := json.Marshal(claims)
	key := p.key
	if p.signWith != nil {
		key = p.signWith
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "access", "token_type": "Bearer",
		"id_token": oidctest.SignIDToken(key, "key", oidc.RS256, string(raw)),
	})
}

// signIn takes the browser of the site to the provider and back, the way
// the pages lead, and returns what the site says to the browser that comes
// back. change, when given, alters the address the provider sends back to.
func (p *provider) signIn(s *site, next string, change func(back url.Values)) answer {
	s.t.Helper()
	start := s.get("/oidc/login?" + url.Values{"next": {next}}.Encode())
	if start.status != http.StatusSeeOther {
		s.t.Fatalf("GET /oidc/login: status %d\n%s", start.status, start.body)
	}
	at, err := url.Parse(start.header.Get("Location"))
	if err != nil || !strings.HasPrefix(at.String(), p.server.URL+"/") {
		s.t.Fatalf("the sign-in starts at %q, want the provider", start.header.Get("Location"))
	}
	q := at.Query()
	if q.Get("client_id") != oidcTestClient || q.Get("response_type") != "code" || q.Get("scope") != p.scope ||
		q.Get("redirect_uri") != "https://reader.example/oidc/callback" || q.Get("code_challenge_method") != "S256" ||
		len(q.Get("state")) < 32 || len(q.Get("nonce")) < 32 {
		s.t.Fatalf("what the provider is asked: %v", q)
	}
	code := fmt.Sprintf("code-%d", len(p.codes)+1)
	p.codes[code] = providerCode{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), user: p.user, scope: q.Get("scope"), maxAge: q.Get("max_age"), issued: s.h.now().Unix()}
	back := url.Values{"code": {code}, "state": {q.Get("state")}}
	if change != nil {
		change(back)
	}
	return s.get("/oidc/callback?" + back.Encode())
}

// withProvider runs a test on the reference installation with a provider
// to sign in through.
func withProvider(t *testing.T, test func(t *testing.T, s *site, p *provider)) {
	t.Helper()
	p := newProvider(t)
	imported(t, Options{BaseURL: "https://reader.example", OIDCClientSecret: oidcTestSecret}, func(t *testing.T, s *site) {
		s.system(func(system *store.System) {
			system.OIDC = store.OIDC{Issuer: p.server.URL, ClientID: oidcTestClient}
			system.HTTPAuthAutoRegister = false
		})
		p.user, p.spoil, p.signWith, p.scope = "alice", nil, nil, "openid profile"
		p.scopes, p.groups, p.groupsAt, p.scoped, p.userinfo, p.spoilInfo = nil, nil, "", false, false, nil
		s.whoami(members)
		test(t, s, p)
	})
}

func (s *site) signedInAs() string {
	s.t.Helper()
	a := s.get("/test/whoami")
	if a.status != http.StatusOK {
		return ""
	}
	return a.body
}

// A visitor signs in through the provider as the user it names.
func TestOIDCSignIn(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		host := strings.TrimPrefix(p.server.URL, "http://")
		page := s.shown("/login?next=%2Fsubscriptions")
		if a := s.get("/oidc/login?next=%2Fsubscriptions"); a.header.Get("Cross-Origin-Opener-Policy") != "same-origin" {
			t.Errorf("GET /oidc/login: Cross-Origin-Opener-Policy = %q, want same-origin", a.header.Get("Cross-Origin-Opener-Policy"))
		}
		if !strings.Contains(page, `<a href="/oidc/login?next=%2Fsubscriptions" hx-boost="false">Sign in with `+host+`</a>`) || !strings.Contains(page, `name="password"`) {
			t.Errorf("the login page does not offer the provider next to the password:\n%s", page)
		}

		a := p.signIn(s, "/subscriptions", nil)
		if a.status != http.StatusSeeOther || a.header.Get("Location") != "/subscriptions" {
			t.Fatalf("back from the provider: status %d, Location %q\n%s", a.status, a.header.Get("Location"), a.body)
		}
		if a.header.Get("Cross-Origin-Opener-Policy") != "same-origin" {
			t.Errorf("OIDC callback: Cross-Origin-Opener-Policy = %q, want same-origin", a.header.Get("Cross-Origin-Opener-Policy"))
		}
		if who := s.signedInAs(); who != "alice, administrator" {
			t.Errorf("signed in as %q, want alice", who)
		}
		if _, kept := s.cookies[oidcCookie]; kept {
			t.Error("the browser still holds the sign-in it brought back")
		}
		if c := s.cookies[sessionCookie]; c == nil || !c.HttpOnly || !c.Secure || c.MaxAge != 0 {
			t.Errorf("the cookie of the login = %+v", c)
		}

		// Another user at the browser takes over.
		alices := s.cookies[sessionCookie].Value
		p.user = "bob"
		if a := p.signIn(s, "https://elsewhere.example/", nil); a.status != http.StatusSeeOther || a.header.Get("Location") != "/" {
			t.Errorf("a sign-in that asks to land on another site: status %d, Location %q", a.status, a.header.Get("Location"))
		}
		if who := s.signedInAs(); who != "bob" {
			t.Errorf("signed in as %q, want bob", who)
		}
		if session, err := s.db.Session(t.Context(), tokenHash(alices), time.Now().Unix()); err == nil {
			t.Errorf("the login alice had is still there: %+v", session)
		}
		if a := p.signIn(s, "/"+strings.Repeat("a", maxOIDCNext), nil); a.status != http.StatusSeeOther || a.header.Get("Location") != "/" {
			t.Errorf("a sign-in with a landing page too long to keep: status %d, Location %.40q", a.status, a.header.Get("Location"))
		}
	})
}

func TestOIDCPersistentSession(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		const idle = 14 * 24 * time.Hour
		start := time.Now().Truncate(time.Second)
		now := start
		s.h.now = func() time.Time { return now }
		s.h.oidcSessionDuration = idle
		s.h.oidcSessionMaxAge = 30 * 24 * time.Hour
		s.system(func(system *store.System) { system.Limits.CookieDuration = 7 * 86400 })

		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("OIDC callback returned %d: %s", a.status, a.body)
		}
		cookie := s.cookies[sessionCookie]
		if cookie == nil || cookie.MaxAge != int(idle/time.Second) || !cookie.Secure || !cookie.HttpOnly {
			t.Fatalf("session cookie = %+v, want a secure, persistent two-week cookie", cookie)
		}
		hash := tokenHash(cookie.Value)
		assertExpiry := func(want time.Time) {
			t.Helper()
			session, err := s.db.Session(t.Context(), hash, now.Unix())
			if err != nil {
				t.Fatal(err)
			}
			if !session.Persistent || session.Expires != want.Unix() {
				t.Fatalf("session persistent = %v, expiry = %d, want %d", session.Persistent, session.Expires, want.Unix())
			}
		}
		assertExpiry(start.Add(idle))

		password := url.Values{"password": {"alice-web-password"}, "new": {"new-password"}, "again": {"new-password"}}
		if a := s.post("/settings/profile/password", password); a.status != http.StatusSeeOther {
			t.Fatalf("password change returned %d: %s", a.status, a.body)
		}
		cookie = s.cookies[sessionCookie]
		if cookie == nil || cookie.MaxAge != int(idle/time.Second) || tokenHash(cookie.Value) == hash {
			t.Fatalf("password change did not rotate the two-week session cookie")
		}
		hash = tokenHash(cookie.Value)
		assertExpiry(start.Add(idle))

		now = start.Add(13 * 24 * time.Hour)
		a := s.get("/test/whoami")
		if a.status != http.StatusOK || !strings.Contains(a.header.Get("Set-Cookie"), "Max-Age=1209600") {
			t.Fatalf("active session returned %d, want success with a renewed cookie", a.status)
		}
		assertExpiry(now.Add(idle))

		now = now.Add(idle)
		if who := s.signedInAs(); who != "" {
			t.Errorf("idle session still signed in as %q", who)
		}
	})
}

func TestOIDCShorterIdleTimeout(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		now := time.Now().Truncate(time.Second)
		s.h.now = func() time.Time { return now }
		s.h.oidcSessionDuration = 14 * 24 * time.Hour
		s.h.oidcSessionMaxAge = 24 * time.Hour
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("initial sign-in returned %d", a.status)
		}

		// The stored expiry still reflects the longer timeout.
		s.h.oidcSessionDuration = 12 * time.Hour
		now = now.Add(24 * time.Hour)
		if a := s.get("/login"); a.status != http.StatusOK {
			t.Fatalf("expired session returned %d, want the login form", a.status)
		}
	})
}

func TestOIDCSessionRequiresProviderCheck(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		const maxAge = 24 * time.Hour
		start := time.Now().Truncate(time.Second)
		now := start
		s.h.now = func() time.Time { return now }
		s.h.oidcSessionDuration = 14 * 24 * time.Hour
		s.h.oidcSessionMaxAge = maxAge

		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("initial sign-in returned %d", a.status)
		}
		now = start.Add(2 * time.Minute)
		password := url.Values{"password": {"alice-web-password"}, "new": {"new-password"}, "again": {"new-password"}}
		oldCookie := s.cookies[sessionCookie]
		if a := s.post("/settings/profile/password", password); a.status != http.StatusSeeOther {
			t.Fatalf("password change returned %d", a.status)
		}
		copied := s.cookies[sessionCookie]
		if copied.Value == oldCookie.Value {
			t.Fatal("password change did not rotate the session")
		}
		now = start.Add(maxAge - time.Second)
		if a := s.get("/test/whoami"); a.status != http.StatusOK || a.header.Get("Set-Cookie") == "" {
			t.Fatalf("expected idle renewal just before the provider check, got %d", a.status)
		}
		now = start.Add(maxAge)
		if who := s.signedInAs(); who != "" {
			t.Fatalf("session at its provider-check deadline signed in as %q", who)
		}
		a := s.get("/subscriptions")
		login := a.header.Get("Location")
		if a.status != http.StatusSeeOther || login != "/login?next=%2Fsubscriptions" {
			t.Fatalf("protected page returned %d, Location %q", a.status, login)
		}
		if a := s.get(login); a.status != http.StatusSeeOther || a.header.Get("Location") != "/oidc/login?next=%2Fsubscriptions" {
			t.Fatalf("login did not start a provider check, got %d, Location %q", a.status, a.header.Get("Location"))
		}
		if a := s.do(http.MethodGet, login, map[string]string{"HX-Request": "true"}); a.status != http.StatusNoContent || a.header.Get("HX-Redirect") != "/oidc/login?next=%2Fsubscriptions" {
			t.Fatalf("HTMX login did not start a top-level provider check, got %d", a.status)
		}
		if a := p.signIn(s, "/subscriptions", func(q url.Values) { q.Set("error", "login_required") }); a.status != http.StatusForbidden {
			t.Fatalf("unsuccessful provider check returned %d", a.status)
		}
		if who := s.signedInAs(); who != "" {
			t.Fatalf("failed check restored %q", who)
		}
		if a := p.signIn(s, "/subscriptions", nil); a.status != http.StatusSeeOther || a.header.Get("Location") != "/subscriptions" {
			t.Fatalf("successful provider check returned %d, Location %q", a.status, a.header.Get("Location"))
		}
		if s.cookies[sessionCookie].Value == copied.Value {
			t.Fatal("successful check reused the old cookie")
		}
		if _, err := s.db.Session(t.Context(), tokenHash(copied.Value), now.Unix()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("old session lookup error = %v, want not found", err)
		}
		if who := s.signedInAs(); who != "alice, administrator" {
			t.Fatalf("after the check signed in as %q", who)
		}
	})
}

// What does not come from the sign-in this browser started, or names
// nobody who may log in, logs nobody in.
func TestOIDCRefusals(t *testing.T) {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		refused := func(what string, status int, a answer) {
			t.Helper()
			if a.status != status || !strings.Contains(a.body, "Signing in through the provider did not work.") || !strings.Contains(a.body, `name="password"`) {
				t.Errorf("%s: status %d, want %d and the login page with the message\n%s", what, a.status, status, a.body)
			}
			if who := s.signedInAs(); who != "" {
				t.Errorf("%s: signed in as %q", what, who)
			}
			if _, kept := s.cookies[oidcCookie]; kept {
				t.Errorf("%s: the browser still holds the sign-in", what)
			}
			p.user, p.spoil, p.signWith = "alice", nil, nil
			clear(p.codes)
		}

		refused("another state", http.StatusBadRequest, p.signIn(s, "/", func(back url.Values) { back.Set("state", "x") }))
		refused("no state", http.StatusBadRequest, p.signIn(s, "/", func(back url.Values) { back.Del("state") }))
		refused("an answer without a sign-in", http.StatusBadRequest, s.get("/oidc/callback?code=code-1&state="))
		refused("the provider says no", http.StatusForbidden, p.signIn(s, "/", func(back url.Values) { back.Set("error", "access_denied") }))

		p.spoil = func(claims map[string]any) { claims["nonce"] = "of another sign-in" }
		refused("another nonce", http.StatusBadGateway, p.signIn(s, "/", nil))
		p.spoil = func(claims map[string]any) { claims["aud"] = "another-client" }
		refused("a token for another client", http.StatusBadGateway, p.signIn(s, "/", nil))
		p.spoil = func(claims map[string]any) { claims["iss"] = "https://elsewhere.example" }
		refused("a token of another issuer", http.StatusBadGateway, p.signIn(s, "/", nil))
		p.spoil = func(claims map[string]any) { claims["exp"] = time.Now().Add(-time.Hour).Unix() }
		refused("a token that has expired", http.StatusBadGateway, p.signIn(s, "/", nil))
		p.signWith = other
		refused("a token signed by somebody else", http.StatusBadGateway, p.signIn(s, "/", nil))

		// An answer is taken once.
		first := p.signIn(s, "/", nil)
		if first.status != http.StatusSeeOther {
			t.Fatalf("a sign-in: status %d", first.status)
		}
		_ = s.post("/logout", nil)
		refused("an answer brought twice", http.StatusBadRequest, s.get("/oidc/callback?code=code-1&state=whatever"))

		p.user = "carol"
		refused("a name nobody has", http.StatusForbidden, p.signIn(s, "/", nil))
		p.user = "not a name"
		refused("what cannot be a name", http.StatusForbidden, p.signIn(s, "/", nil))
		p.spoil = func(claims map[string]any) {
			claims["sub"] = "a subject nobody has"
			delete(claims, "preferred_username")
		}
		refused("no name for a subject nobody has", http.StatusForbidden, p.signIn(s, "/", nil))
		p.spoil = func(claims map[string]any) { delete(claims, "sub") }
		refused("no subject", http.StatusBadGateway, p.signIn(s, "/", nil))
		s.setting("bob", "enabled", false)
		p.user = "bob"
		refused("a disabled user", http.StatusForbidden, p.signIn(s, "/", nil))
	})
}

// A user is who they are at the provider: the subject that first signed in
// as them. Another subject with the same name does not take the user, and a
// name changed at the provider does not lose them.
func TestOIDCIdentity(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != "alice, administrator" {
			t.Fatalf("the first sign-in of alice: status %d, signed in as %q", a.status, s.signedInAs())
		}
		_ = s.post("/logout", nil)

		p.spoil = func(claims map[string]any) { claims["sub"] = "somebody else" }
		a := p.signIn(s, "/", nil)
		if a.status != http.StatusForbidden || s.signedInAs() != "" {
			t.Errorf("another subject named alice: status %d, signed in as %q", a.status, s.signedInAs())
		}

		p.user, p.spoil = "bob", func(claims map[string]any) { claims["sub"] = "subject of alice" }
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != "alice, administrator" {
			t.Errorf("alice under another name: status %d, signed in as %q", a.status, s.signedInAs())
		}
	})
}

// With a group of administrators, the provider decides who administers:
// whoever it puts in the group is an administrator from their next sign-in,
// and whoever it leaves out is not.
func TestOIDCAdministratorsGroup(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		s.system(func(system *store.System) { system.OIDC.AdminGroup = "readers-admin" })
		p.user = "bob"
		for _, c := range []struct {
			groups any
			want   string
		}{
			{[]string{"staff", "readers-admin"}, "bob, administrator"},
			{nil, "bob"},
			{"readers-admin", "bob, administrator"},
			{[]string{"staff"}, "bob"},
		} {
			p.spoil = func(claims map[string]any) {
				if c.groups != nil {
					claims["groups"] = c.groups
				}
			}
			if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != c.want {
				t.Errorf("bob in %v: status %d, signed in as %q, want %q", c.groups, a.status, s.signedInAs(), c.want)
			}
		}

		// Without the group, administration stays what it is here.
		s.system(func(system *store.System) { system.OIDC.AdminGroup = "" })
		s.setting("bob", "is_admin", true)
		p.spoil = nil
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != "bob, administrator" {
			t.Errorf("bob without a group of administrators: status %d, signed in as %q", a.status, s.signedInAs())
		}
	})
}

// Where the claim groups comes from decides whether a member of the group of
// administrators stays one: the provider may release it for a scope only, or
// at the userinfo endpoint only, or not at all.
func TestOIDCGroupsClaim(t *testing.T) {
	for _, c := range []struct {
		name string
		// provider sets the provider up for the case; scope is what the
		// client has to ask for.
		provider func(p *provider)
		scope    string
		want     string
	}{
		{"the scope is listed and the claim is released for it", func(p *provider) {
			p.scopes, p.groupsAt, p.scoped = []string{"openid", "profile", "groups"}, "id_token", true
		}, "openid profile groups", "bob, administrator"},
		{"the scope is not listed, so it is not asked for", func(p *provider) {
			p.scopes, p.groupsAt, p.scoped = []string{"openid", "profile"}, "id_token", true
		}, "openid profile", "bob"},
		{"the discovery document lists no scopes", func(p *provider) {
			p.groupsAt, p.scoped = "id_token", true
		}, "openid profile", "bob"},
		{"the claim is in the ID token without the scope", func(p *provider) {
			p.scopes, p.groupsAt = []string{"openid", "profile"}, "id_token"
		}, "openid profile", "bob, administrator"},
		{"the claim is at the userinfo endpoint only", func(p *provider) {
			p.scopes, p.groupsAt, p.userinfo = []string{"openid", "profile"}, "userinfo", true
		}, "openid profile", "bob, administrator"},
		{"the claim is at the userinfo endpoint for the scope", func(p *provider) {
			p.scopes, p.groupsAt, p.scoped, p.userinfo = []string{"openid", "profile", "groups"}, "userinfo", true, true
		}, "openid profile groups", "bob, administrator"},
		{"the provider has no userinfo endpoint", func(p *provider) {
			p.scopes, p.groupsAt = []string{"openid", "profile"}, "userinfo"
		}, "openid profile", "bob"},
	} {
		t.Run(c.name, func(t *testing.T) {
			withProvider(t, func(t *testing.T, s *site, p *provider) {
				s.system(func(system *store.System) { system.OIDC.AdminGroup = "readers-admin" })
				p.user, p.groups, p.scope = "bob", []string{"staff", "readers-admin"}, c.scope
				c.provider(p)
				if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != c.want {
					t.Errorf("status %d, signed in as %q, want %q", a.status, s.signedInAs(), c.want)
				}
			})
		})
	}
}

// Without the administrators' group the scope is not asked for, whatever the
// provider lists, and the userinfo endpoint is not called.
func TestOIDCGroupsNotAskedWithoutGroup(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		p.scopes, p.userinfo = []string{"openid", "profile", "groups"}, true
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Errorf("the sign-in: status %d\n%s", a.status, a.body)
		}
	})
}

// A user whose provider gives the claim nowhere is taken for out of the group,
// and the log says which claim was missing.
func TestOIDCGroupsClaimMissingIsLogged(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		var logs bytes.Buffer
		s.h.log = slog.New(slog.NewTextHandler(&logs, nil))
		s.system(func(system *store.System) { system.OIDC.AdminGroup = "readers-admin" })
		p.user = "bob"
		s.setting("bob", "is_admin", true)
		p.userinfo = true
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != "bob" {
			t.Errorf("a provider that releases no groups: status %d, signed in as %q", a.status, s.signedInAs())
		}
		if log := logs.String(); !strings.Contains(log, "claim=groups") || !strings.Contains(log, "level=WARN") {
			t.Errorf("the log of a missing claim:\n%s", log)
		}

		// An empty list is an answer, not a missing claim.
		logs.Reset()
		p.groups, p.groupsAt = []string{}, "id_token"
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() != "bob" {
			t.Errorf("a user in no group: status %d, signed in as %q", a.status, s.signedInAs())
		}
		if strings.Contains(logs.String(), "claim=groups") {
			t.Errorf("a user in no group is logged as a missing claim:\n%s", logs.String())
		}
	})
}

// A userinfo endpoint that fails does not take the role away: the sign-in
// fails.
func TestOIDCGroupsUserInfoFails(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		s.system(func(system *store.System) { system.OIDC.AdminGroup = "readers-admin" })
		p.user = "bob"
		s.setting("bob", "is_admin", true)
		p.userinfo = true
		p.groups, p.groupsAt = []string{"readers-admin"}, "userinfo"
		p.spoilInfo = func(claims map[string]any) { claims["sub"] = "somebody else" }
		if a := p.signIn(s, "/", nil); a.status != http.StatusBadGateway || s.signedInAs() != "" {
			t.Errorf("userinfo of another subject: status %d, signed in as %q", a.status, s.signedInAs())
		}
		if bob := s.user("bob"); !readPreferences(bob).IsAdmin {
			t.Error("bob lost the role on a failed sign-in")
		}
	})
}

// A name nobody has gets a user where the installation makes users for
// names somebody vouches for.
func TestOIDCCreatesUsers(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		s.system(func(system *store.System) { system.HTTPAuthAutoRegister = true })
		p.user = "carol"
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("the first sign-in of carol: status %d\n%s", a.status, a.body)
		}
		if who := s.signedInAs(); who != "carol" {
			t.Errorf("signed in as %q, want carol", who)
		}
		carol, err := s.db.UserByName(t.Context(), "carol")
		if err != nil || readPreferences(carol).PasswordHash != "" {
			t.Errorf("carol after the sign-in = %+v, err %v; want a user without a password", carol, err)
		}
	})
}

// Without the secret, a provider or the login by password nobody signs in
// through a provider.
func TestOIDCOff(t *testing.T) {
	p := newProvider(t)
	for name, o := range map[string]Options{
		"no secret":   {BaseURL: "https://reader.example"},
		"no provider": {BaseURL: "https://reader.example", OIDCClientSecret: oidcTestSecret},
		"no login":    {BaseURL: "https://reader.example", OIDCClientSecret: oidcTestSecret},
	} {
		t.Run(name, func(t *testing.T) {
			imported(t, o, func(t *testing.T, s *site) {
				s.system(func(system *store.System) {
					if name != "no provider" {
						system.OIDC = store.OIDC{Issuer: p.server.URL, ClientID: oidcTestClient}
					}
					if name == "no login" {
						system.AuthType = store.AuthNone
					}
				})
				for _, target := range []string{"/oidc/login", "/oidc/callback?code=x&state=y"} {
					if a := s.get(target); a.status != http.StatusNotFound {
						t.Errorf("GET %s: status %d, want 404", target, a.status)
					}
				}
				if name != "no login" && strings.Contains(s.shown("/login"), "/oidc/login") {
					t.Error("the login page offers a provider")
				}
			})
		})
	}
}

// A provider that cannot be reached leaves the login by password.
func TestOIDCProviderDown(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		s.system(func(system *store.System) { system.OIDC.Issuer = "http://127.0.0.1:1" })
		a := s.get("/oidc/login")
		if a.status != http.StatusBadGateway || !strings.Contains(a.body, "Signing in through the provider did not work.") {
			t.Errorf("GET /oidc/login with the provider down: status %d\n%s", a.status, a.body)
		}
		s.asAlice()
	})
}

// Sign-ins that find the provider unread wait for one reading of it rather
// than each for its own, one after the other: a provider that is slow to fail
// holds them up once.
func TestOIDCSlowProvider(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		// The provider serves every engine: count the requests of this one.
		p.hold = make(chan struct{})
		p.held.Store(0)
		const visitors = 5
		// The sign-ins ask at once, without the database between them and
		// the provider, so that all of them find the reading under way.
		answers := make(chan error, visitors)
		for range visitors {
			go func() {
				_, err := s.h.oidc.get(t.Context(), p.server.URL)
				answers <- err
			}()
		}
		for p.held.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		close(p.hold)
		for range visitors {
			if err := <-answers; err == nil {
				t.Error("a sign-in found the provider while it fails")
			}
		}
		if held := p.held.Load(); held != 1 {
			t.Errorf("the provider was asked about itself %d times, want once", held)
		}
		p.hold = nil
		p.signIn(s, "/", nil)
		if who := s.signedInAs(); !strings.HasPrefix(who, "alice") {
			t.Errorf("signed in as %q once the provider answers", who)
		}
	})
}

// An administrator whose login has aged confirms it at the provider, and
// sets the provider up on the page of authentication.
func TestOIDCAdministration(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		now := s.clock()
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("the sign-in: status %d", a.status)
		}
		page := s.shown("/admin/authentication")
		for _, want := range []string{`name="oidc_issuer" value="` + p.server.URL + `"`, `name="oidc_client_id" value="` + oidcTestClient + `"`, "https://reader.example/oidc/callback"} {
			if !strings.Contains(page, want) {
				t.Errorf("the page of authentication lacks %s", want)
			}
		}
		if strings.Contains(page, "-oidc-client-secret") {
			t.Error("the page of authentication misses a secret the server has")
		}

		*now = now.Add(21 * time.Minute)
		if a := s.get("/admin/authentication"); a.header.Get("Location") != "/reauth?next=%2Fadmin%2Fauthentication" {
			t.Fatalf("an aged login at administration: status %d, Location %q", a.status, a.header.Get("Location"))
		}
		if page := s.shown("/reauth?next=%2Fadmin%2Fauthentication"); !strings.Contains(page, `href="/oidc/login?next=%2Fadmin%2Fauthentication"`) {
			t.Errorf("the page that asks again does not offer the provider:\n%s", page)
		}
		if a := p.signIn(s, "/admin/authentication", nil); a.header.Get("Location") != "/admin/authentication" {
			t.Fatalf("signing in again: status %d, Location %q", a.status, a.header.Get("Location"))
		}

		form := s.formAt("/admin/authentication", "/admin/authentication")
		for issuer, client := range map[string]string{
			p.server.URL: "", "": oidcTestClient, "provider.example": oidcTestClient, "ftp://provider.example": oidcTestClient,
		} {
			form.Set("oidc_issuer", issuer)
			form.Set("oidc_client_id", client)
			a := s.post("/admin/authentication", form)
			if system, _ := s.db.System(t.Context()); a.status != http.StatusBadRequest || !strings.Contains(a.body, "The provider takes both") || system.OIDC.Issuer != p.server.URL {
				t.Errorf("issuer %q with client %q: status %d, stored %+v", issuer, client, a.status, system.OIDC)
			}
		}
		form.Set("oidc_issuer", " https://id.example.org ")
		form.Set("oidc_client_id", " reader ")
		s.follow("/admin/authentication", form)
		form.Set("oidc_admin_group", " readers ")
		s.follow("/admin/authentication", form)
		if system, _ := s.db.System(t.Context()); system.OIDC != (store.OIDC{Issuer: "https://id.example.org", ClientID: "reader", AdminGroup: "readers"}) {
			t.Errorf("the provider after the form = %+v", system.OIDC)
		}
		form.Set("oidc_issuer", "")
		form.Set("oidc_client_id", "")
		form.Set("oidc_admin_group", "")
		s.follow("/admin/authentication", form)
		if system, _ := s.db.System(t.Context()); system.OIDC != (store.OIDC{}) {
			t.Errorf("the provider after it was taken away = %+v", system.OIDC)
		}
	})
}

// A user who has no password and came through the provider can keep the
// login by password switched on.
func TestOIDCAdministratorWithoutPassword(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		s.setting("alice", "passwordHash", "")
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("the sign-in: status %d", a.status)
		}
		// A first password opens the administration from then on: it takes
		// a login as recent as the administration asks for.
		now := s.clock()
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatalf("the sign-in: status %d", a.status)
		}
		*now = now.Add(21 * time.Minute)
		first := url.Values{"new": {"a first password"}, "again": {"a first password"}}
		a := s.post("/settings/profile/password", first)
		if alice := s.user("alice"); a.header.Get("Location") != "/reauth?next=%2Fsettings%2Fprofile" || readPreferences(alice).PasswordHash != "" {
			t.Errorf("a first password with an aged login: status %d, Location %q, hash %q", a.status, a.header.Get("Location"), readPreferences(alice).PasswordHash)
		}
		if a := p.signIn(s, "/settings/profile", nil); a.status != http.StatusSeeOther {
			t.Fatalf("signing in again: status %d", a.status)
		}

		form := s.formAt("/admin/authentication", "/admin/authentication")
		if a := s.post("/admin/authentication", form); a.status != http.StatusSeeOther {
			t.Errorf("saving the page with a provider and no password: status %d\n%s", a.status, a.body)
		}
		form.Set("oidc_issuer", "")
		form.Set("oidc_client_id", "")
		if a := s.post("/admin/authentication", form); a.status != http.StatusBadRequest || !strings.Contains(a.body, "You have no password") {
			t.Errorf("taking the provider away with no password: status %d", a.status)
		}
		if a := s.post("/settings/profile/password", first); a.status != http.StatusSeeOther || readPreferences(s.user("alice")).PasswordHash == "" {
			t.Errorf("a first password with a fresh login: status %d", a.status)
		}
	})
}

func TestOIDCAuthenticationClockSkew(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		authOffset, issuedOffset int64
		persistent               bool
		wantFresh                bool
	}{
		{"ahead", 5, 5, false, true},
		{"ahead of issuance", 5, 0, true, true},
		{"outside tolerance", 6, 6, false, false},
		{"outside tolerance persistent", 6, 6, true, false},
		{"inconsistent issuance", 0, -6, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withProvider(t, func(t *testing.T, s *site, p *provider) {
				now := s.clock().Unix()
				if tc.persistent {
					s.h.oidcSessionDuration = 7 * 24 * time.Hour
				}
				p.spoil = func(c map[string]any) {
					c["auth_time"] = now + tc.authOffset
					c["iat"] = now + tc.issuedOffset
				}
				if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() == "" {
					t.Fatalf("ordinary sign-in returned %d", a.status)
				}
				session, err := s.db.Session(t.Context(), tokenHash(s.cookies[sessionCookie].Value), now)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantFresh {
					if session.Authenticated != now {
						t.Fatalf("authenticated at %d, want %d", session.Authenticated, now)
					}
					s.shown("/admin/users")
				} else if a := s.get("/admin/users"); session.Authenticated != 0 || !strings.HasPrefix(a.header.Get("Location"), "/reauth?") {
					t.Fatal("invalid authentication time granted recent authentication")
				}
			})
		})
	}
}

func TestOIDCAuthenticationTime(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		now := s.clock()
		s.h.oidcSessionDuration = 7 * 24 * time.Hour
		const admin = "/admin/users"
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatal(a.status)
		}
		first := now.Unix()
		*now = now.Add(24 * time.Hour)
		p.spoil = func(c map[string]any) { c["auth_time"] = first }
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || p.lastCode.maxAge != "" {
			t.Fatal("periodic check should allow SSO")
		}
		if s.signedInAs() == "" {
			t.Fatal("SSO lost reading access")
		}
		if a := s.get(admin); !strings.HasPrefix(a.header.Get("Location"), "/reauth?") {
			t.Fatal("silent SSO granted recent authentication")
		}
		for _, at := range []int64{first, 0, now.Unix() - 6, now.Unix() + 6} {
			p.spoil = func(c map[string]any) {
				if at == 0 {
					delete(c, "auth_time")
				} else {
					c["auth_time"] = at
				}
			}
			if a := p.signIn(s, admin, nil); a.status != http.StatusBadGateway || p.lastCode.maxAge != "0" {
				t.Fatalf("reauth with auth_time %d: status %d, max_age %q", at, a.status, p.lastCode.maxAge)
			}
		}
		p.spoil = func(c map[string]any) { c["auth_time"] = now.Unix() - 5 }
		if a := p.signIn(s, admin, nil); a.status != http.StatusSeeOther || p.lastCode.maxAge != "0" {
			t.Fatal("fresh reauthentication failed")
		}
		s.shown(admin)
		*now = now.Add(24 * time.Hour)
		p.spoil = func(c map[string]any) { delete(c, "auth_time") }
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther || s.signedInAs() == "" {
			t.Fatal("missing auth_time blocked reading")
		}
		if a := s.get(admin); !strings.HasPrefix(a.header.Get("Location"), "/reauth?") {
			t.Fatal("missing auth_time granted recent authentication")
		}
	})
}

func TestOIDCPersistentSessionRequiresProvider(t *testing.T) {
	for _, field := range []string{"issuer", "client", "secret", "disabled"} {
		t.Run(field, func(t *testing.T) {
			withProvider(t, func(t *testing.T, s *site, p *provider) {
				s.h.oidcSessionDuration = 7 * 24 * time.Hour
				if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
					t.Fatal(a.status)
				}
				hash := tokenHash(s.cookies[sessionCookie].Value)
				switch field {
				case "issuer":
					s.system(func(sys *store.System) { sys.OIDC.Issuer = "https://another.example" })
				case "client":
					s.system(func(sys *store.System) { sys.OIDC.ClientID = "another" })
				case "secret":
					s.h.oidcSecret = ""
				case "disabled":
					s.system(func(sys *store.System) { sys.OIDC = store.OIDC{} })
				}
				if s.signedInAs() != "" {
					t.Fatal("old session still accepted")
				}
				if _, err := s.db.Session(t.Context(), hash, s.h.now().Unix()); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("session lookup: %v", err)
				}
			})
		})
	}
}

func TestOIDCRestoringProviderDoesNotRestoreSessions(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		s.h.oidcSessionDuration = 7 * 24 * time.Hour
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatal(a.status)
		}
		original := s.cookies[sessionCookie]
		delete(s.cookies, sessionCookie)
		if a := s.login("alice", "alice-web-password", nil); a.status != http.StatusSeeOther {
			t.Fatal(a.status)
		}
		const path = "/admin/authentication"
		for _, client := range []string{"changed", oidcTestClient} {
			form := s.formAt(path, path)
			form.Set("oidc_client_id", client)
			s.follow(path, form)
		}
		s.cookies[sessionCookie] = original
		if s.signedInAs() != "" {
			t.Fatal("restoring the client revived a revoked session")
		}
	})
}

func TestOIDCLogoutDuringRecheck(t *testing.T) {
	withProvider(t, func(t *testing.T, s *site, p *provider) {
		now := s.clock()
		s.h.oidcSessionDuration = 7 * 24 * time.Hour
		if a := p.signIn(s, "/", nil); a.status != http.StatusSeeOther {
			t.Fatal(a.status)
		}
		token := s.cookies[sessionCookie].Value
		if strings.Contains(token, ".") {
			t.Fatal("provider metadata in cookie")
		}
		hash := tokenHash(token)
		session, err := s.db.Session(t.Context(), hash, now.Unix())
		if err != nil || session.OIDCProvider == "" {
			t.Fatalf("missing stored provider: %v", err)
		}
		*now = now.Add(24 * time.Hour)
		if a := s.post("/logout", nil); a.status != http.StatusSeeOther {
			t.Fatal(a.status)
		}
		if _, err := s.db.Session(t.Context(), hash, now.Unix()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("session after logout: %v", err)
		}
		s.system(func(sys *store.System) { sys.OIDC.ClientID = "changed" })
		if err := s.db.CreateSession(t.Context(), session); err == nil {
			t.Fatal("accepted a session issued under the previous provider")
		}
	})
}
