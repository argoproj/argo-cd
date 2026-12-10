package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/go-playground/webhooks/v6/azuredevops"
	"github.com/go-playground/webhooks/v6/bitbucket"
	bitbucketserver "github.com/go-playground/webhooks/v6/bitbucket-server"
	"github.com/go-playground/webhooks/v6/gitea"
	"github.com/go-playground/webhooks/v6/github"
	"github.com/go-playground/webhooks/v6/gitlab"
	"github.com/go-playground/webhooks/v6/gogs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/util/settings"
)

// The tests in this package exercise payload handling with unsigned requests,
// so they run with unauthenticated events allowed. Tests of the secret
// requirement turn it back off with t.Setenv.
func TestMain(m *testing.M) {
	os.Setenv(EnvWebhookAllowUnauthenticated, "true")
	os.Exit(m.Run())
}

func TestNewParsers_RequiresSecret(t *testing.T) {
	opts := ParserOptions{
		AzureDevOpsEvents:     []azuredevops.Event{azuredevops.GitPushEventType},
		GiteaEvents:           []gitea.Event{gitea.PushEvent},
		GogsEvents:            []gogs.Event{gogs.PushEvent},
		GitHubEvents:          []github.Event{github.PushEvent},
		GitLabEvents:          []gitlab.Event{gitlab.PushEvents},
		BitbucketEvents:       []bitbucket.Event{bitbucket.RepoPushEvent},
		BitbucketServerEvents: []bitbucketserver.Event{bitbucketserver.RepositoryReferenceChangedEvent},
		GHCR:                  true,
	}
	tests := []struct {
		name                 string
		allowUnauthenticated string
		settings             settings.ArgoCDSettings
		want                 []string
	}{
		{
			name: "no provider accepts events without a secret",
		},
		{
			name:                 "every provider is registered when unauthenticated events are allowed",
			allowUnauthenticated: "true",
			want: []string{
				"*webhook.azureDevOpsParser",
				"*webhook.giteaParser",
				"*webhook.gogsParser",
				"*webhook.githubParser",
				"*webhook.gitlabParser",
				"*webhook.bitbucketParser",
				"*webhook.bitbucketServerParser",
				"*webhook.GHCRParser",
			},
		},
		{
			name:     "GitHub secret registers GitHub and GHCR only",
			settings: settings.ArgoCDSettings{WebhookGitHubSecret: "secret"},
			want:     []string{"*webhook.githubParser", "*webhook.GHCRParser"},
		},
		{
			name:     "GitLab secret registers GitLab only",
			settings: settings.ArgoCDSettings{WebhookGitLabSecret: "secret"},
			want:     []string{"*webhook.gitlabParser"},
		},
		{
			name:     "Gitea secret registers Gitea only",
			settings: settings.ArgoCDSettings{WebhookGiteaSecret: "secret"},
			want:     []string{"*webhook.giteaParser"},
		},
		{
			name:     "Gogs secret registers Gogs only",
			settings: settings.ArgoCDSettings{WebhookGogsSecret: "secret"},
			want:     []string{"*webhook.gogsParser"},
		},
		{
			name:     "Bitbucket UUID registers Bitbucket only",
			settings: settings.ArgoCDSettings{WebhookBitbucketUUID: "uuid"},
			want:     []string{"*webhook.bitbucketParser"},
		},
		{
			name:     "Bitbucket Server secret registers Bitbucket Server only",
			settings: settings.ArgoCDSettings{WebhookBitbucketServerSecret: "secret"},
			want:     []string{"*webhook.bitbucketServerParser"},
		},
		{
			name:     "Azure DevOps credentials register Azure DevOps only",
			settings: settings.ArgoCDSettings{WebhookAzureDevOpsUsername: "user", WebhookAzureDevOpsPassword: "pass"},
			want:     []string{"*webhook.azureDevOpsParser"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvWebhookAllowUnauthenticated, tt.allowUnauthenticated)

			parsers := NewParsers(&tt.settings, opts)
			// A provider without a secret keeps its place in the dispatch order.
			assert.Len(t, parsers, 8)

			var got []string
			for _, p := range parsers {
				if _, rejecting := p.(*rejectingParser); !rejecting {
					got = append(got, fmt.Sprintf("%T", p))
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// A request must be rejected by its own provider, not by a later parser that matches the same headers.
func TestDispatch_ProviderWithoutSecretClaimsItsRequests(t *testing.T) {
	t.Setenv(EnvWebhookAllowUnauthenticated, "")
	opts := ParserOptions{
		GiteaEvents:           []gitea.Event{gitea.PushEvent},
		GogsEvents:            []gogs.Event{gogs.PushEvent},
		GitHubEvents:          []github.Event{github.PushEvent},
		BitbucketEvents:       []bitbucket.Event{bitbucket.RepoPushEvent},
		BitbucketServerEvents: []bitbucketserver.Event{bitbucketserver.RepositoryReferenceChangedEvent},
	}
	parsers := NewParsers(&settings.ArgoCDSettings{WebhookGitHubSecret: "secret", WebhookBitbucketServerSecret: "secret"}, opts)
	tests := []struct {
		name    string
		headers map[string]string
		wantErr string
	}{
		{
			name:    "Gitea event is not handed to Gogs or GitHub",
			headers: map[string]string{"X-Gitea-Event": "push", "X-Gogs-Event": "push", "X-GitHub-Event": "push"},
			wantErr: "no webhook secret is configured for Gitea",
		},
		{
			name:    "Forgejo event is not handed to Gogs or GitHub",
			headers: map[string]string{"X-Forgejo-Event": "push", "X-Gogs-Event": "push", "X-GitHub-Event": "push"},
			wantErr: "no webhook secret is configured for Gitea",
		},
		{
			name:    "Gogs event is not handed to GitHub",
			headers: map[string]string{"X-Gogs-Event": "push", "X-GitHub-Event": "push"},
			wantErr: "no webhook secret is configured for Gogs",
		},
		{
			name:    "Bitbucket Cloud event is not handed to Bitbucket Server",
			headers: map[string]string{"X-Hook-UUID": "uuid", "X-Event-Key": "repo:push"},
			wantErr: "no webhook secret is configured for Bitbucket",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(`{}`))
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}

			payload, handled, err := Dispatch(parsers, req)

			assert.True(t, handled)
			assert.Nil(t, payload)
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestHandleRequest_ProviderWithoutSecret(t *testing.T) {
	opts := ParserOptions{
		GitHubEvents: []github.Event{github.PushEvent},
		GitLabEvents: []gitlab.Event{gitlab.PushEvents},
	}
	// Only GitHub has a secret, so an unsigned GitLab event must not get through.
	set := &settings.ArgoCDSettings{WebhookGitHubSecret: "secret"}
	tests := []struct {
		name                 string
		allowUnauthenticated string
		wantStatus           int
		wantBody             string
		wantQueued           int
	}{
		{
			name:       "rejected by default",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Webhook processing failed",
		},
		{
			name:                 "accepted when unauthenticated events are allowed",
			allowUnauthenticated: "true",
			wantStatus:           http.StatusOK,
			wantQueued:           1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvWebhookAllowUnauthenticated, tt.allowUnauthenticated)

			queue := make(chan any, 1)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(`{}`))
			req.Header.Set("X-Gitlab-Event", "Push Hook")
			w := httptest.NewRecorder()

			HandleRequest(w, req, NewParsers(set, opts), 1024*1024, queue)

			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Equal(t, tt.wantBody, strings.TrimSpace(w.Body.String()))
			assert.Len(t, queue, tt.wantQueued)
		})
	}
}

func TestNewParsers(t *testing.T) {
	t.Run("registers only enabled providers in dispatch order", func(t *testing.T) {
		parsers := NewParsers(&settings.ArgoCDSettings{}, ParserOptions{
			GitHubEvents: []github.Event{github.PushEvent},
			GogsEvents:   []gogs.Event{gogs.PushEvent},
			GitLabEvents: []gitlab.Event{gitlab.PushEvents},
			GHCR:         true,
		})
		var got []string
		for _, p := range parsers {
			got = append(got, fmt.Sprintf("%T", p))
		}
		assert.Equal(t, []string{
			"*webhook.gogsParser",
			"*webhook.githubParser",
			"*webhook.gitlabParser",
			"*webhook.GHCRParser",
		}, got)
	})
	t.Run("parser rejects events it was not configured for", func(t *testing.T) {
		parsers := NewParsers(&settings.ArgoCDSettings{}, ParserOptions{
			GitHubEvents: []github.Event{github.PushEvent},
		})
		require.Len(t, parsers, 1)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(`{}`))
		req.Header.Set("X-GitHub-Event", "pull_request")
		require.True(t, parsers[0].CanHandle(req))

		_, err := parsers[0].Parse(req)
		require.ErrorIs(t, err, github.ErrEventNotFound)
	})
	t.Run("parser verifies requests with its own provider's secret", func(t *testing.T) {
		parsers := NewParsers(&settings.ArgoCDSettings{WebhookBitbucketServerSecret: "bb-secret"}, ParserOptions{
			BitbucketServerEvents: []bitbucketserver.Event{bitbucketserver.RepositoryReferenceChangedEvent},
		})
		require.Len(t, parsers, 1)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(`{}`))
		req.Header.Set("X-Event-Key", "repo:refs_changed")
		require.True(t, parsers[0].CanHandle(req))

		// The request is unsigned, so it must be rejected once the Bitbucket Server secret is set.
		_, err := parsers[0].Parse(req)
		require.ErrorIs(t, err, bitbucketserver.ErrMissingHubSignatureHeader)
	})
}

func TestDispatch(t *testing.T) {
	parsers := NewParsers(&settings.ArgoCDSettings{}, ParserOptions{
		GitHubEvents: []github.Event{github.PushEvent},
	})

	t.Run("unclaimed request is not handled", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(`{}`))
		req.Header.Set("X-Gitlab-Event", "Push Hook")

		payload, handled, err := Dispatch(parsers, req)
		require.NoError(t, err)
		assert.False(t, handled)
		assert.Nil(t, payload)
	})

	t.Run("claimed request is handled even when parsing fails", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(`{}`))
		req.Header.Set("X-GitHub-Event", "pull_request")

		_, handled, err := Dispatch(parsers, req)
		assert.True(t, handled)
		require.ErrorIs(t, err, github.ErrEventNotFound)
	})
}

func TestHandleRequest(t *testing.T) {
	const maxPayloadSizeB = 1024 * 1024

	tests := []struct {
		name         string
		githubSecret string
		method       string
		event        string
		body         string
		queueFull    bool
		wantStatus   int
		wantBody     string
		wantQueued   bool
	}{
		{
			name:       "unknown webhook event is rejected",
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Unknown webhook event",
		},
		{
			name:       "payload over the size limit is rejected",
			event:      "push",
			body:       strings.Repeat("a", maxPayloadSizeB+1),
			wantStatus: http.StatusBadRequest,
			wantBody:   "Webhook processing failed: payload must be valid JSON under 1 MB",
		},
		{
			name:         "failed registry signature check is unauthorized",
			githubSecret: "secret",
			event:        "package",
			body:         `{}`,
			wantStatus:   http.StatusUnauthorized,
			wantBody:     "Unauthorized",
		},
		{
			name:       "parse error is not echoed to the caller",
			event:      "pull_request",
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Webhook processing failed",
		},
		{
			name:       "non-POST request is not allowed",
			method:     http.MethodGet,
			event:      "push",
			body:       `{}`,
			wantStatus: http.StatusMethodNotAllowed,
			wantBody:   "Webhook processing failed",
		},
		{
			name:       "skipped event is acknowledged without queueing",
			event:      "package",
			body:       `{"action":"created"}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "parsed event is queued",
			event:      "push",
			body:       `{}`,
			wantStatus: http.StatusOK,
			wantQueued: true,
		},
		{
			name:       "payload is discarded when the queue is full",
			event:      "push",
			body:       `{}`,
			queueFull:  true,
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "Queue is full, discarding webhook payload",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsers := NewParsers(&settings.ArgoCDSettings{WebhookGitHubSecret: tt.githubSecret}, ParserOptions{
				GitHubEvents: []github.Event{github.PushEvent},
				GHCR:         true,
			})
			queue := make(chan any, 1)
			if tt.queueFull {
				queue = make(chan any)
			}
			method := http.MethodPost
			if tt.method != "" {
				method = tt.method
			}
			req := httptest.NewRequestWithContext(t.Context(), method, "/api/webhook", strings.NewReader(tt.body))
			if tt.event != "" {
				req.Header.Set("X-GitHub-Event", tt.event)
			}
			w := httptest.NewRecorder()

			HandleRequest(w, req, parsers, maxPayloadSizeB, queue)

			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Equal(t, tt.wantBody, strings.TrimSpace(w.Body.String()))
			if tt.wantQueued {
				assert.Len(t, queue, 1)
			} else {
				assert.Empty(t, queue)
			}
		})
	}
}

func TestStartWorkers(t *testing.T) {
	var wg sync.WaitGroup
	queue := make(chan any, 3)
	var handled []any

	// A single worker, so the payload after the panic is only handled if the
	// worker recovered and kept reading from the queue.
	StartWorkers(&wg, 1, queue, func(payload any) {
		if payload == "panic" {
			panic("boom")
		}
		handled = append(handled, payload)
	}, "test-webhook", "panic in test worker")

	queue <- "first"
	queue <- "panic"
	queue <- "second"
	close(queue)
	wg.Wait()

	assert.Equal(t, []any{"first", "second"}, handled)
}

// Gitea and Forgejo also send GitHub headers; a signed request must verify against
// the Gitea secret and parse as a Gitea payload, with either event header.
func TestGiteaParser_VerifiesSignature(t *testing.T) {
	body := `{"ref":"refs/heads/main"}`
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte(body))
	sig := hex.EncodeToString(mac.Sum(nil))
	parsers := NewParsers(&settings.ArgoCDSettings{WebhookGiteaSecret: "secret"}, ParserOptions{
		GiteaEvents:  []gitea.Event{gitea.PushEvent},
		GitHubEvents: []github.Event{github.PushEvent},
	})
	tests := []struct {
		name             string
		eventHdr         string
		eventValue       string
		signatureHdr     string
		signature        string
		wantErr          string
	}{
		{name: "Gitea", eventHdr: "X-Gitea-Event", eventValue: "push", signatureHdr: "X-Gitea-Signature", signature: sig},
		{name: "Forgejo event header", eventHdr: "X-Forgejo-Event", eventValue: "push", signatureHdr: "X-Gitea-Signature", signature: sig},
		{name: "Forgejo signature header", eventHdr: "X-Forgejo-Event", eventValue: "push", signatureHdr: "X-Forgejo-Signature", signature: sig},
		{name: "bad signature", eventHdr: "X-Gitea-Event", eventValue: "push", signatureHdr: "X-Gitea-Signature", signature: "deadbeef", wantErr: gitea.ErrHMACVerificationFailed.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/webhook", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(tt.eventHdr, tt.eventValue)
			req.Header.Set("X-GitHub-Event", "push")
			req.Header.Set(tt.signatureHdr, tt.signature)

			payload, handled, err := Dispatch(parsers, req)

			assert.True(t, handled)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.IsType(t, gitea.PushPayload{}, payload)
		})
	}
}
