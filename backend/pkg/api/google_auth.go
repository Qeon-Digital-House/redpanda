// Copyright 2026 Redpanda Data, Inc.
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.md
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0

package api

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	apierrors "github.com/redpanda-data/console/backend/pkg/api/connect/errors"
	"github.com/redpanda-data/console/backend/pkg/googleauth"
	loggerpkg "github.com/redpanda-data/console/backend/pkg/logger"
	v1alpha1 "github.com/redpanda-data/console/backend/pkg/protogen/redpanda/api/console/v1alpha1"
	"github.com/redpanda-data/console/backend/pkg/protogen/redpanda/api/console/v1alpha1/consolev1alpha1connect"
)

func (api *API) newGoogleAuthenticator() *googleauth.Authenticator {
	return googleauth.New(
		api.Cfg.GoogleAuth,
		loggerpkg.Named(api.Logger, "google_auth"),
		requestBasePath,
		// The login page calls this before anyone is logged in.
		consolev1alpha1connect.AuthenticationServiceListAuthenticationMethodsProcedure,
	)
}

func (api *API) authenticationHandler() consolev1alpha1connect.AuthenticationServiceHandler {
	if api.Cfg.GoogleAuth.Enabled {
		return &googleAuthenticationHandler{}
	}
	return &AuthenticationDefaultHandler{}
}

func requestBasePath(r *http.Request) string {
	if prefix, ok := r.Context().Value(BasePathCtxKey).(string); ok && prefix != "" {
		return prefix
	}
	return "/"
}

// googleAuthenticationHandler reports Google login to the frontend and returns
// the logged-in user. Every allowed user gets all permissions.
type googleAuthenticationHandler struct {
	AuthenticationDefaultHandler
}

// ListAuthenticationMethods makes the login page show the "Log in with OIDC" button.
func (*googleAuthenticationHandler) ListAuthenticationMethods(context.Context, *connect.Request[v1alpha1.ListAuthenticationMethodsRequest]) (*connect.Response[v1alpha1.ListAuthenticationMethodsResponse], error) {
	return connect.NewResponse(&v1alpha1.ListAuthenticationMethodsResponse{
		Methods: []v1alpha1.AuthenticationMethod{v1alpha1.AuthenticationMethod_AUTHENTICATION_METHOD_OIDC},
	}), nil
}

// GetIdentity returns the Google user attached to the request by the auth middleware.
func (*googleAuthenticationHandler) GetIdentity(ctx context.Context, _ *connect.Request[v1alpha1.GetIdentityRequest]) (*connect.Response[v1alpha1.GetIdentityResponse], error) {
	session, ok := googleauth.SessionFromContext(ctx)
	if !ok {
		return nil, apierrors.NewConnectError(connect.CodeUnauthenticated, errors.New("not logged in"), apierrors.NewErrorInfo("REASON_UNAUTHENTICATED"))
	}
	displayName := session.Name
	if displayName == "" {
		displayName = session.Email
	}
	return connect.NewResponse(&v1alpha1.GetIdentityResponse{
		DisplayName:          displayName,
		AuthenticationMethod: v1alpha1.AuthenticationMethod_AUTHENTICATION_METHOD_OIDC,
		AvatarUrl:            session.Picture,
		Permissions: &v1alpha1.GetIdentityResponse_Permissions{
			KafkaClusterOperations: GetAllKafkaACLOperations(),
			SchemaRegistry:         GetAllSchemaRegistryCapabilities(),
			Redpanda:               GetAllRedpandaCapabilities(),
		},
	}), nil
}
