package bigquery

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testTokenProvider func(context.Context) (string, error)

func (p testTokenProvider) GetAccessToken(ctx context.Context) (string, error) {
	return p(ctx)
}

func TestAccessTokenProviderBoundsWaitForAnInFlightAcquisition(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	releaseProvider := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseProvider)
	provider := newAccessTokenProvider(testTokenProvider(func(context.Context) (string, error) {
		started <- struct{}{}
		<-release
		return "test-token", nil
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() {
		_, err := provider.GetAccessToken(firstCtx)
		firstDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first token acquisition did not start")
	}
	cancelFirst()
	select {
	case err := <-firstDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("canceled caller remained blocked on the token acquisition")
	}

	waitCtx, cancelWait := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelWait()
	_, err := provider.GetAccessToken(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, started, "another acquisition should not start before the first finishes")

	releaseProvider()
	token, err := provider.GetAccessToken(ctx)
	require.NoError(t, err)
	assert.Equal(t, "test-token", token)
}

func TestAccessTokenProviderCancelsTheJWTTokenRequest(t *testing.T) {
	arrived := make(chan struct{})
	requestCanceled := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server notices a closed connection only after the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		select {
		case <-r.Context().Done():
			close(requestCanceled)
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	provider := newAccessTokenProvider(tokenprovider.NewJwtAccessTokenProvider(tokenprovider.Config{
		RoutePath:      bigQueryRoute,
		Scopes:         routes[bigQueryRoute].scopes,
		JwtTokenConfig: &tokenprovider.JwtTokenConfig{Email: "test@example.com", URI: server.URL, PrivateKey: privateKey},
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	callerCtx, cancelCaller := context.WithCancel(ctx)
	defer cancelCaller()
	done := make(chan error, 1)
	go func() {
		_, err := provider.GetAccessToken(callerCtx)
		done <- err
	}()
	select {
	case <-arrived:
	case <-ctx.Done():
		t.Fatal("the token request did not reach the token server")
	}

	cancelCaller()
	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case <-requestCanceled:
	case <-ctx.Done():
		t.Fatal("the token request kept running after the caller canceled")
	}
}

func TestGetMiddleware(t *testing.T) {
	baseSettings := types.BigQuerySettings{
		DatasourceId:   1,
		Updated:        time.Now(),
		DefaultProject: "test-project",
		ClientEmail:    "test@example.com",
		PrivateKey:     "test-key",
		TokenUri:       "https://oauth2.googleapis.com/token",
	}

	t.Run("treats empty authentication type as jwt and validates datasource settings", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = ""

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.NotNil(t, middleware)
		assert.NoError(t, err)
	})

	t.Run("treats unsupported authentication type as jwt and validates datasource settings", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "unsupported-auth-type"

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.NotNil(t, middleware)
		assert.NoError(t, err)
	})

	t.Run("succeeds for valid gce authentication type", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "gce"

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.NotNil(t, middleware)
		assert.NoError(t, err)
	})

	t.Run("succeeds for valid jwt authentication type", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "jwt"

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.NotNil(t, middleware)
		assert.NoError(t, err)
	})

	t.Run("returns error when datasource settings are missing for jwt authentication", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "jwt"
		settings.ClientEmail = "" // Missing required field

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.Nil(t, middleware)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "datasource is missing authentication details")
	})

	t.Run("returns error when datasource settings are missing for empty authentication type", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = ""
		settings.DefaultProject = "" // Missing required field

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.Nil(t, middleware)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "datasource is missing authentication details")
	})

	t.Run("returns error when datasource settings are missing for unsupported authentication type", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "unsupported-type"
		settings.PrivateKey = "" // Missing required field

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.Nil(t, middleware)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "datasource is missing authentication details")
	})

	t.Run("returns error for forwardOAuthIdentity - no token provider middleware", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "forwardOAuthIdentity"

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.Nil(t, middleware)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not use a token provider middleware")
	})

	t.Run("returns error for workloadIdentityFederation - no token provider middleware", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "workloadIdentityFederation"

		middleware, err := getMiddleware(settings, bigQueryRoute, httpclient.Options{})

		assert.Nil(t, middleware)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not use a token provider middleware")
	})
}

func TestNewHTTPClient(t *testing.T) {
	baseSettings := types.BigQuerySettings{
		DatasourceId:   1,
		Updated:        time.Now(),
		DefaultProject: "test-project",
		ClientEmail:    "test@example.com",
		PrivateKey:     "test-key",
		TokenUri:       "https://oauth2.googleapis.com/token",
	}

	newOpts := func() httpclient.Options {
		return httpclient.Options{Header: make(http.Header)}
	}

	t.Run("forwardOAuthIdentity with oauthPassThru enabled returns a client", func(t *testing.T) {
		settings := baseSettings
		settings.AuthenticationType = "forwardOAuthIdentity"
		settings.OAuthPassthroughEnabled = true

		client, err := newHTTPClient(settings, newOpts(), bigQueryRoute)

		require.NoError(t, err)
		assert.NotNil(t, client)
	})

	t.Run("workloadIdentityFederation with pool provider returns a client", func(t *testing.T) {
		settings := baseSettings
		settings.OAuthPassthroughEnabled = true
		settings.AuthenticationType = "workloadIdentityFederation"
		settings.WorkloadIdentityPoolProvider = "projects/123/locations/global/workloadIdentityPools/pool/providers/provider"

		client, err := newHTTPClient(settings, newOpts(), bigQueryRoute)

		require.NoError(t, err)
		assert.NotNil(t, client)
	})

	t.Run("workloadIdentityFederation without pool provider returns error", func(t *testing.T) {
		settings := baseSettings
		settings.OAuthPassthroughEnabled = true
		settings.AuthenticationType = "workloadIdentityFederation"
		settings.WorkloadIdentityPoolProvider = ""

		client, err := newHTTPClient(settings, newOpts(), bigQueryRoute)

		assert.Nil(t, client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "workloadIdentityPoolProvider")
	})
}

// Data sources saved with Forward OAuth Identity plus Basic Auth or a custom
// Authorization header must keep getting a client that sends the configured
// credential.
func TestNewHTTPClientKeepsConfiguredCredentialsWhenForwardingOAuthIdentity(t *testing.T) {
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("Authorization")
	}))
	t.Cleanup(server.Close)

	for _, authenticationType := range []string{"forwardOAuthIdentity", "workloadIdentityFederation"} {
		t.Run(authenticationType, func(t *testing.T) {
			settings := types.BigQuerySettings{
				AuthenticationType:           authenticationType,
				OAuthPassthroughEnabled:      true,
				WorkloadIdentityPoolProvider: "projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
			}
			for _, tc := range []struct {
				name string
				opts func() httpclient.Options
				want string
			}{
				{
					name: "basic auth",
					opts: func() httpclient.Options {
						return httpclient.Options{
							Header:    make(http.Header),
							BasicAuth: &httpclient.BasicAuthOptions{User: "test-user", Password: "test-password"},
						}
					},
					want: "Basic " + base64.StdEncoding.EncodeToString([]byte("test-user:test-password")),
				},
				{
					name: "custom authorization header",
					opts: func() httpclient.Options {
						return httpclient.Options{Header: http.Header{"Authorization": {"Bearer test-credential"}}}
					},
					want: "Bearer test-credential",
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					for _, route := range []string{bigQueryRoute, resourceManagerRoute} {
						client, err := newHTTPClient(settings, tc.opts(), route)
						require.NoError(t, err, route)

						response, err := client.Get(server.URL)
						require.NoError(t, err, route)
						require.NoError(t, response.Body.Close())

						assert.Equal(t, tc.want, <-received, route)
					}
				})
			}
		})
	}
}
