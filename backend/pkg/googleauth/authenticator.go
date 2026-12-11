// Copyright 2026 Redpanda Data, Inc.
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.md
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0

// Package googleauth implements "Sign in with Google" with an email allowlist
// for Console. It speaks the same /auth/* routes and error codes the frontend's
// OIDC login page already understands.
package googleauth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/cloudhut/common/rest"
	"github.com/go-chi/chi/v5"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/endpoints"

	apierrors "github.com/redpanda-data/console/backend/pkg/api/connect/errors"
	"github.com/redpanda-data/console/backend/pkg/config"
)

const (
	sessionCookieName = "rp_console_session"
	stateCookieName   = "rp_console_oauth_state"
	stateTTL          = 10 * time.Minute

	purposeSession = "session"
	purposeState   = "state"

	// LoginPath starts the login flow. The frontend's OIDC button links here.
	LoginPath = "/auth/login/oidc"
	// CallbackPath is where Google redirects back to; it must match config.GoogleAuth.RedirectURL.
	CallbackPath = "/auth/callbacks/google"
	// LogoutPath clears the session. The frontend's logout menu item calls it.
	LogoutPath = "/auth/logout"
)

// Login error codes shown by the frontend login page (see components/misc/login.tsx).
const (
	errCodeTokenExchange    = "token_exchange_failed"
	errCodePermissionDenied = "permission_denied"
	errCodeInternal         = "console_internal"
)

// BasePathFunc returns the URL prefix Console is served under for a request,
// always starting and ending with "/".
type BasePathFunc func(r *http.Request) string

// Authenticator holds the Google login routes and the middleware that
// requires a valid session.
type Authenticator struct {
	logger          *slog.Logger
	oauth           *oauth2.Config
	signer          signer
	allowedEmails   map[string]struct{}
	allowedDomains  map[string]struct{}
	sessionDuration time.Duration
	cookieSecure    bool
	basePath        BasePathFunc
	publicPaths     []string
	authParams      []oauth2.AuthCodeOption
	now             func() time.Time
}

// New creates an Authenticator. publicProcedures are path suffixes (such as
// Connect procedure names) the middleware lets through without a session.
func New(cfg config.GoogleAuth, logger *slog.Logger, basePath BasePathFunc, publicProcedures ...string) *Authenticator {
	allowed := make(map[string]struct{})
	for _, e := range cfg.NormalizedAllowedEmails() {
		allowed[e] = struct{}{}
	}
	domains := make(map[string]struct{})
	for _, d := range cfg.NormalizedAllowedDomains() {
		domains[d] = struct{}{}
	}
	authParams := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "select_account")}
	if len(domains) == 1 && len(allowed) == 0 {
		// Only a hint for Google's account picker; the hd claim is still enforced.
		authParams = append(authParams, oauth2.SetAuthURLParam("hd", cfg.NormalizedAllowedDomains()[0]))
	}
	return &Authenticator{
		logger: logger,
		oauth: &oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     endpoints.Google,
			RedirectURL:  cfg.RedirectURL,
			Scopes:       []string{"openid", "email", "profile"},
		},
		signer:          signer{key: []byte(cfg.SessionSecret)},
		allowedEmails:   allowed,
		allowedDomains:  domains,
		authParams:      authParams,
		sessionDuration: cfg.SessionDuration,
		cookieSecure:    cfg.CookieSecure,
		basePath:        basePath,
		publicPaths:     publicProcedures,
		now:             time.Now,
	}
}

// RegisterRoutes mounts the login, callback and logout routes.
func (a *Authenticator) RegisterRoutes(r chi.Router) {
	r.Get(LoginPath, a.handleLogin)
	r.Get(CallbackPath, a.handleCallback)
	r.Get(LogoutPath, a.handleLogout)
	r.Post(LogoutPath, a.handleLogout)
}

// Middleware rejects requests without a valid session for an allowed email.
// Connect/gRPC requests get a Connect Unauthenticated error, everything else
// a JSON 401 in the legacy REST format.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	errWriter := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, p := range a.publicPaths {
			if strings.HasSuffix(r.URL.Path, p) {
				next.ServeHTTP(w, r)
				return
			}
		}

		session, err := a.sessionFromRequest(r)
		if err == nil {
			next.ServeHTTP(w, r.WithContext(withSession(r.Context(), session)))
			return
		}

		if errWriter.IsSupported(r) {
			connectErr := apierrors.NewConnectError(
				connect.CodeUnauthenticated,
				errors.New("not logged in"),
				apierrors.NewErrorInfo("REASON_UNAUTHENTICATED"),
			)
			_ = errWriter.Write(w, r, connectErr)
			return
		}
		rest.SendRESTError(w, r, a.logger, &rest.Error{
			Err:      err,
			Status:   http.StatusUnauthorized,
			Message:  "not logged in",
			IsSilent: true,
		})
	})
}

func (a *Authenticator) sessionFromRequest(r *http.Request) (Session, error) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return Session{}, err
	}
	var s Session
	if err := a.signer.verify(purposeSession, c.Value, &s); err != nil {
		return Session{}, err
	}
	if a.now().Unix() >= s.ExpiresAt {
		return Session{}, errors.New("session expired")
	}
	// Re-checked on every request so removing an email from the config
	// revokes existing sessions on the next restart.
	if !a.isAllowed(s.Email, s.Domain) {
		return Session{}, errors.New("email no longer allowed")
	}
	return s, nil
}

func (a *Authenticator) isAllowed(email, hostedDomain string) bool {
	if _, ok := a.allowedEmails[strings.ToLower(email)]; ok {
		return true
	}
	if hostedDomain == "" {
		return false
	}
	_, ok := a.allowedDomains[strings.ToLower(hostedDomain)]
	return ok
}

func (a *Authenticator) handleLogin(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken()
	if err != nil {
		a.logger.Error("failed to generate oauth state", slog.Any("error", err))
		a.redirectToLogin(w, r, errCodeInternal, "")
		return
	}
	verifier := oauth2.GenerateVerifier()

	cookieValue, err := a.signer.sign(purposeState, loginState{
		State:     state,
		Verifier:  verifier,
		ExpiresAt: a.now().Add(stateTTL).Unix(),
	})
	if err != nil {
		a.logger.Error("failed to sign oauth state", slog.Any("error", err))
		a.redirectToLogin(w, r, errCodeInternal, "")
		return
	}
	a.setCookie(w, stateCookieName, cookieValue, stateTTL)

	authURL := a.oauth.AuthCodeURL(state, append(a.authParams, oauth2.S256ChallengeOption(verifier))...)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (a *Authenticator) handleCallback(w http.ResponseWriter, r *http.Request) {
	a.clearCookie(w, stateCookieName)

	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		a.logger.Warn("google login returned an error", slog.String("error", e), slog.String("error_description", q.Get("error_description")))
		a.redirectToLogin(w, r, errCodeTokenExchange, "")
		return
	}

	st, err := a.verifyState(r, q.Get("state"))
	if err != nil {
		a.logger.Warn("rejected google login callback", slog.Any("error", err))
		a.redirectToLogin(w, r, errCodeTokenExchange, "")
		return
	}

	token, err := a.oauth.Exchange(r.Context(), q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		a.logger.Warn("failed to exchange google authorization code", slog.Any("error", err))
		a.redirectToLogin(w, r, errCodeTokenExchange, "")
		return
	}

	rawIDToken, _ := token.Extra("id_token").(string)
	claims, err := parseIDToken(rawIDToken, a.oauth.ClientID, a.now())
	if err != nil {
		a.logger.Warn("invalid google id token", slog.Any("error", err))
		a.redirectToLogin(w, r, errCodeTokenExchange, "")
		return
	}

	if !a.isAllowed(claims.Email, claims.HostedDomain) {
		a.logger.Info("google login denied, email not in allowlist", slog.String("email", claims.Email), slog.String("hosted_domain", claims.HostedDomain))
		a.redirectToLogin(w, r, errCodePermissionDenied, claims.Email)
		return
	}

	sessionValue, err := a.signer.sign(purposeSession, Session{
		Email:     strings.ToLower(claims.Email),
		Domain:    strings.ToLower(claims.HostedDomain),
		Name:      claims.Name,
		Picture:   claims.Picture,
		ExpiresAt: a.now().Add(a.sessionDuration).Unix(),
	})
	if err != nil {
		a.logger.Error("failed to sign session", slog.Any("error", err))
		a.redirectToLogin(w, r, errCodeInternal, "")
		return
	}
	a.setCookie(w, sessionCookieName, sessionValue, a.sessionDuration)
	a.logger.Info("google login succeeded", slog.String("email", claims.Email))
	http.Redirect(w, r, a.basePath(r), http.StatusFound)
}

func (a *Authenticator) handleLogout(w http.ResponseWriter, _ *http.Request) {
	a.clearCookie(w, sessionCookieName)
	w.WriteHeader(http.StatusNoContent)
}

func (a *Authenticator) verifyState(r *http.Request, gotState string) (loginState, error) {
	c, err := r.Cookie(stateCookieName)
	if err != nil {
		return loginState{}, errors.New("missing state cookie")
	}
	var st loginState
	if err := a.signer.verify(purposeState, c.Value, &st); err != nil {
		return loginState{}, err
	}
	if a.now().Unix() >= st.ExpiresAt {
		return loginState{}, errors.New("login took too long")
	}
	if gotState == "" || subtle.ConstantTimeCompare([]byte(gotState), []byte(st.State)) != 1 {
		return loginState{}, errors.New("state mismatch")
	}
	return st, nil
}

func (a *Authenticator) redirectToLogin(w http.ResponseWriter, r *http.Request, errCode, subject string) {
	v := url.Values{}
	v.Set("error_code", errCode)
	if subject != "" {
		v.Set("oidc_subject", subject)
	}
	http.Redirect(w, r, a.basePath(r)+"login?"+v.Encode(), http.StatusFound)
}

func (a *Authenticator) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   a.cookieSecure,
		// Lax, not Strict: the cookie must survive the top-level redirect back from Google.
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *Authenticator) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.cookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

type idTokenClaims struct {
	Issuer        string          `json:"iss"`
	Audience      json.RawMessage `json:"aud"`
	ExpiresAt     int64           `json:"exp"`
	Email         string          `json:"email"`
	EmailVerified any             `json:"email_verified"`
	Name          string          `json:"name"`
	Picture       string          `json:"picture"`
	HostedDomain  string          `json:"hd"`
}

// parseIDToken reads the claims of an ID token received directly from
// Google's token endpoint. The signature is not checked: OpenID Connect Core
// 3.1.3.7 allows relying on the TLS connection to the token endpoint instead.
// Never use this for tokens that arrive any other way.
func parseIDToken(raw, clientID string, now time.Time) (idTokenClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return idTokenClaims{}, errors.New("id token is missing or malformed")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return idTokenClaims{}, fmt.Errorf("failed to decode id token payload: %w", err)
	}
	var c idTokenClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return idTokenClaims{}, fmt.Errorf("failed to parse id token payload: %w", err)
	}

	if c.Issuer != "https://accounts.google.com" && c.Issuer != "accounts.google.com" {
		return idTokenClaims{}, fmt.Errorf("unexpected issuer %q", c.Issuer)
	}
	if !audienceContains(c.Audience, clientID) {
		return idTokenClaims{}, errors.New("id token was issued for a different client")
	}
	if now.Unix() >= c.ExpiresAt {
		return idTokenClaims{}, errors.New("id token expired")
	}
	if c.Email == "" {
		return idTokenClaims{}, errors.New("id token has no email; is the email scope granted?")
	}
	if v, ok := c.EmailVerified.(bool); !ok || !v {
		if s, isStr := c.EmailVerified.(string); !isStr || s != "true" {
			return idTokenClaims{}, errors.New("google account email is not verified")
		}
	}
	return c, nil
}

func audienceContains(raw json.RawMessage, clientID string) bool {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == clientID
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return slices.Contains(many, clientID)
	}
	return false
}
