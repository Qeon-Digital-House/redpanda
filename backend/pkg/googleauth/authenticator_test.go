// Copyright 2026 Redpanda Data, Inc.
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.md
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0

package googleauth

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/redpanda-data/console/backend/pkg/config"
)

const (
	testClientID      = "client-id.apps.googleusercontent.com"
	testPublicSuffix  = "/AuthenticationService/ListAuthenticationMethods"
	testAllowedEmail  = "Alice@Example.com"
	testSessionSecret = "0123456789abcdef0123456789abcdef"
)

var fixedNow = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

func newTestAuthenticator(t *testing.T, mutate ...func(*config.GoogleAuth)) *Authenticator {
	t.Helper()
	cfg := config.GoogleAuth{}
	cfg.SetDefaults()
	cfg.Enabled = true
	cfg.ClientID = testClientID
	cfg.ClientSecret = "secret"
	cfg.RedirectURL = "https://console.example.com/auth/callbacks/google"
	cfg.AllowedEmails = []string{" " + testAllowedEmail + " "}
	cfg.SessionSecret = testSessionSecret
	for _, m := range mutate {
		m(&cfg)
	}
	require.NoError(t, cfg.Validate())

	a := New(cfg, slog.New(slog.DiscardHandler), func(*http.Request) string { return "/" }, testPublicSuffix)
	a.now = func() time.Time { return fixedNow }
	return a
}

func fakeIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(payload) + "." + enc([]byte("sig"))
}

func validClaims(email string) map[string]any {
	return map[string]any{
		"iss":            "https://accounts.google.com",
		"aud":            testClientID,
		"exp":            fixedNow.Add(time.Hour).Unix(),
		"email":          email,
		"email_verified": true,
		"name":           "Alice",
		"picture":        "https://example.com/a.png",
	}
}

func sessionCookie(t *testing.T, a *Authenticator, s Session) *http.Cookie {
	t.Helper()
	v, err := a.signer.sign(purposeSession, s)
	require.NoError(t, err)
	return &http.Cookie{Name: sessionCookieName, Value: v}
}

func TestMiddleware(t *testing.T) {
	a := newTestAuthenticator(t)
	validSession := Session{Email: "alice@example.com", ExpiresAt: fixedNow.Add(time.Hour).Unix()}

	tests := []struct {
		name       string
		path       string
		connect    bool
		cookie     func() *http.Cookie
		wantStatus int
	}{
		{name: "no cookie on REST", path: "/api/topics", wantStatus: http.StatusUnauthorized},
		{name: "no cookie on Connect", path: "/redpanda.api.dataplane.v1.TopicService/ListTopics", connect: true, wantStatus: http.StatusUnauthorized},
		{name: "public procedure", path: "/redpanda.api.console.v1alpha1" + testPublicSuffix, connect: true, wantStatus: http.StatusOK},
		{
			name:       "valid session",
			path:       "/api/topics",
			cookie:     func() *http.Cookie { return sessionCookie(t, a, validSession) },
			wantStatus: http.StatusOK,
		},
		{
			name: "expired session",
			path: "/api/topics",
			cookie: func() *http.Cookie {
				return sessionCookie(t, a, Session{Email: "alice@example.com", ExpiresAt: fixedNow.Add(-time.Second).Unix()})
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "email not on allowlist",
			path: "/api/topics",
			cookie: func() *http.Cookie {
				return sessionCookie(t, a, Session{Email: "mallory@example.com", ExpiresAt: fixedNow.Add(time.Hour).Unix()})
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "tampered session",
			path: "/api/topics",
			cookie: func() *http.Cookie {
				c := sessionCookie(t, a, validSession)
				forged, err := json.Marshal(Session{Email: "alice@example.com", ExpiresAt: fixedNow.Add(1000 * time.Hour).Unix()})
				require.NoError(t, err)
				_, sig, _ := strings.Cut(c.Value, ".")
				c.Value = base64.RawURLEncoding.EncodeToString(forged) + "." + sig
				return c
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "state cookie replayed as session",
			path: "/api/topics",
			cookie: func() *http.Cookie {
				v, err := a.signer.sign(purposeState, validSession)
				require.NoError(t, err)
				return &http.Cookie{Name: sessionCookieName, Value: v}
			},
			wantStatus: http.StatusUnauthorized,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotSession Session
			h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotSession, _ = SessionFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}))

			method := http.MethodGet
			if tc.connect {
				method = http.MethodPost
			}
			req := httptest.NewRequest(method, tc.path, strings.NewReader("{}"))
			if tc.connect {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.cookie != nil {
				req.AddCookie(tc.cookie())
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantStatus == http.StatusUnauthorized && tc.connect {
				assert.Contains(t, rec.Body.String(), `"code":"unauthenticated"`)
			}
			if tc.name == "valid session" {
				assert.Equal(t, "alice@example.com", gotSession.Email)
			}
		})
	}
}

// TestLoginFlow runs login -> Google -> callback against a fake token endpoint.
func TestLoginFlow(t *testing.T) {
	tests := []struct {
		name          string
		claims        map[string]any
		tamperState   bool
		wantLocation  string
		wantSession   bool
		wantErrorCode string
	}{
		{name: "allowed email logs in", claims: validClaims("alice@example.com"), wantLocation: "/", wantSession: true},
		{name: "unknown email is denied", claims: validClaims("mallory@example.com"), wantErrorCode: errCodePermissionDenied},
		{name: "state mismatch is rejected", claims: validClaims("alice@example.com"), tamperState: true, wantErrorCode: errCodeTokenExchange},
		{
			name: "unverified email is rejected",
			claims: func() map[string]any {
				c := validClaims("alice@example.com")
				c["email_verified"] = false
				return c
			}(),
			wantErrorCode: errCodeTokenExchange,
		},
		{
			name: "token for another client is rejected",
			claims: func() map[string]any {
				c := validClaims("alice@example.com")
				c["aud"] = "someone-else"
				return c
			}(),
			wantErrorCode: errCodeTokenExchange,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAuthenticator(t)
			cbRec, gotVerifier, _ := runLoginFlow(t, a, tc.claims, tc.tamperState)

			location := cbRec.Header().Get("Location")
			session := findCookie(cbRec.Result().Cookies(), sessionCookieName)
			if tc.wantSession {
				assert.Equal(t, tc.wantLocation, location)
				require.NotNil(t, session)
				assert.NotEmpty(t, gotVerifier, "PKCE verifier must be sent to the token endpoint")

				var s Session
				require.NoError(t, a.signer.verify(purposeSession, session.Value, &s))
				assert.Equal(t, "alice@example.com", s.Email)
				assert.Equal(t, fixedNow.Add(12*time.Hour).Unix(), s.ExpiresAt)
				return
			}
			assert.Nil(t, session)
			loc, err := url.Parse(location)
			require.NoError(t, err)
			assert.Equal(t, "/login", loc.Path)
			assert.Equal(t, tc.wantErrorCode, loc.Query().Get("error_code"))
		})
	}
}

// runLoginFlow drives login -> Google -> callback against a fake token endpoint
// that returns an ID token with the given claims.
func runLoginFlow(t *testing.T, a *Authenticator, claims map[string]any, tamperState bool) (cbRec *httptest.ResponseRecorder, gotVerifier string, authURL *url.URL) {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		gotVerifier = r.Form.Get("code_verifier")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     fakeIDToken(t, claims),
		})
	}))
	t.Cleanup(tokenSrv.Close)
	a.oauth.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: tokenSrv.URL}

	r := chi.NewRouter()
	a.RegisterRoutes(r)

	loginRec := httptest.NewRecorder()
	r.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, LoginPath, http.NoBody))
	require.Equal(t, http.StatusFound, loginRec.Code)
	authURL, err := url.Parse(loginRec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "S256", authURL.Query().Get("code_challenge_method"))
	state := authURL.Query().Get("state")
	require.NotEmpty(t, state)
	stateCookie := findCookie(loginRec.Result().Cookies(), stateCookieName)
	require.NotNil(t, stateCookie)
	assert.True(t, stateCookie.HttpOnly)
	assert.True(t, stateCookie.Secure)

	if tamperState {
		state = "attacker-state"
	}
	cbReq := httptest.NewRequest(http.MethodGet, CallbackPath+"?code=abc&state="+url.QueryEscape(state), http.NoBody)
	cbReq.AddCookie(stateCookie)
	cbRec = httptest.NewRecorder()
	r.ServeHTTP(cbRec, cbReq)
	require.Equal(t, http.StatusFound, cbRec.Code)
	return cbRec, gotVerifier, authURL
}

func TestDomainAllowlist(t *testing.T) {
	onlyDomain := func(c *config.GoogleAuth) {
		c.AllowedEmails = nil
		c.AllowedDomains = []string{" @TeamRRQ.com "}
	}
	withHD := func(email, hd string) map[string]any {
		c := validClaims(email)
		if hd != "" {
			c["hd"] = hd
		}
		return c
	}

	tests := []struct {
		name        string
		claims      map[string]any
		wantSession bool
	}{
		{name: "workspace account in domain", claims: withHD("bob@teamrrq.com", "teamrrq.com"), wantSession: true},
		{name: "personal account with domain email is denied", claims: withHD("bob@teamrrq.com", ""), wantSession: false},
		{name: "other workspace domain is denied", claims: withHD("eve@other.com", "other.com"), wantSession: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAuthenticator(t, onlyDomain)
			cbRec, _, authURL := runLoginFlow(t, a, tc.claims, false)
			assert.Equal(t, "teamrrq.com", authURL.Query().Get("hd"), "account picker should be limited to the domain")

			session := findCookie(cbRec.Result().Cookies(), sessionCookieName)
			if !tc.wantSession {
				assert.Nil(t, session)
				assert.Contains(t, cbRec.Header().Get("Location"), "error_code="+errCodePermissionDenied)
				return
			}
			require.NotNil(t, session)

			h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
			req := httptest.NewRequest(http.MethodGet, "/api/topics", http.NoBody)
			req.AddCookie(session)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

func TestLogoutClearsSession(t *testing.T) {
	a := newTestAuthenticator(t)
	r := chi.NewRouter()
	a.RegisterRoutes(r)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, LogoutPath, http.NoBody))

	assert.Equal(t, http.StatusNoContent, rec.Code)
	c := findCookie(rec.Result().Cookies(), sessionCookieName)
	require.NotNil(t, c)
	assert.Equal(t, -1, c.MaxAge)
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}
