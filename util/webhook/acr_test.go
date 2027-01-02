package webhook

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/util/settings"
)

const testACRSecret = "Bearer my-acr-secret"

func TestACRParser_CanHandle(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		url    string
		want   bool
	}{
		{"type=acr with secret", testACRSecret, "/api/webhook?type=acr", true},
		{"no type", testACRSecret, "/api/webhook", false},
		{"other type", testACRSecret, "/api/webhook?type=dockerhub", false},
		{"empty type", testACRSecret, "/api/webhook?type=", false},
		{"no secret configured", "", "/api/webhook?type=acr", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.url, strings.NewReader("{}"))
			assert.Equal(t, tt.want, newACRParser(tt.secret).CanHandle(req))
		})
	}
}

func TestACRParser_Parse(t *testing.T) {
	pushEvent, err := os.ReadFile("testdata/acr-push-event.json")
	require.NoError(t, err)

	tests := []struct {
		name     string
		method   string
		auth     string
		body     string
		wantErr  bool
		errIs    error
		expected *RegistryEvent
	}{
		{
			name:     "helm chart push",
			auth:     testACRSecret,
			body:     string(pushEvent),
			expected: &RegistryEvent{RegistryURL: "myregistry.azurecr.io", Repository: "charts/mychart", Tag: "0.2.0"},
		},
		{name: "wrong secret", auth: "Bearer nope", body: string(pushEvent), wantErr: true, errIs: ErrSecretVerificationFailed},
		{name: "missing secret", body: string(pushEvent), wantErr: true, errIs: ErrSecretVerificationFailed},
		{
			// helm push sends this untagged push right before the tagged one.
			name: "digest-only push skipped",
			auth: testACRSecret,
			body: `{"action":"push","actor":null,"id":"706da203-e188-405e-8686-08e180dd7bf8","request":{"addr":null,"host":"myregistry.azurecr.io","id":"a87da11f-6d9f-4485-bdb6-75f5ace2dc5a","method":"PUT","useragent":"Helm/3.19.1"},"source":null,"target":{"digest":"sha256:c0aa60f37f0f47e8c78c42aa64ce9205e8c4dd3015d83be7e009c2280fca9fd6","length":516,"mediaType":"application/vnd.oci.image.manifest.v1+json","name":null,"repository":"charts/mychart","size":516,"tag":null,"url":null,"version":null},"timestamp":"2026-12-04T17:38:18.253482+00:00"}`,
		},
		{
			name: "ping skipped",
			auth: testACRSecret,
			body: `{"action":"ping","actor":null,"id":"2b5aacf3-a292-4244-b152-657a0e107821","request":null,"source":null,"target":null,"timestamp":"2026-12-04T17:38:09.498063+00:00"}`,
		},
		{
			name: "delete event skipped",
			auth: testACRSecret,
			body: `{"action":"delete","target":{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:2eaa7dfbfc2c8b4f1afdc233b6028144d18829fee9725ab038f3167a6bbc3629","repository":"charts/mychart"},"request":{"host":"myregistry.azurecr.io","method":"DELETE"}}`,
		},
		{name: "push without request skipped", auth: testACRSecret, body: `{"action":"push","request":null,"target":{"repository":"charts/mychart","tag":"0.2.0"}}`},
		{name: "non-POST rejected", method: http.MethodGet, auth: testACRSecret, body: string(pushEvent), wantErr: true},
		{name: "invalid JSON", auth: testACRSecret, body: "{", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := tt.method
			if method == "" {
				method = http.MethodPost
			}
			req := httptest.NewRequestWithContext(t.Context(), method, "/api/webhook?type=acr", strings.NewReader(tt.body))
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			got, err := newACRParser(testACRSecret).Parse(req)
			if tt.wantErr {
				require.Error(t, err)
				if tt.errIs != nil {
					require.ErrorIs(t, err, tt.errIs)
				}
				return
			}
			require.NoError(t, err)
			if tt.expected == nil {
				assert.Nil(t, got)
			} else {
				assert.Equal(t, tt.expected, got)
			}
		})
	}
}

func TestACRPushEvent(t *testing.T) {
	hook := test.NewGlobal()
	h := NewMockHandlerWithACRSecret(testACRSecret, []string{})

	payload, err := os.ReadFile("testdata/acr-push-event.json")
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook?type=acr", io.NopCloser(bytes.NewReader(payload)))
	req.Header.Set("Authorization", testACRSecret)
	w := httptest.NewRecorder()
	h.Handler(w, req)
	h.Shutdown()

	assert.Equal(t, http.StatusOK, w.Code)
	assertLogContains(t, hook, "Received registry webhook event")
}

// With no secret configured the parser claims nothing, so the request falls through
// to "Unknown webhook event" rather than reaching an unauthenticated endpoint.
func TestACRPushEvent_DisabledWithoutSecret(t *testing.T) {
	h := NewMockHandlerWithACRSecret("", []string{})

	payload, err := os.ReadFile("testdata/acr-push-event.json")
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook?type=acr", io.NopCloser(bytes.NewReader(payload)))
	req.Header.Set("Authorization", testACRSecret)
	w := httptest.NewRecorder()
	h.Handler(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// Harbor claims any request whose Authorization matches its secret, so ACR must be checked first.
func TestACRPushEvent_SameSecretAsHarbor(t *testing.T) {
	set := &settings.ArgoCDSettings{WebhookACRSecret: testACRSecret, WebhookHarborSecret: testACRSecret}

	payload, err := os.ReadFile("testdata/acr-push-event.json")
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook?type=acr", bytes.NewReader(payload))
	req.Header.Set("Authorization", testACRSecret)

	event, handled, err := Dispatch(NewParsers(set, ArgoCDParserOptions()), req)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, &RegistryEvent{RegistryURL: "myregistry.azurecr.io", Repository: "charts/mychart", Tag: "0.2.0"}, event)
}

func TestACRPushEvent_Unauthorized(t *testing.T) {
	h := NewMockHandlerWithACRSecret(testACRSecret, []string{})

	payload, err := os.ReadFile("testdata/acr-push-event.json")
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook?type=acr", io.NopCloser(bytes.NewReader(payload)))
	req.Header.Set("Authorization", "Bearer wrong-secret")
	w := httptest.NewRecorder()
	h.Handler(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestACRParser_validateSecret(t *testing.T) {
	tests := []struct {
		name        string
		configured  string
		header      string
		expectError bool
	}{
		{name: "valid secret", configured: testACRSecret, header: testACRSecret},
		{name: "invalid secret", configured: testACRSecret, header: "Bearer wrong-secret", expectError: true},
		{name: "missing secret", configured: testACRSecret, expectError: true},
		{name: "secret in query parameter is not accepted", configured: testACRSecret, expectError: true},
		{
			// Unreachable in practice (CanHandle refuses first), but validateSecret
			// must fail closed rather than wave the request through.
			name:        "no secret configured fails closed",
			configured:  "",
			header:      "anything",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook?type=acr&secret="+url.QueryEscape(testACRSecret), http.NoBody)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}

			err := newACRParser(tt.configured).validateSecret(req)

			if tt.expectError {
				require.ErrorIs(t, err, ErrSecretVerificationFailed)
				require.NotErrorIs(t, err, ErrHMACVerificationFailed)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
