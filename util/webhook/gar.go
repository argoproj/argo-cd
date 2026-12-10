package webhook

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	log "github.com/sirupsen/logrus"
)

const (
	// garWebhookType is the value of the "type" query parameter that identifies an
	// incoming request as a Google Artifact Registry webhook. Pub/Sub push requests carry
	// no provider-specific header, so the user appends this to the push endpoint URL
	// (e.g. /api/webhook?type=gar) to route the request to this parser.
	garWebhookType = "gar"

	// garEventInsert is the Artifact Registry notification action sent when an image is
	// uploaded or a tag is added to it.
	garEventInsert = "INSERT"

	// googleIssuer is the issuer of the OIDC tokens Pub/Sub attaches to authenticated push requests.
	googleIssuer = "https://accounts.google.com"
	// googleCertsURL serves the public keys that verify Google-signed OIDC tokens.
	googleCertsURL = "https://www.googleapis.com/oauth2/v3/certs"
	// garKeyFetchTimeout bounds a single fetch of Google's public keys.
	garKeyFetchTimeout = 10 * time.Second
)

// garPubSubEnvelope is the body of a Pub/Sub push request.
// See https://cloud.google.com/pubsub/docs/push#receive_push.
type garPubSubEnvelope struct {
	Message struct {
		// Data is the base64-encoded message payload; encoding/json decodes it.
		Data      []byte `json:"data"`
		MessageID string `json:"messageId"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// garMessage is the payload Artifact Registry publishes to the "gcr" Pub/Sub topic.
// See https://cloud.google.com/artifact-registry/docs/configure-notifications#examples.
type garMessage struct {
	// Action is "INSERT" or "DELETE".
	Action string `json:"action"`
	// Digest is "<host>/<project>/<repo>/<image>@sha256:<hash>".
	Digest string `json:"digest"`
	// Tag is "<host>/<project>/<repo>/<image>:<tag>". It is empty for a digest-only event.
	Tag string `json:"tag"`
}

// tokenVerifier verifies a raw OIDC ID token and returns its claims.
type tokenVerifier interface {
	Verify(ctx context.Context, rawIDToken string) (*oidc.IDToken, error)
}

// garParser parses Google Artifact Registry notifications delivered by a Pub/Sub push
// subscription and implements Extractor.
//
// Artifact Registry cannot call webhooks itself: it publishes to Pub/Sub, which can push
// to Argo CD. Authenticated push subscriptions attach a Google-signed OIDC token as a bearer
// token. The parser accepts a request only when the token is validly signed by Google, was
// issued for the configured audience, and belongs to the configured service account. Both
// settings are required: the audience alone is chosen by the caller, so anyone could create
// a subscription with the same audience; the service account is what ties the token to a
// principal the operator controls. When either is empty the parser refuses all requests via
// CanHandle, which disables Google Artifact Registry webhook support.
type garParser struct {
	audience       string
	serviceAccount string
	verifier       tokenVerifier
}

// newGARParser creates a garParser that verifies tokens against Google's public keys.
func newGARParser(audience, serviceAccount string) *garParser {
	if audience == "" || serviceAccount == "" {
		log.Warn("Google Artifact Registry webhook audience or service account is not configured; Google Artifact Registry webhook support is disabled")
		return &garParser{audience: audience, serviceAccount: serviceAccount}
	}
	// The key set fetches Google's keys with a context detached from the request, and a
	// stalled fetch would block every later request, so give its HTTP client a timeout.
	ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: garKeyFetchTimeout})
	keySet := oidc.NewRemoteKeySet(ctx, googleCertsURL)
	verifier := oidc.NewVerifier(googleIssuer, keySet, &oidc.Config{
		ClientID:             audience,
		SupportedSigningAlgs: []string{oidc.RS256},
	})
	return &garParser{audience: audience, serviceAccount: serviceAccount, verifier: verifier}
}

// CanHandle reports whether the request is a Google Artifact Registry webhook, i.e. it
// carries the "type=gar" query parameter and the parser is fully configured.
func (p *garParser) CanHandle(r *http.Request) bool {
	if p.audience == "" || p.serviceAccount == "" {
		return false
	}
	return r.URL.Query().Get("type") == garWebhookType
}

// Parse authenticates the request and extracts the pushed tag from the notification.
// It returns nil, nil for messages that are acknowledged without a refresh (deletions,
// uploads that carry no tag and messages that cannot be parsed) and an error for failed
// authentication or an unreadable request.
func (p *garParser) Parse(r *http.Request) (any, error) {
	if r.Method != http.MethodPost {
		return nil, fmt.Errorf("unexpected method %q for Google Artifact Registry webhook", r.Method)
	}
	if err := p.authenticate(r); err != nil {
		return nil, err
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("google artifact registry webhook: failed to read request body: %w", err)
	}
	event, err := parseGARPush(body)
	if err != nil {
		// Pub/Sub redelivers every message that is not acknowledged until its retention
		// runs out, and this one will never parse, so acknowledge it.
		log.Warnf("Ignoring Google Artifact Registry webhook message: %v", err)
		return nil, nil
	}
	if event == nil {
		return nil, nil
	}
	log.WithFields(log.Fields{
		"registry":   event.RegistryURL,
		"repository": event.Repository,
		"tag":        event.Tag,
	}).Info("Parsed Google Artifact Registry webhook push event")
	return event, nil
}

// parseGARPush decodes the body of a Pub/Sub push request. It returns nil, nil for
// notifications that are not a tag push.
func parseGARPush(body []byte) (*RegistryEvent, error) {
	var envelope garPubSubEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("google artifact registry webhook: failed to parse Pub/Sub envelope: %w", err)
	}
	var msg garMessage
	if err := json.Unmarshal(envelope.Message.Data, &msg); err != nil {
		return nil, fmt.Errorf("google artifact registry webhook: failed to parse message data: %w", err)
	}

	if msg.Action != garEventInsert || msg.Tag == "" {
		log.WithField("action", msg.Action).Debug("Skipping Google Artifact Registry webhook event: not a tag push")
		return nil, nil
	}
	return parseGARTag(msg.Tag)
}

// authenticate validates the bearer token Pub/Sub attaches to push requests. Every
// failure wraps ErrSecretVerificationFailed so the handler answers 401.
func (p *garParser) authenticate(r *http.Request) error {
	rawToken, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || rawToken == "" {
		return fmt.Errorf("%w: missing bearer token", ErrSecretVerificationFailed)
	}
	idToken, err := p.verifier.Verify(r.Context(), rawToken)
	if err != nil {
		// The error can describe a forged or expired token; keep it out of the response.
		log.Debugf("Google Artifact Registry webhook token verification failed: %v", err)
		return fmt.Errorf("%w: invalid token", ErrSecretVerificationFailed)
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return fmt.Errorf("%w: unreadable token claims", ErrSecretVerificationFailed)
	}
	if !claims.EmailVerified || subtle.ConstantTimeCompare([]byte(claims.Email), []byte(p.serviceAccount)) != 1 {
		log.WithField("email", claims.Email).Debug("Google Artifact Registry webhook token issued to an unexpected service account")
		return fmt.Errorf("%w: token not issued to the configured service account", ErrSecretVerificationFailed)
	}
	return nil
}

// parseGARTag splits "<host>/<path>:<tag>" into a RegistryEvent.
func parseGARTag(ref string) (*RegistryEvent, error) {
	host, rest, ok := strings.Cut(ref, "/")
	if !ok || host == "" {
		return nil, fmt.Errorf("google artifact registry webhook: cannot parse registry host from tag %q", ref)
	}
	// The tag separator is the last colon, and only counts after the last slash.
	lastSlash := strings.LastIndex(rest, "/")
	colon := strings.LastIndex(rest, ":")
	if colon <= lastSlash+1 || colon == len(rest)-1 {
		return nil, errors.New("google artifact registry webhook: tag reference has no tag: " + ref)
	}
	return &RegistryEvent{
		RegistryURL: host,
		Repository:  rest[:colon],
		Tag:         rest[colon+1:],
	}, nil
}
