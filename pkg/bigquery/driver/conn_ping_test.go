package driver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	bq "cloud.google.com/go/bigquery"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
)

type stubTokenProvider struct {
	token string
	err   error
}

func (p stubTokenProvider) GetAccessToken(context.Context) (string, error) {
	return p.token, p.err
}

// newPingConn returns a connection whose BigQuery client authenticates with
// provider and talks to handler.
func newPingConn(t *testing.T, authType string, provider tokenprovider.TokenProvider, handler http.HandlerFunc) *Conn {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	httpClient, err := httpclient.New(httpclient.Options{Middlewares: []httpclient.Middleware{tokenprovider.AuthMiddleware(provider)}})
	require.NoError(t, err)
	client, err := bq.NewClient(context.Background(), "p1", option.WithHTTPClient(httpClient), option.WithEndpoint(srv.URL))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	conn, err := NewConn(context.Background(), types.ConnectionSettings{AuthenticationType: authType, Project: "p1"}, client)
	require.NoError(t, err)
	return conn
}

func googleAPIError(code int, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":%q}}`, code, message)
	}
}

func TestPingWIFApplicationErrors(t *testing.T) {
	notCalled := func(t *testing.T) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			t.Error("BigQuery should not be called without a token")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}

	t.Run("describes a token error with the shared message", func(t *testing.T) {
		provider := stubTokenProvider{err: errors.New("fetching application token from identity provider: invalid_client")}
		err := newPingConn(t, tokenprovider.AuthTypeWIFApp, provider, notCalled(t)).Ping(context.Background())
		require.Error(t, err)
		assert.True(t, backend.IsDownstreamError(err))
		assert.Contains(t, err.Error(), "Workload Identity Federation (application) could not get a Google access token")
		assert.Contains(t, err.Error(), "invalid_client")
	})

	t.Run("describes a rejected token", func(t *testing.T) {
		err := newPingConn(t, tokenprovider.AuthTypeWIFApp, stubTokenProvider{token: "t"}, googleAPIError(401, "Request had invalid authentication credentials.")).
			Ping(context.Background())
		require.Error(t, err)
		assert.True(t, backend.IsDownstreamError(err))
		assert.Contains(t, err.Error(), "Google rejected the Workload Identity Federation (application) token")
		assert.Contains(t, err.Error(), tokenprovider.WIFAppUnauthorizedHint)
	})

	t.Run("names the BigQuery permissions on 403", func(t *testing.T) {
		err := newPingConn(t, tokenprovider.AuthTypeWIFApp, stubTokenProvider{token: "t"}, googleAPIError(403, "Access Denied")).
			Ping(context.Background())
		require.Error(t, err)
		assert.True(t, backend.IsDownstreamError(err))
		assert.Contains(t, err.Error(), "bigquery.jobs.create")
	})

	t.Run("leaves other auth types' token errors unchanged", func(t *testing.T) {
		provider := stubTokenProvider{err: errors.New("private key is invalid")}
		err := newPingConn(t, "jwt", provider, notCalled(t)).Ping(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "Workload Identity Federation")
		assert.Contains(t, err.Error(), "private key is invalid")
	})
}
