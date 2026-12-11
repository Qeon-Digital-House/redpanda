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
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// Session is the identity of a logged-in user, stored in a signed cookie.
type Session struct {
	Email     string `json:"email"`
	Domain    string `json:"hd,omitempty"`
	Name      string `json:"name,omitempty"`
	Picture   string `json:"picture,omitempty"`
	ExpiresAt int64  `json:"exp"`
}

// loginState is kept in a short-lived cookie between the redirect to Google and the callback.
type loginState struct {
	State     string `json:"state"`
	Verifier  string `json:"verifier"`
	ExpiresAt int64  `json:"exp"`
}

var errInvalidToken = errors.New("invalid signed token")

type sessionCtxKey struct{}

// SessionFromContext returns the session the auth middleware attached to the request context.
func SessionFromContext(ctx context.Context) (Session, bool) {
	s, ok := ctx.Value(sessionCtxKey{}).(Session)
	return s, ok
}

func withSession(ctx context.Context, s Session) context.Context {
	return context.WithValue(ctx, sessionCtxKey{}, s)
}

// signer produces and verifies HMAC-signed tokens. The purpose is part of the
// MAC so a state cookie can never be replayed as a session cookie.
type signer struct {
	key []byte
}

func (s signer) sign(purpose string, v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(payload)
	return enc + "." + base64.RawURLEncoding.EncodeToString(s.mac(purpose, enc)), nil
}

func (s signer) verify(purpose, token string, v any) error {
	enc, sig, ok := strings.Cut(token, ".")
	if !ok {
		return errInvalidToken
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(gotMAC, s.mac(purpose, enc)) {
		return errInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return errInvalidToken
	}
	if err := json.Unmarshal(payload, v); err != nil {
		return errInvalidToken
	}
	return nil
}

func (s signer) mac(purpose, enc string) []byte {
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write([]byte(enc))
	return h.Sum(nil)
}
