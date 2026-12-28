package logout

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/test"
	"github.com/argoproj/argo-cd/v3/util/session"
	"github.com/argoproj/argo-cd/v3/util/settings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var (
	validJWTPattern                      = regexp.MustCompile(`[a-zA-Z0-9-_]+\.[a-zA-Z0-9-_]+\.[a-zA-Z0-9-_]+`)
	baseURL                              = "http://localhost:4000"
	rootPath                             = "argocd"
	baseHRef                             = "argocd"
	baseLogoutURL                        = "http://localhost:4000/logout"
	baseLogoutURLwithToken               = "http://localhost:4000/logout?id_token_hint={{token}}"
	baseLogoutURLwithRedirectURL         = "http://localhost:4000/logout?post_logout_redirect_uri={{logoutRedirectURL}}"
	baseLogoutURLwithTokenAndRedirectURL = "http://localhost:4000/logout?id_token_hint={{token}}&post_logout_redirect_uri={{logoutRedirectURL}}"
	invalidToken                         = "sample-token"
	dexToken                             = "eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiIsImtpZCI6Ijc5YTFlNTgzOWM2ZTRjMTZlOTIwYzM1YTU0MmMwNmZhIn0.eyJzdWIiOiIwMHVqNnM1NDVyNU5peVNLcjVkNSIsIm5hbWUiOiJqZCByIiwiZW1haWwiOiJqYWlkZWVwMTdydWx6QGdtYWlsLmNvbSIsInZlciI6MSwiaXNzIjoiaHR0cHM6Ly9kZXYtNTY5NTA5OC5va3RhLmNvbSIsImF1ZCI6IjBvYWowM2FmSEtqN3laWXJwNWQ1IiwiaWF0IjoxNjA1NTcyMzU5LCJleHAiOjE2MDU1NzU5NTksImFtciI6WyJwd2QiXSwiaWRwIjoiMDBvaWdoZmZ2SlFMNjNaOGg1ZDUiLCJwcmVmZXJyZWRfdXNlcm5hbWUiOiJqYWlkZWVwMTdydWx6QGdtYWlsLmNvbSIsImF1dGhfdGltZSI6MTYwNTU3MjM1NywiYXRfaGFzaCI6ImplUTBGaXZqT2c0YjZNSldEMjE5bGcifQ.Xt_5G-4dNZef1egOYmvruszudlAvUXVQzqrI4YwkWJeZ0zZDk4lyhPUVuxVGjB3pCCUCUMloTL6xC7IVFNj53Eb7WNH_hxsFqemJ80HZYbUpo2G9fMjkPmFTaeFVMC4p3qxIaBAT9_uJbTRSyRGYLV-95KDpU-GNDFXlbFq-2bVvhppiYmKszyHbREZkB87Pi7K3Bk0NxAlDOJ7O5lhwjpwuOJ1WGCJptUetePm5MnpVT2ZCyjvntlzwHlIhMSKNlFZuFS_JMca5Ww0fQSBUlarQU9MMyZKBw-QuD5sJw3xjwQpxOG-T9mJz7F8VA5znLi_LJNutHVgcpt3T_TW_0NbgqsHe8Lw"
	oidcToken                            = "eyJraWQiOiJYQi1MM3ZFdHhYWXJLcmRSQnVEV0NwdnZsSnk3SEJVb2d5N253M1U1Z1ZZIiwiYWxnIjoiUlMyNTYifQ.eyJzdWIiOiIwMHVqNnM1NDVyNU5peVNLcjVkNSIsIm5hbWUiOiJqZCByIiwiZW1haWwiOiJqYWlkZWVwMTdydWx6QGdtYWlsLmNvbSIsInZlciI6MSwiaXNzIjoiaHR0cHM6Ly9kZXYtNTY5NTA5OC5va3RhLmNvbSIsImF1ZCI6IjBvYWowM2FmSEtqN3laWXJwNWQ1IiwiaWF0IjoxNjA1NTcyMzU5LCJleHAiOjE2MDU1NzU5NTksImp0aSI6IklELl9ORDJxVG5iREFtc3hIZUt2U2ZHeVBqTXRicXFEQXdkdlRQTDZCTnpfR3ciLCJhbXIiOlsicHdkIl0sImlkcCI6IjAwb2lnaGZmdkpRTDYzWjhoNWQ1IiwicHJlZmVycmVkX3VzZXJuYW1lIjoiamFpZGVlcDE3cnVsekBnbWFpbC5jb20iLCJhdXRoX3RpbWUiOjE2MDU1NzIzNTcsImF0X2hhc2giOiJqZVEwRml2ak9nNGI2TUpXRDIxOWxnIn0.GHkqwXgW-lrAhJdypW7SVjW0YdNLFQiRL8iwgT6DHJxP9Nb0OtkH2NKcBYAA5N6bTPLRQUHgYwWcgm5zSXmvqa7ciIgPF3tiQI8UmJA9VFRRDR-x9ExX15nskCbXfiQ67MriLslUrQUyzSCfUrSjXKwnDxbKGQncrtmRsh5asfCzJFb9excn311W9HKbT3KA0Ot7eOMnVS6V7SGfXxnKs6szcXIEMa_FhB4zDAVLr-dnxvSG_uuWcHrAkLTUVhHbdQQXF7hXIEfyr5lkMJN-drjdz-bn40GaYulEmUvO1bjcL9toCVQ3Ismypyr0b8phj4w3uRsLDZQxTxK7jAXlyQ"
	nonOidcToken                         = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpYXQiOjE2MDU1NzQyMTIsImlzcyI6ImFyZ29jZCIsIm5iZiI6MTYwNTU3NDIxMiwic3ViIjoiYWRtaW4ifQ.zDJ4piwWnwsHON-oPusHMXWINlnrRDTQykYogT7afeE"
	expectedNonOIDCLogoutURL             = "http://localhost:4000"
	expectedDexLogoutURL                 = "http://localhost:4000"
	expectedNonOIDCLogoutURLOnSecondHost = "http://argocd.my-corp.tld"
	expectedOIDCLogoutURL                = "https://dev-5695098.okta.com/oauth2/v1/logout?id_token_hint=" + oidcToken + "&post_logout_redirect_uri=" + baseURL
	expectedOIDCLogoutURLWithRootPath    = "https://dev-5695098.okta.com/oauth2/v1/logout?id_token_hint=" + oidcToken + "&post_logout_redirect_uri=" + baseURL + "/" + rootPath
)

func TestConstructLogoutURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		logoutURL         string
		token             string
		logoutRedirectURL string
		expectedLogoutURL string
	}{
		{
			name:              "Case: No additional parameters passed to logout URL",
			logoutURL:         baseLogoutURL,
			token:             oidcToken,
			logoutRedirectURL: baseURL,
			expectedLogoutURL: baseLogoutURL,
		},
		{
			name:              "Case: ID token passed to logout URL",
			logoutURL:         baseLogoutURLwithToken,
			token:             oidcToken,
			logoutRedirectURL: baseURL,
			expectedLogoutURL: "http://localhost:4000/logout?id_token_hint=" + oidcToken,
		},
		{
			name:              "Case: Redirect required",
			logoutURL:         baseLogoutURLwithRedirectURL,
			token:             oidcToken,
			logoutRedirectURL: baseURL,
			expectedLogoutURL: "http://localhost:4000/logout?post_logout_redirect_uri=" + baseURL,
		},
		{
			name:              "Case: ID token and redirect URL passed to logout URL",
			logoutURL:         baseLogoutURLwithTokenAndRedirectURL,
			token:             oidcToken,
			logoutRedirectURL: baseURL,
			expectedLogoutURL: "http://localhost:4000/logout?id_token_hint=" + oidcToken + "&post_logout_redirect_uri=" + baseURL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			constructedLogoutURL := constructLogoutURL(tt.logoutURL, tt.token, tt.logoutRedirectURL)
			require.Equal(t, tt.expectedLogoutURL, constructedLogoutURL)
		})
	}
}

func TestHandlerConstructLogoutURL(t *testing.T) {
	t.Parallel()
	kubeClientWithDexConfig := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"dex.config": "connectors: \n" +
					"- type: dev \n" +
					"name: Dev \n" +
					"config: \n" +
					"issuer: https://dev-5695098.okta.com \n" +
					"clientID: aabbccddeeff00112233 \n" +
					"clientSecret: aabbccddeeff00112233",
				"url": "http://localhost:4000",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)
	kubeClientWithOIDCConfig := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"oidc.config": "name: Okta \n" +
					"issuer: https://dev-5695098.okta.com \n" +
					"requestedScopes: [\"openid\", \"profile\", \"email\", \"groups\"] \n" +
					"requestedIDTokenClaims: {\"groups\": {\"essential\": true}} \n" +
					"logoutURL: https://dev-5695098.okta.com/oauth2/v1/logout?id_token_hint={{token}}&post_logout_redirect_uri={{logoutRedirectURL}}",
				"url": "http://localhost:4000",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)
	kubeClientWithOIDCConfigButNoURL := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"oidc.config": "name: Okta \n" +
					"issuer: https://dev-5695098.okta.com \n" +
					"requestedScopes: [\"openid\", \"profile\", \"email\", \"groups\"] \n" +
					"requestedIDTokenClaims: {\"groups\": {\"essential\": true}} \n" +
					"logoutURL: https://dev-5695098.okta.com/oauth2/v1/logout?id_token_hint={{token}}&post_logout_redirect_uri={{logoutRedirectURL}}",
				"url": "",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)
	kubeClientWithOIDCConfigButNoLogoutURL := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"oidc.config": "name: Okta \n" +
					"issuer: https://dev-5695098.okta.com \n" +
					"requestedScopes: [\"openid\", \"profile\", \"email\", \"groups\"] \n" +
					"requestedIDTokenClaims: {\"groups\": {\"essential\": true}} \n",
				"url": "http://localhost:4000",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)
	kubeClientWithoutOIDCAndMultipleURLs := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"url":            "http://localhost:4000",
				"additionalUrls": "- http://argocd.my-corp.tld",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)
	kubeClientWithoutOIDCConfig := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"url": "http://localhost:4000",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)

	settingsManagerWithDexConfig := settings.NewSettingsManager(t.Context(), kubeClientWithDexConfig, "default")
	settingsManagerWithOIDCConfig := settings.NewSettingsManager(t.Context(), kubeClientWithOIDCConfig, "default")
	settingsManagerWithoutOIDCConfig := settings.NewSettingsManager(t.Context(), kubeClientWithoutOIDCConfig, "default")
	settingsManagerWithOIDCConfigButNoLogoutURL := settings.NewSettingsManager(t.Context(), kubeClientWithOIDCConfigButNoLogoutURL, "default")
	settingsManagerWithoutOIDCAndMultipleURLs := settings.NewSettingsManager(t.Context(), kubeClientWithoutOIDCAndMultipleURLs, "default")
	settingsManagerWithOIDCConfigButNoURL := settings.NewSettingsManager(t.Context(), kubeClientWithOIDCConfigButNoURL, "default")

	redisClient, closer := test.NewInMemoryRedis()
	t.Cleanup(closer)
	sessionManager := session.NewSessionManager(settingsManagerWithOIDCConfig, test.NewFakeProjLister(), "", nil, session.NewUserStateStorage(redisClient))

	dexHandler := NewHandler(settingsManagerWithDexConfig, sessionManager, rootPath, baseHRef)
	dexHandler.verifyToken = func(_ context.Context, tokenString string) (jwt.Claims, string, error) {
		if !validJWTPattern.MatchString(tokenString) {
			return nil, "", errors.New("invalid jwt")
		}
		return &jwt.RegisteredClaims{Issuer: "dev"}, "", nil
	}
	oidcHandler := NewHandler(settingsManagerWithOIDCConfig, sessionManager, rootPath, baseHRef)
	oidcHandler.verifyToken = func(_ context.Context, tokenString string) (jwt.Claims, string, error) {
		if !validJWTPattern.MatchString(tokenString) {
			return nil, "", errors.New("invalid jwt")
		}
		return &jwt.RegisteredClaims{Issuer: "okta"}, "", nil
	}
	nonoidcHandler := NewHandler(settingsManagerWithoutOIDCConfig, sessionManager, "", baseHRef)
	nonoidcHandler.verifyToken = func(_ context.Context, tokenString string) (jwt.Claims, string, error) {
		if !validJWTPattern.MatchString(tokenString) {
			return nil, "", errors.New("invalid jwt")
		}
		return &jwt.RegisteredClaims{Issuer: session.SessionManagerClaimsIssuer}, "", nil
	}
	oidcHandlerWithoutLogoutURL := NewHandler(settingsManagerWithOIDCConfigButNoLogoutURL, sessionManager, "", baseHRef)
	oidcHandlerWithoutLogoutURL.verifyToken = func(_ context.Context, tokenString string) (jwt.Claims, string, error) {
		if !validJWTPattern.MatchString(tokenString) {
			return nil, "", errors.New("invalid jwt")
		}
		return &jwt.RegisteredClaims{Issuer: "okta"}, "", nil
	}
	nonoidcHandlerWithMultipleURLs := NewHandler(settingsManagerWithoutOIDCAndMultipleURLs, sessionManager, "", baseHRef)
	nonoidcHandlerWithMultipleURLs.verifyToken = func(_ context.Context, tokenString string) (jwt.Claims, string, error) {
		if !validJWTPattern.MatchString(tokenString) {
			return nil, "", errors.New("invalid jwt")
		}
		return &jwt.RegisteredClaims{Issuer: "okta"}, "", nil
	}

	oidcHandlerWithoutBaseURL := NewHandler(settingsManagerWithOIDCConfigButNoURL, sessionManager, "argocd", baseHRef)
	oidcHandlerWithoutBaseURL.verifyToken = func(_ context.Context, tokenString string) (jwt.Claims, string, error) {
		if !validJWTPattern.MatchString(tokenString) {
			return nil, "", errors.New("invalid jwt")
		}
		return &jwt.RegisteredClaims{Issuer: "okta"}, "", nil
	}

	dexTokenHeader := make(map[string][]string)
	dexTokenHeader["Cookie"] = []string{"argocd.token=" + dexToken}
	oidcTokenHeader := make(map[string][]string)
	oidcTokenHeader["Cookie"] = []string{"argocd.token=" + oidcToken}
	nonOidcTokenHeader := make(map[string][]string)
	nonOidcTokenHeader["Cookie"] = []string{"argocd.token=" + nonOidcToken}
	invalidHeader := make(map[string][]string)
	invalidHeader["Cookie"] = []string{"argocd.token=" + invalidToken}
	emptyHeader := make(map[string][]string)
	emptyHeader["Cookie"] = []string{"argocd.token="}
	ctx := t.Context()

	dexRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
	require.NoError(t, err)
	dexRequest.Header = dexTokenHeader
	oidcRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
	require.NoError(t, err)
	oidcRequest.Header = oidcTokenHeader
	nonoidcRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
	require.NoError(t, err)
	nonoidcRequest.Header = nonOidcTokenHeader
	nonoidcRequestOnSecondHost, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://argocd.my-corp.tld/api/logout", http.NoBody)
	require.NoError(t, err)
	nonoidcRequestOnSecondHost.Header = nonOidcTokenHeader
	require.NoError(t, err)
	requestWithInvalidToken, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
	require.NoError(t, err)
	requestWithInvalidToken.Header = invalidHeader
	requestWithEmptyToken, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
	require.NoError(t, err)
	requestWithEmptyToken.Header = emptyHeader

	invalidRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
	require.NoError(t, err)

	tests := []struct {
		name              string
		kubeClient        *fake.Clientset
		handler           http.Handler
		request           *http.Request
		responseRecorder  *httptest.ResponseRecorder
		expectedLogoutURL string
		wantErr           bool
	}{
		{
			name:              "Case: Dex logout request with valid token",
			handler:           dexHandler,
			request:           dexRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedDexLogoutURL,
			wantErr:           false,
		},
		{
			name:              "Case: OIDC logout request with valid token",
			handler:           oidcHandler,
			request:           oidcRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedOIDCLogoutURL,
			wantErr:           false,
		},
		{
			name:              "Case: OIDC logout request with valid token but missing URL",
			handler:           oidcHandlerWithoutBaseURL,
			request:           oidcRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedOIDCLogoutURLWithRootPath,
			wantErr:           false,
		},
		{
			name:              "Case: non-OIDC logout request with valid token",
			handler:           nonoidcHandler,
			request:           nonoidcRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURL,
			wantErr:           false,
		},
		{
			name:              "Case: Logout request with invalid token",
			handler:           nonoidcHandler,
			request:           requestWithInvalidToken,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURL,
			wantErr:           false,
		},
		{
			name:              "Case: Logout request with empty token",
			handler:           nonoidcHandler,
			request:           requestWithEmptyToken,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURL,
			wantErr:           true,
		},
		{
			name:              "Case: Logout request with missing token",
			handler:           oidcHandler,
			request:           invalidRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURL,
			wantErr:           true,
		},
		{
			name:              "Case:OIDC Logout request with missing logout URL configuration in config map",
			handler:           oidcHandlerWithoutLogoutURL,
			request:           oidcRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURL,
			wantErr:           false,
		},
		{
			name:              "Case:non-OIDC Logout request on the first supported URL",
			handler:           nonoidcHandlerWithMultipleURLs,
			request:           nonoidcRequest,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURL,
			wantErr:           false,
		},
		{
			name:              "Case:non-OIDC Logout request on the second supported URL",
			handler:           nonoidcHandlerWithMultipleURLs,
			request:           nonoidcRequestOnSecondHost,
			responseRecorder:  httptest.NewRecorder(),
			expectedLogoutURL: expectedNonOIDCLogoutURLOnSecondHost,
			wantErr:           false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.handler.ServeHTTP(tt.responseRecorder, tt.request)
			if status := tt.responseRecorder.Code; status != http.StatusSeeOther {
				if !tt.wantErr {
					t.Error(tt.responseRecorder.Body.String())
					t.Error("handler returned wrong status code: " + strconv.Itoa(tt.responseRecorder.Code))
				}
			} else {
				if tt.wantErr {
					t.Error("expected error but did not get one")
				} else {
					require.Equal(t, tt.expectedLogoutURL, tt.responseRecorder.Result().Header["Location"][0])
				}
			}
		})
	}
}

func TestHandlerRevokeToken(t *testing.T) {
	t.Parallel()
	kubeClient := fake.NewClientset(
		&corev1.ConfigMap{
			Name:      common.ArgoCDConfigMapName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string]string{
				"url": "http://localhost:4000",
			},
		},
		&corev1.Secret{
			Name:      common.ArgoCDSecretName,
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "argocd",
			},
			Data: map[string][]byte{
				"admin.password":   nil,
				"server.secretkey": nil,
			},
		},
	)

	settingsMgr := settings.NewSettingsManager(t.Context(), kubeClient, "default")
	redisClient, closer := test.NewInMemoryRedis()
	t.Cleanup(closer)
	sessionMgr := session.NewSessionManager(settingsMgr, test.NewFakeProjLister(), "", nil, session.NewUserStateStorage(redisClient))

	t.Run("Token with jti calls revokeToken with jti value", func(t *testing.T) {
		t.Parallel()
		var revokedID string
		var revokeCalled bool

		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss": session.SessionManagerClaimsIssuer,
				"jti": "token-id-123",
				"exp": float64(time.Now().Add(time.Hour).Unix()),
			}, "", nil
		}
		handler.revokeToken = func(_ context.Context, id string, _ time.Duration) error {
			revokeCalled = true
			revokedID = id
			return nil
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.True(t, revokeCalled, "revokeToken should have been called")
		require.Equal(t, "token-id-123", revokedID)
		require.Equal(t, http.StatusSeeOther, rec.Code)
	})

	t.Run("Dex token without jti uses at_hash as fallback", func(t *testing.T) {
		t.Parallel()
		var revokedID string
		var revokeCalled bool

		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss":     "dex",
				"at_hash": "dex-at-hash-456",
				"exp":     float64(time.Now().Add(time.Hour).Unix()),
			}, "", nil
		}
		handler.revokeToken = func(_ context.Context, id string, _ time.Duration) error {
			revokeCalled = true
			revokedID = id
			return nil
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.True(t, revokeCalled, "revokeToken should have been called with at_hash fallback")
		require.Equal(t, "dex-at-hash-456", revokedID)
	})

	t.Run("Token with both jti and at_hash uses jti", func(t *testing.T) {
		t.Parallel()
		var revokedID string

		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss":     session.SessionManagerClaimsIssuer,
				"jti":     "primary-jti",
				"at_hash": "secondary-at-hash",
				"exp":     float64(time.Now().Add(time.Hour).Unix()),
			}, "", nil
		}
		handler.revokeToken = func(_ context.Context, id string, _ time.Duration) error {
			revokedID = id
			return nil
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, "primary-jti", revokedID, "should use jti when both jti and at_hash are present")
	})

	t.Run("Token with neither jti nor at_hash does not call revokeToken", func(t *testing.T) {
		t.Parallel()
		revokeCalled := false

		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss": session.SessionManagerClaimsIssuer,
				"exp": float64(time.Now().Add(time.Hour).Unix()),
			}, "", nil
		}
		handler.revokeToken = func(_ context.Context, _ string, _ time.Duration) error {
			revokeCalled = true
			return nil
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.False(t, revokeCalled, "revokeToken should not be called when id is empty")
		require.Equal(t, http.StatusSeeOther, rec.Code)
	})

	t.Run("Expired token skips revocation", func(t *testing.T) {
		t.Parallel()
		revokeCalled := false

		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss": session.SessionManagerClaimsIssuer,
				"jti": "expired-token-id",
				"exp": float64(time.Now().Add(-time.Hour).Unix()), // already expired
			}, "", nil
		}
		handler.revokeToken = func(_ context.Context, _ string, _ time.Duration) error {
			revokeCalled = true
			return nil
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.False(t, revokeCalled, "revokeToken should not be called for expired tokens")
		require.Equal(t, http.StatusSeeOther, rec.Code)
	})

	t.Run("Revocation timeout does not block logout", func(t *testing.T) {
		t.Parallel()
		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss": session.SessionManagerClaimsIssuer,
				"jti": "timeout-token-id",
				"exp": float64(time.Now().Add(time.Hour).Unix()),
			}, "", nil
		}
		handler.revokeToken = func(ctx context.Context, _ string, _ time.Duration) error {
			// Simulate a slow backend that exceeds the context timeout
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return nil
			}
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusSeeOther, rec.Code, "should redirect even when revocation times out")
	})

	t.Run("revokeToken error does not prevent redirect", func(t *testing.T) {
		t.Parallel()
		handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
		handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
			return jwt.MapClaims{
				"iss": session.SessionManagerClaimsIssuer,
				"jti": "some-token-id",
				"exp": float64(time.Now().Add(time.Hour).Unix()),
			}, "", nil
		}
		handler.revokeToken = func(_ context.Context, _ string, _ time.Duration) error {
			return errors.New("redis connection refused")
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4000/api/logout", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Cookie", "argocd.token="+nonOidcToken)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusSeeOther, rec.Code, "should still redirect even when revokeToken fails")
	})
}

func TestHandlerSetsSSOAutoLoginPausedCookie(t *testing.T) {
	t.Parallel()
	newSettingsManager := func(t *testing.T, data map[string]string) *settings.SettingsManager {
		t.Helper()
		data["url"] = baseURL
		kubeClient := fake.NewClientset(
			&corev1.ConfigMap{
				Name:      common.ArgoCDConfigMapName,
				Namespace: "default",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
				Data:      data,
			},
			&corev1.Secret{
				Name:      common.ArgoCDSecretName,
				Namespace: "default",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
				Data:      map[string][]byte{"admin.password": nil, "server.secretkey": nil},
			},
		)
		return settings.NewSettingsManager(t.Context(), kubeClient, "default")
	}
	oidcConfig := "name: Okta \n" +
		"issuer: https://dev-5695098.okta.com \n" +
		"logoutURL: https://dev-5695098.okta.com/oauth2/v1/logout?post_logout_redirect_uri={{logoutRedirectURL}}"

	tests := []struct {
		name         string
		data         map[string]string
		verifyErr    error
		expectedURL  string
		expectPaused bool
	}{
		{
			name:         "auto-login on, redirect to the identity provider logout URL",
			data:         map[string]string{"sso.autoLogin": "true", "oidc.config": oidcConfig},
			expectedURL:  "https://dev-5695098.okta.com/oauth2/v1/logout?post_logout_redirect_uri=" + baseURL,
			expectPaused: true,
		},
		{
			name:         "auto-login on, redirect straight back to Argo CD",
			data:         map[string]string{"sso.autoLogin": "true"},
			expectedURL:  baseURL,
			expectPaused: true,
		},
		{
			name:         "auto-login on, token fails verification",
			data:         map[string]string{"sso.autoLogin": "true", "oidc.config": oidcConfig},
			verifyErr:    errors.New("invalid jwt"),
			expectedURL:  baseURL,
			expectPaused: true,
		},
		{
			name:         "auto-login off",
			data:         map[string]string{"oidc.config": oidcConfig},
			expectedURL:  "https://dev-5695098.okta.com/oauth2/v1/logout?post_logout_redirect_uri=" + baseURL,
			expectPaused: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			settingsMgr := newSettingsManager(t, tt.data)
			redisClient, closer := test.NewInMemoryRedis()
			t.Cleanup(closer)
			sessionMgr := session.NewSessionManager(settingsMgr, test.NewFakeProjLister(), "", nil, session.NewUserStateStorage(redisClient))

			handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef)
			handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
				if tt.verifyErr != nil {
					return nil, "", tt.verifyErr
				}
				return &jwt.RegisteredClaims{Issuer: "okta"}, "", nil
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/auth/logout", http.NoBody)
			require.NoError(t, err)
			req.Header.Set("Cookie", "argocd.token="+oidcToken)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusSeeOther, rec.Code)
			require.Equal(t, tt.expectedURL, rec.Header().Get("Location"))

			var paused *http.Cookie
			for _, c := range rec.Result().Cookies() {
				if c.Name == common.SSOAutoLoginPausedCookieName {
					paused = c
				}
			}
			if !tt.expectPaused {
				require.Nil(t, paused)
				return
			}
			require.NotNil(t, paused)
			require.Equal(t, "/"+baseHRef, paused.Value)
			require.Equal(t, "/"+baseHRef, paused.Path)
			require.False(t, paused.HttpOnly)
			require.Equal(t, http.SameSiteLaxMode, paused.SameSite)
		})
	}
}

func TestHandlerLogoutDiscovery(t *testing.T) {
	t.Parallel()
	newSettingsManager := func(t *testing.T, oidcConfig string) *settings.SettingsManager {
		t.Helper()
		kubeClient := fake.NewClientset(
			&corev1.ConfigMap{
				Name:      common.ArgoCDConfigMapName,
				Namespace: "default",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
				Data:      map[string]string{"url": baseURL, "oidc.config": oidcConfig},
			},
			&corev1.Secret{
				Name:      common.ArgoCDSecretName,
				Namespace: "default",
				Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
				Data:      map[string][]byte{"admin.password": nil, "server.secretkey": nil},
			},
		)
		return settings.NewSettingsManager(t.Context(), kubeClient, "default")
	}
	const issuer = "name: Okta \nissuer: https://dev-5695098.okta.com \n"
	const discovered = "https://dev-5695098.okta.com/oauth2/v1/end_session"
	expectedDiscoveredURL := discovered + "?" + url.Values{
		"id_token_hint":            {oidcToken},
		"post_logout_redirect_uri": {baseURL},
	}.Encode()

	tests := []struct {
		name               string
		oidcConfig         string
		issuer             string
		endSessionEndpoint string
		discoveryErr       error
		expectedURL        string
	}{
		{
			name:               "discovery enabled and endpoint published",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: discovered,
			expectedURL:        expectedDiscoveredURL,
		},
		{
			name:               "discovery enabled and endpoint with existing query",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: discovered + "?client_id=argo-cd",
			expectedURL: discovered + "?" + url.Values{
				"client_id":                {"argo-cd"},
				"id_token_hint":            {oidcToken},
				"post_logout_redirect_uri": {baseURL},
			}.Encode(),
		},
		{
			name:               "discovery disabled, endpoint published",
			oidcConfig:         issuer,
			issuer:             "okta",
			endSessionEndpoint: discovered,
			expectedURL:        baseURL,
		},
		{
			name:        "discovery enabled, endpoint not published",
			oidcConfig:  issuer + "enableLogoutDiscovery: true",
			issuer:      "okta",
			expectedURL: baseURL,
		},
		{
			name:               "discovery enabled, endpoint is a relative URL",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: "/oauth2/v1/end_session",
			expectedURL:        baseURL,
		},
		{
			name:               "discovery enabled, endpoint without scheme",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: "//dev-5695098.okta.com/oauth2/v1/end_session",
			expectedURL:        baseURL,
		},
		{
			name:               "discovery enabled, endpoint is not http(s)",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: "ftp://dev-5695098.okta.com/oauth2/v1/end_session",
			expectedURL:        baseURL,
		},
		{
			name:               "discovery enabled, https issuer with http endpoint",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: "http://dev-5695098.okta.com/oauth2/v1/end_session",
			expectedURL:        baseURL,
		},
		{
			name:               "discovery enabled, http issuer with http endpoint",
			oidcConfig:         "name: Okta \nissuer: http://dev-5695098.okta.com \nenableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: "http://dev-5695098.okta.com/oauth2/v1/end_session",
			expectedURL: "http://dev-5695098.okta.com/oauth2/v1/end_session?" + url.Values{
				"id_token_hint":            {oidcToken},
				"post_logout_redirect_uri": {baseURL},
			}.Encode(),
		},
		{
			name:               "discovery enabled, endpoint cannot be parsed",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             "okta",
			endSessionEndpoint: "https://dev-5695098.okta.com:port/end_session",
			expectedURL:        baseURL,
		},
		{
			name:         "discovery enabled, discovery fails",
			oidcConfig:   issuer + "enableLogoutDiscovery: true",
			issuer:       "okta",
			discoveryErr: errors.New("provider unreachable"),
			expectedURL:  baseURL,
		},
		{
			name:               "configured logoutURL wins over discovery",
			oidcConfig:         issuer + "enableLogoutDiscovery: true \nlogoutURL: https://dev-5695098.okta.com/custom-logout?post_logout_redirect_uri={{logoutRedirectURL}}",
			issuer:             "okta",
			endSessionEndpoint: discovered,
			expectedURL:        "https://dev-5695098.okta.com/custom-logout?post_logout_redirect_uri=" + baseURL,
		},
		{
			name:               "local user goes straight back to Argo CD",
			oidcConfig:         issuer + "enableLogoutDiscovery: true",
			issuer:             session.SessionManagerClaimsIssuer,
			endSessionEndpoint: discovered,
			expectedURL:        baseURL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			settingsMgr := newSettingsManager(t, tt.oidcConfig)
			redisClient, closer := test.NewInMemoryRedis()
			t.Cleanup(closer)
			sessionMgr := session.NewSessionManager(settingsMgr, test.NewFakeProjLister(), "", nil, session.NewUserStateStorage(redisClient))

			handler := NewHandler(settingsMgr, sessionMgr, "", baseHRef).WithEndSessionEndpoint(func(issuerURL string) (string, error) {
				require.Contains(t, tt.oidcConfig, "issuer: "+issuerURL+" ")
				return tt.endSessionEndpoint, tt.discoveryErr
			})
			handler.verifyToken = func(_ context.Context, _ string) (jwt.Claims, string, error) {
				return &jwt.RegisteredClaims{Issuer: tt.issuer}, "", nil
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/auth/logout", http.NoBody)
			require.NoError(t, err)
			req.Header.Set("Cookie", "argocd.token="+oidcToken)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			require.Equal(t, http.StatusSeeOther, rec.Code)
			require.Equal(t, tt.expectedURL, rec.Header().Get("Location"))
		})
	}
}
