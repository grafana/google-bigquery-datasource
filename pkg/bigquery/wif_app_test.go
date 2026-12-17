package bigquery

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The token chain itself (client credentials grant, STS, impersonation, caching)
// is tested in grafana-google-sdk-go. These tests cover how this plugin reads the
// settings and wires the provider in.

const testWIFPoolProvider = "projects/1/locations/global/workloadIdentityPools/p/providers/prov"

func TestLoadSettingsWIFApplicationMode(t *testing.T) {
	jsonData := func(authType string) []byte {
		return []byte(`{"authenticationType": "` + authType + `", "wifIdentityMode": "application", "oauthPassThru": true,
			"defaultProject": "p1", "workloadIdentityPoolProvider": "` + testWIFPoolProvider + `",
			"wifServiceAccountEmail": "sa@p1.iam.gserviceaccount.com", "wifIdpTokenUrl": "https://idp.example/token",
			"wifIdpClientId": "cid", "wifIdpScopes": ["api://app/.default"]}`)
	}
	// Both spellings resolve to the same application-identity configuration.
	for _, authType := range []string{tokenprovider.AuthTypeWIF, tokenprovider.AuthTypeWIFApp} {
		settings, err := loadSettings(&backend.DataSourceInstanceSettings{
			JSONData:                jsonData(authType),
			DecryptedSecureJSONData: map[string]string{tokenprovider.WIFAppClientSecretKey: "shh"},
		})
		require.NoError(t, err, authType)
		assert.Equal(t, tokenprovider.AuthTypeWIFApp, settings.AuthenticationType)
		assert.False(t, settings.OAuthPassthroughEnabled, "application identity must not forward the caller's token")
		assert.Equal(t, testWIFPoolProvider, settings.WorkloadIdentityPoolProvider)
		assert.Equal(t, "sa@p1.iam.gserviceaccount.com", settings.WifServiceAccountEmail)
		assert.Equal(t, "https://idp.example/token", settings.WifIdpTokenURL)
		assert.Equal(t, "cid", settings.WifIdpClientID)
		assert.Equal(t, []string{"api://app/.default"}, settings.WifIdpScopes)
		assert.Equal(t, "shh", settings.WifIdpClientSecret)
	}

	t.Run("user mode is unchanged", func(t *testing.T) {
		settings, err := loadSettings(&backend.DataSourceInstanceSettings{
			JSONData:                []byte(`{"authenticationType": "workloadIdentityFederation", "oauthPassThru": true, "workloadIdentityPoolProvider": "` + testWIFPoolProvider + `"}`),
			DecryptedSecureJSONData: map[string]string{tokenprovider.WIFAppClientSecretKey: "shh"},
		})
		require.NoError(t, err)
		assert.Equal(t, tokenprovider.AuthTypeWIF, settings.AuthenticationType)
		assert.True(t, settings.OAuthPassthroughEnabled)
		assert.Empty(t, settings.WifIdpClientSecret)
	})
}

func TestNewHTTPClientWIFApplicationMode(t *testing.T) {
	settings := func(tokenURL string) types.BigQuerySettings {
		return types.BigQuerySettings{
			DatasourceId:                 1,
			Updated:                      time.Now(),
			DefaultProject:               "p1",
			AuthenticationType:           tokenprovider.AuthTypeWIFApp,
			WorkloadIdentityPoolProvider: testWIFPoolProvider,
			WifIdpTokenURL:               tokenURL,
			WifIdpClientID:               "id",
			WifIdpClientSecret:           "secret",
			WifIdpScopes:                 []string{"scope"},
		}
	}

	t.Run("reports invalid configuration", func(t *testing.T) {
		client, err := newHTTPClient(settings("not-a-url"), httpclient.Options{Header: make(http.Header)}, bigQueryRoute)
		assert.Nil(t, client)
		require.Error(t, err)
		assert.True(t, backend.IsDownstreamError(err), "a settings problem is the user's to fix")
		assert.Contains(t, err.Error(), "Workload Identity Federation (application) is not configured correctly")
		assert.Contains(t, err.Error(), "wifIdpTokenUrl")
	})

	t.Run("gets the token from the identity provider without the data source's middlewares", func(t *testing.T) {
		idpHeaders := make(chan http.Header, 4)
		idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			idpHeaders <- r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		defer idp.Close()

		// Options as HTTPClientOptions returns them: Middlewares is nil, and the
		// data source's custom headers and basic auth credentials are in Header and
		// BasicAuth, for the default middlewares to add to Google API requests.
		opts := httpclient.Options{
			Header:    http.Header{"X-Custom-Header": []string{"for-google-apis"}},
			BasicAuth: &httpclient.BasicAuthOptions{User: "ds-user", Password: "ds-password"},
			// Trust the test server's certificate. The token client keeps the data
			// source's TLS settings, which is what this hook stands in for.
			ConfigureTLSConfig: func(_ httpclient.Options, c *tls.Config) { c.InsecureSkipVerify = true }, //nolint:gosec
		}

		client, err := newHTTPClient(settings(idp.URL), opts, bigQueryRoute)
		require.NoError(t, err)
		_, err = client.Get("https://bigquery.invalid/bigquery/v2/projects/p1/datasets")
		require.Error(t, err)

		var tokenErr *tokenprovider.TokenRetrievalError
		require.True(t, errors.As(err, &tokenErr), "the identity provider should have been called: %v", err)
		assert.Contains(t, err.Error(), "identity provider")
		// oauth2 tries the client ID and secret in an Authorization header first,
		// then in the body, so the identity provider is called more than once.
		close(idpHeaders)
		calls := 0
		for got := range idpHeaders {
			calls++
			assert.Empty(t, got.Get("X-Custom-Header"), "data source headers must not be sent to the identity provider")
			if user, _, ok := (&http.Request{Header: got}).BasicAuth(); ok {
				assert.NotEqual(t, "ds-user", user, "only the identity provider client ID may be sent as basic auth")
			}
		}
		assert.Positive(t, calls)
	})
}
