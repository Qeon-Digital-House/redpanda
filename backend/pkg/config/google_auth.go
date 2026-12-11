// Copyright 2026 Redpanda Data, Inc.
//
// Use of this software is governed by the Business Source License
// included in the file https://github.com/redpanda-data/redpanda/blob/dev/licenses/bsl.md
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0

package config

import (
	"errors"
	"flag"
	"fmt"
	"net/mail"
	"net/url"
	"strings"
	"time"
)

// GoogleAuth configures "Sign in with Google" for the Console UI and API.
// When enabled, every request to the API requires a session that was created
// by logging in with a Google account listed in AllowedEmails or belonging to
// a Google Workspace domain listed in AllowedDomains.
type GoogleAuth struct {
	// Enabled turns Google login on. When false, Console is open to anyone who
	// can reach it (the upstream default).
	Enabled bool `yaml:"enabled"`

	// ClientID is the OAuth 2.0 client ID from the Google Cloud console.
	ClientID string `yaml:"clientId"`

	// ClientSecret is the OAuth 2.0 client secret from the Google Cloud console.
	ClientSecret string `yaml:"clientSecret"`

	// RedirectURL is the absolute URL Google sends the user back to after
	// login. It must point at Console's /auth/callbacks/google route (including
	// any base path of a reverse proxy) and must be registered as an
	// authorised redirect URI on the OAuth client.
	// Example: https://console.example.com/auth/callbacks/google
	RedirectURL string `yaml:"redirectUrl"`

	// AllowedEmails is the list of Google account emails that may use Console.
	// Matching is case-insensitive. Anyone else is rejected after login.
	AllowedEmails []string `yaml:"allowedEmails"`

	// AllowedDomains is the list of Google Workspace domains whose accounts may
	// use Console, e.g. "example.com". It is matched against the hosted domain
	// Google asserts for Workspace accounts, not the email suffix, so a personal
	// Google account registered with an @example.com address is not let in.
	AllowedDomains []string `yaml:"allowedDomains"`

	// SessionSecret signs the session cookie. Use at least 32 random bytes,
	// e.g. the output of `openssl rand -base64 48`. Changing it logs everyone out.
	SessionSecret string `yaml:"sessionSecret"`

	// SessionDuration is how long a login stays valid. Defaults to 12h.
	SessionDuration time.Duration `yaml:"sessionDuration"`

	// CookieSecure sets the Secure attribute on cookies. Leave it on in
	// production (HTTPS). Turn it off only for local testing over plain HTTP
	// on a host other than localhost.
	CookieSecure bool `yaml:"cookieSecure"`
}

// RegisterFlags registers flags for the sensitive Google auth inputs.
func (c *GoogleAuth) RegisterFlags(f *flag.FlagSet) {
	f.StringVar(&c.ClientSecret, "googleauth.client-secret", "", "Google OAuth client secret")
	f.StringVar(&c.SessionSecret, "googleauth.session-secret", "", "Secret used to sign Console session cookies")
}

// SetDefaults for the Google auth config.
func (c *GoogleAuth) SetDefaults() {
	c.SessionDuration = 12 * time.Hour
	c.CookieSecure = true
}

// Validate the Google auth config. It is a no-op when Google login is disabled.
func (c *GoogleAuth) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.ClientID == "" {
		return errors.New("googleAuth.clientId is required")
	}
	if c.ClientSecret == "" {
		return errors.New("googleAuth.clientSecret is required")
	}
	u, err := url.Parse(c.RedirectURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return errors.New("googleAuth.redirectUrl must be an absolute URL, e.g. https://console.example.com/auth/callbacks/google")
	}
	if len(c.SessionSecret) < 32 {
		return errors.New("googleAuth.sessionSecret must be at least 32 characters long")
	}
	if c.SessionDuration <= 0 {
		return errors.New("googleAuth.sessionDuration must be positive")
	}

	allowed := c.NormalizedAllowedEmails()
	domains := c.NormalizedAllowedDomains()
	if len(allowed) == 0 && len(domains) == 0 {
		return errors.New("googleAuth needs at least one entry in allowedEmails or allowedDomains")
	}
	for _, d := range domains {
		if strings.ContainsAny(d, "@/ ") || !strings.Contains(d, ".") {
			return fmt.Errorf("googleAuth.allowedDomains contains an invalid domain %q, use e.g. example.com", d)
		}
	}
	for _, email := range allowed {
		if _, err := mail.ParseAddress(email); err != nil {
			return fmt.Errorf("googleAuth.allowedEmails contains an invalid email %q", email)
		}
	}
	return nil
}

// NormalizedAllowedEmails returns AllowedEmails trimmed, lower-cased and
// without empty entries.
func (c *GoogleAuth) NormalizedAllowedEmails() []string {
	return normalizeList(c.AllowedEmails, "")
}

// NormalizedAllowedDomains returns AllowedDomains trimmed, lower-cased,
// without a leading "@" and without empty entries.
func (c *GoogleAuth) NormalizedAllowedDomains() []string {
	return normalizeList(c.AllowedDomains, "@")
}

func normalizeList(in []string, trimPrefix string) []string {
	out := make([]string, 0, len(in))
	for _, e := range in {
		e = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(e)), trimPrefix)
		if e != "" {
			out = append(out, e)
		}
	}
	return out
}
