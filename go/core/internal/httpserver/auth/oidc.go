package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/jwk"

	"github.com/kagent-dev/kagent/go/pkg/logging"
)

const oidcClockSkew = 30 * time.Second

// OIDCVerifier verifies bearer JWTs signed by one OIDC issuer for any of a set
// of audiences. It lets the trusted-proxy authenticator check the token the
// proxy forwards rather than trusting every caller that reaches the controller.
type OIDCVerifier struct {
	issuer    string
	audiences []string
	jwksURL   string
	keys      *jwk.AutoRefresh
}

// NewOIDCVerifier loads the issuer's discovery document and signing keys over
// TLS. caFile, when set, adds a PEM bundle to the system roots for a private
// CA. The context owns key refreshes; cancel it when the verifier is unused.
func NewOIDCVerifier(ctx context.Context, issuer, caFile string, audiences []string) (*OIDCVerifier, error) {
	if err := validateHTTPSURL(issuer); err != nil {
		return nil, fmt.Errorf("invalid OIDC issuer: %w", err)
	}
	if len(audiences) == 0 || slices.Contains(audiences, "") {
		return nil, fmt.Errorf("OIDC verification requires at least one nonempty audience")
	}
	client, err := oidcHTTPClient(caFile)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create OIDC discovery request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch OIDC discovery for %s: %w", issuer, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OIDC discovery for %s returned HTTP %d", issuer, response.StatusCode)
	}
	var discovery struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&discovery); err != nil {
		return nil, fmt.Errorf("failed to decode OIDC discovery for %s: %w", issuer, err)
	}
	if discovery.Issuer != issuer {
		return nil, fmt.Errorf("OIDC discovery issuer %q does not match %q", discovery.Issuer, issuer)
	}
	if err := validateHTTPSURL(discovery.JWKSURI); err != nil {
		return nil, fmt.Errorf("invalid OIDC signing key URL: %w", err)
	}
	keys := jwk.NewAutoRefresh(ctx)
	// Refresh on a fixed interval, so that untrusted key IDs cannot trigger requests.
	keys.Configure(discovery.JWKSURI, jwk.WithHTTPClient(client), jwk.WithRefreshInterval(time.Minute))
	if _, err := keys.Refresh(ctx, discovery.JWKSURI); err != nil {
		return nil, fmt.Errorf("failed to load OIDC signing keys: %w", err)
	}
	refreshErrors := make(chan jwk.AutoRefreshError, 1)
	keys.ErrorSink(refreshErrors)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case err := <-refreshErrors:
				logging.FromContext(ctx).ErrorContext(ctx, "failed to refresh OIDC signing keys", "error", err.Error)
			}
		}
	}()
	return &OIDCVerifier{issuer: issuer, audiences: slices.Clone(audiences), jwksURL: discovery.JWKSURI, keys: keys}, nil
}

// Verify checks the token's signature, issuer, audience, and expiry, and
// returns its claims.
func (v *OIDCVerifier) Verify(ctx context.Context, raw string) (map[string]any, error) {
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(token *jwt.Token) (any, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, errors.New("token has no signing key ID")
		}
		keys, err := v.keys.Fetch(ctx, v.jwksURL)
		if err != nil {
			return nil, fmt.Errorf("failed to get OIDC signing keys: %w", err)
		}
		key, ok := keys.LookupKeyID(kid)
		if !ok || (key.Algorithm() != "" && key.Algorithm() != token.Method.Alg()) || (key.KeyUsage() != "" && key.KeyUsage() != "sig") {
			return nil, errors.New("token signing key is not trusted")
		}
		var publicKey any
		if err := key.Raw(&publicKey); err != nil {
			return nil, fmt.Errorf("failed to decode OIDC signing key: %w", err)
		}
		return publicKey, nil
	}, jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512"}),
		jwt.WithIssuer(v.issuer), jwt.WithAudience(v.audiences...), jwt.WithExpirationRequired(), jwt.WithLeeway(oidcClockSkew))
	if err != nil {
		return nil, fmt.Errorf("failed to verify bearer token: %w", err)
	}
	return claims, nil
}

func oidcHTTPClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		data, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read OIDC CA file %s: %w", caFile, err)
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("OIDC CA file %s contains no certificates", caFile)
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func validateHTTPSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("expected an HTTPS URL without credentials, query, or fragment: %q", raw)
	}
	return nil
}
