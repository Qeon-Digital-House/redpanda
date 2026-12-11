// Copyright 2026 Redpanda Data, Inc.
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.md
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGoogleAuthValidate(t *testing.T) {
	valid := func() GoogleAuth {
		c := GoogleAuth{}
		c.SetDefaults()
		c.Enabled = true
		c.ClientID = "id"
		c.ClientSecret = "secret"
		c.RedirectURL = "http://localhost:8082/auth/callbacks/google"
		c.SessionSecret = "0123456789abcdef0123456789abcdef"
		c.AllowedDomains = []string{"example.com"}
		return c
	}

	tests := []struct {
		name    string
		mutate  func(*GoogleAuth)
		wantErr string
	}{
		{name: "disabled needs nothing", mutate: func(c *GoogleAuth) { *c = GoogleAuth{} }},
		{name: "domain only"},
		{name: "email only", mutate: func(c *GoogleAuth) { c.AllowedDomains = nil; c.AllowedEmails = []string{"a@example.com"} }},
		{name: "domain with leading @ is accepted", mutate: func(c *GoogleAuth) { c.AllowedDomains = []string{"@example.com"} }},
		{name: "no emails and no domains", mutate: func(c *GoogleAuth) { c.AllowedDomains = []string{" "} }, wantErr: "allowedEmails or allowedDomains"},
		{name: "email given as domain", mutate: func(c *GoogleAuth) { c.AllowedDomains = []string{"a@example.com"} }, wantErr: "invalid domain"},
		{name: "short session secret", mutate: func(c *GoogleAuth) { c.SessionSecret = "short" }, wantErr: "sessionSecret"},
		{name: "relative redirect url", mutate: func(c *GoogleAuth) { c.RedirectURL = "/auth/callbacks/google" }, wantErr: "redirectUrl"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := valid()
			if tc.mutate != nil {
				tc.mutate(&c)
			}
			err := c.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
