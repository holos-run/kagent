package auth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	authimpl "github.com/kagent-dev/kagent/go/core/internal/httpserver/auth"
	"github.com/kagent-dev/kagent/go/core/internal/jwttest"
	pkgauth "github.com/kagent-dev/kagent/go/core/pkg/auth"
)

const oidcAudience = "oauth2-proxy"

func TestVerifiedProxyAuthenticator(t *testing.T) {
	issuer := jwttest.New(t)
	verifier, err := authimpl.NewOIDCVerifier(t.Context(), issuer.URL, issuer.CAFile, []string{oidcAudience})
	require.NoError(t, err)
	authenticator := authimpl.NewVerifiedProxyAuthenticator("", verifier)

	t.Run("Given a token the issuer signed, when a caller presents it, assert that its groups reach the principal", func(t *testing.T) {
		session, err := authenticate(t.Context(), authenticator, issuer.Token(t, userClaims(issuer.URL)))
		require.NoError(t, err)
		require.Equal(t, pkgauth.PrincipalID("trusted-proxy:"+issuer.URL, "user"), session.Principal().ID)
		require.Equal(t, []any{"/projects/team-a/roles/owner"}, session.Principal().Claims["groups"])
	})

	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	scenarios := []struct {
		name  string
		token func() string
	}{
		{
			name: "Given a token signed by another key under the issuer's key ID, when a caller presents it, assert that it is rejected",
			token: func() string {
				token := jwt.NewWithClaims(jwt.SigningMethodES256, userClaims(issuer.URL))
				token.Header["kid"] = "test-key"
				raw, err := token.SignedString(otherKey)
				require.NoError(t, err)
				return raw
			},
		},
		{
			name: "Given a token from another issuer, when a caller presents it, assert that it is rejected",
			token: func() string {
				return issuer.Token(t, userClaims("https://other.example.com"))
			},
		},
		{
			name: "Given a token for another audience, when a caller presents it, assert that it is rejected",
			token: func() string {
				claims := userClaims(issuer.URL)
				claims["aud"] = "other-client"
				return issuer.Token(t, claims)
			},
		},
		{
			name: "Given an expired token, when a caller presents it, assert that it is rejected",
			token: func() string {
				claims := userClaims(issuer.URL)
				claims["exp"] = time.Now().Add(-time.Hour).Unix()
				return issuer.Token(t, claims)
			},
		},
		{
			name: "Given a token without an expiry, when a caller presents it, assert that it is rejected",
			token: func() string {
				claims := userClaims(issuer.URL)
				delete(claims, "exp")
				return issuer.Token(t, claims)
			},
		},
		{
			name: "Given an unsigned token that claims an admin group, when a caller presents it, assert that it is rejected",
			token: func() string {
				claims := userClaims(issuer.URL)
				claims["groups"] = []string{"/platform/owners"}
				return createTestJWT(claims)
			},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			_, err := authenticate(t.Context(), authenticator, scenario.token())
			require.ErrorIs(t, err, authimpl.ErrUnauthenticated)
		})
	}
}

func TestNewOIDCVerifierRejectsUntrustedIssuers(t *testing.T) {
	issuer := jwttest.New(t)

	t.Run("Given an issuer with a private CA, when the CA file is not given, assert that discovery fails", func(t *testing.T) {
		_, err := authimpl.NewOIDCVerifier(t.Context(), issuer.URL, "", []string{oidcAudience})
		require.Error(t, err)
	})

	t.Run("Given an HTTP issuer, when a verifier is made, assert that it is refused", func(t *testing.T) {
		_, err := authimpl.NewOIDCVerifier(t.Context(), "http://id.example.com", "", []string{oidcAudience})
		require.Error(t, err)
	})

	t.Run("Given no audience, when a verifier is made, assert that it is refused", func(t *testing.T) {
		_, err := authimpl.NewOIDCVerifier(t.Context(), issuer.URL, issuer.CAFile, nil)
		require.Error(t, err)
	})
}

func userClaims(issuer string) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss": issuer, "aud": oidcAudience, "sub": "user",
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(),
		"groups": []string{"/projects/team-a/roles/owner"},
	}
}

func authenticate(ctx context.Context, authenticator *authimpl.ProxyAuthenticator, token string) (pkgauth.Session, error) {
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+token)
	return authenticator.Authenticate(ctx, headers, url.Values{})
}
