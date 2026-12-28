package logout

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	log "github.com/sirupsen/logrus"

	"github.com/argoproj/argo-cd/v3/common"
	httputil "github.com/argoproj/argo-cd/v3/util/http"
	jwtutil "github.com/argoproj/argo-cd/v3/util/jwt"
	"github.com/argoproj/argo-cd/v3/util/session"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

// NewHandler creates handler serving to do api/logout endpoint
func NewHandler(settingsMrg *settings.SettingsManager, sessionMgr *session.SessionManager, rootPath, baseHRef string) *Handler {
	return &Handler{
		settingsMgr: settingsMrg,
		rootPath:    rootPath,
		baseHRef:    baseHRef,
		verifyToken: sessionMgr.VerifyToken,
		revokeToken: sessionMgr.RevokeToken,
	}
}

type Handler struct {
	settingsMgr        *settings.SettingsManager
	rootPath           string
	verifyToken        func(ctx context.Context, tokenString string) (jwt.Claims, string, error)
	revokeToken        func(ctx context.Context, id string, expiringAt time.Duration) error
	endSessionEndpoint func(issuerURL string) (string, error)
	baseHRef           string
}

// WithEndSessionEndpoint sets the function used to look up the provider's end_session_endpoint
// when enableLogoutDiscovery is set in oidc.config.
func (h *Handler) WithEndSessionEndpoint(endSessionEndpoint func(issuerURL string) (string, error)) *Handler {
	h.endSessionEndpoint = endSessionEndpoint
	return h
}

var (
	tokenPattern             = regexp.MustCompile(`{{token}}`)
	logoutRedirectURLPattern = regexp.MustCompile(`{{logoutRedirectURL}}`)
)

func constructLogoutURL(logoutURL, token, logoutRedirectURL string) string {
	constructedLogoutURL := tokenPattern.ReplaceAllString(logoutURL, token)
	return logoutRedirectURLPattern.ReplaceAllString(constructedLogoutURL, logoutRedirectURL)
}

// constructEndSessionURL builds an RP-initiated logout URL from the provider's end_session_endpoint,
// using the parameters defined in https://openid.net/specs/openid-connect-rpinitiated-1_0.html.
func constructEndSessionURL(issuer, endSessionEndpoint, token, logoutRedirectURL string) (string, error) {
	u, err := url.Parse(endSessionEndpoint)
	if err != nil {
		return "", err
	}
	// A relative URL would send the user to a path on Argo CD instead of the provider.
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", errors.New("not an absolute http(s) URL")
	}
	// The URL carries the ID token, so do not send it in clear text if the provider uses https.
	if u.Scheme == "http" && strings.HasPrefix(strings.ToLower(issuer), "https://") {
		return "", errors.New("http URL published by an https issuer")
	}
	q := u.Query()
	q.Set("id_token_hint", token)
	q.Set("post_logout_redirect_uri", logoutRedirectURL)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// discoveredLogoutURL returns the provider logout URL built from the discovered end_session_endpoint,
// or an empty string if discovery is disabled or the provider does not publish one.
func (h *Handler) discoveredLogoutURL(oidcConfig *settings.OIDCConfig, token, logoutRedirectURL string) string {
	// Opt-in, so that upgrading does not start signing users out of their provider, whose client
	// settings may not allow the redirect back to Argo CD.
	if !oidcConfig.EnableLogoutDiscovery || h.endSessionEndpoint == nil {
		return ""
	}
	endpoint, err := h.endSessionEndpoint(oidcConfig.Issuer)
	if err != nil {
		log.Warnf("unable to discover the OIDC end_session_endpoint: %v", err)
		return ""
	}
	if endpoint == "" {
		log.Info("enableLogoutDiscovery is set, but the OIDC provider does not publish an end_session_endpoint")
		return ""
	}
	logoutURL, err := constructEndSessionURL(oidcConfig.Issuer, endpoint, token, logoutRedirectURL)
	if err != nil {
		log.Warnf("invalid OIDC end_session_endpoint %q: %v", endpoint, err)
		return ""
	}
	return logoutURL
}

// ServeHTTP is the logout handler for ArgoCD and constructs OIDC logout URL and redirects to it for OIDC issued sessions,
// and redirects user to '/login' for argocd issued sessions
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var tokenString string
	var oidcConfig *settings.OIDCConfig

	argoCDSettings, err := h.settingsMgr.GetSettings()
	if err != nil {
		http.Error(w, "Failed to retrieve argoCD settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	argoURL, err := argoCDSettings.ArgoURLForRequest(r)
	if err != nil {
		log.Warnf("unable to find ArgoCD URL from config: %v", err)
	}
	if argoURL == "" {
		// golang does not provide any easy way to determine scheme of current request
		// so redirecting ot http which will auto-redirect too https if necessary
		host := strings.TrimRight(r.Host, "/")
		argoURL = "http://" + host + "/" + strings.TrimRight(strings.TrimLeft(h.rootPath, "/"), "/")
	}

	logoutRedirectURL := strings.TrimRight(strings.TrimLeft(argoURL, "/"), "/")

	cookies := r.Cookies()
	tokenString, err = httputil.JoinCookies(common.AuthCookieName, cookies)
	// Build message safely: only include err when non-nil
	if err != nil {
		http.Error(w, "Failed to retrieve ArgoCD auth token: "+err.Error(), http.StatusBadRequest)
		return
	}
	if tokenString == "" {
		http.Error(w, "Failed to retrieve ArgoCD auth token", http.StatusBadRequest)
		return
	}

	cookiePath := "/" + strings.TrimRight(strings.TrimLeft(h.baseHRef, "/"), "/")
	for _, cookie := range cookies {
		if !strings.HasPrefix(cookie.Name, common.AuthCookieName) {
			continue
		}

		argocdCookie := http.Cookie{
			Name:  cookie.Name,
			Value: "",
		}

		argocdCookie.Path = cookiePath
		w.Header().Add("Set-Cookie", argocdCookie.String())
	}

	if argoCDSettings.SSOAutoLogin {
		pausedCookie := http.Cookie{
			Name:     common.SSOAutoLoginPausedCookieName,
			Value:    cookiePath,
			Path:     cookiePath,
			SameSite: http.SameSiteLaxMode,
		}
		w.Header().Add("Set-Cookie", pausedCookie.String())
	}

	claims, _, err := h.verifyToken(r.Context(), tokenString)
	if err != nil {
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
		return
	}

	mapClaims, err := jwtutil.MapClaims(claims)
	if err != nil {
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
		return
	}

	issuer := jwtutil.StringField(mapClaims, "iss")
	id := jwtutil.StringField(mapClaims, "jti")
	// Workaround for Dex token, because does not have jti.
	if id == "" {
		id = jwtutil.StringField(mapClaims, "at_hash")
	}

	if exp, err := jwtutil.ExpirationTime(mapClaims); err == nil && id != "" {
		ttl := time.Until(exp)
		if ttl <= 0 {
			// Token already expired; no need to persist revocation
			log.Infof("token '%s' already expired, skipping revocation", id)
		} else {
			revokeCtx, cancel := context.WithTimeout(r.Context(), common.TokenRevocationTimeout)
			defer cancel()
			if err := h.revokeToken(revokeCtx, id, ttl); err != nil {
				log.Warnf("failed to invalidate token '%s': %v", id, err)
			}
		}
	}

	oidcConfig = argoCDSettings.OIDCConfig()
	if oidcConfig == nil || issuer == session.SessionManagerClaimsIssuer {
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
		return
	}
	if oidcConfig.LogoutURL != "" {
		http.Redirect(w, r, constructLogoutURL(oidcConfig.LogoutURL, tokenString, logoutRedirectURL), http.StatusSeeOther)
		return
	}
	if logoutURL := h.discoveredLogoutURL(oidcConfig, tokenString, logoutRedirectURL); logoutURL != "" {
		http.Redirect(w, r, logoutURL, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
}
