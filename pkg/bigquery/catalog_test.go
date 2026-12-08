package bigquery

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/utils"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/sqlds/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/dataplex/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func TestSearchCatalogResource(t *testing.T) {
	var searchCalls []string
	var schemaCalls []string
	var datasetCalls []string
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Host {
		case "dataplex.googleapis.com":
			assert.Equal(t, http.MethodPost, req.Method)
			assert.Equal(t, "/v1/projects/catalog-project/locations/global:searchEntries", req.URL.Path)
			assert.Zero(t, req.ContentLength)
			query := req.URL.Query()
			assert.Equal(t, "customer churn system=bigquery (type=dataset OR type=table OR type=view) projectid:(catalog-project|shared-project)", query.Get("query"))
			assert.Equal(t, "true", query.Get("semanticSearch"))
			assert.Equal(t, "relevance", query.Get("orderBy"))
			assert.Equal(t, "50", query.Get("pageSize"))
			assert.Empty(t, query.Get("scope"))
			assert.Empty(t, query.Get("contexts"))

			pageToken := query.Get("pageToken")
			searchCalls = append(searchCalls, pageToken)
			topHit := catalogTestEntry("catalog-project", "analytics", "churn_scores")
			switch pageToken {
			case "":
				malformed := catalogTestEntry("catalog-project", "analytics", "fake")
				malformed.DataplexEntry.Name = "projects/123/locations/us/entryGroups/custom/entries/fake"
				malformed.DataplexEntry.FullyQualifiedName = "bigquery:catalog-project.analytics.fake"
				require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
					Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{
						catalogTestEntry("catalog-project-other", "analytics", "outside"),
						malformed,
						catalogTestEntry("catalog-project", "analytics", ""),
						topHit,
					},
					NextPageToken: "second",
					TotalSize:     999,
				}))
			case "second":
				history := catalogTestEntry("catalog-project", "sales", "churn_history")
				history.DataplexEntry.EntrySource.Description = ""
				require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
					Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{
						topHit,
						catalogTestEntry("shared-project", "private", ""),
						catalogTestEntry("shared-project", "private", "outside"),
						catalogTestEntry("shared-project", "shared", "retention_view"),
						history,
						catalogTestEntry("catalog-project", "sales", "churn_archive"),
						catalogTestEntry("catalog-project", "sales", "churn_other"),
						catalogTestEntry("catalog-project", "sales", "churn_snapshot"),
					},
					NextPageToken: "third",
				}))
			default:
				t.Fatalf("unexpected page token %q", pageToken)
			}
		case "bigquery.googleapis.com":
			assert.Equal(t, http.MethodGet, req.Method)
			if req.URL.Query().Get("datasetView") == "METADATA" {
				datasetCalls = append(datasetCalls, req.URL.Path)
				if req.URL.Path == "/bigquery/v2/projects/shared-project/datasets/shared" {
					rw.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(rw, `{"error":{"code":403,"message":"metadata unavailable"}}`)
					return
				}
				_, _ = fmt.Fprint(rw, `{"description":"Historical sales and churn"}`)
				return
			}
			schemaCalls = append(schemaCalls, req.URL.Path)
			if req.URL.Path == "/bigquery/v2/projects/shared-project/datasets/shared/tables/retention_view" {
				rw.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(rw, `{"error":{"code":403,"message":"metadata unavailable"}}`)
				return
			}
			_, _ = fmt.Fprint(rw, `{"type":"VIEW","description":"BigQuery description","schema":{"fields":[{"name":"customer_id","type":"STRING","description":"Stable billing identifier"},{"name":"subscription","type":"RECORD","fields":[{"name":"ended_at","type":"TIMESTAMP","description":"When the paid subscription ended"}]}]}}`)
		default:
			t.Fatalf("unexpected request to %s", req.URL.Host)
		}
	})

	settings := catalogTestSettings(`"additionalAllowedDatasets": "shared-project.shared",`)
	res := callCatalogResource(t, ctx, settings, http.MethodPost, `{"query":" customer churn ","limit":7}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	require.NotContains(t, string(res.Body), "totalSize")
	require.NotContains(t, string(res.Body), "nextPageToken")

	var result SearchCatalogResponse
	require.NoError(t, json.Unmarshal(res.Body, &result))
	require.Len(t, result.Results, 7)
	assert.Equal(t, []string{"", "second"}, searchCalls)
	assert.Equal(t, []string{
		"/bigquery/v2/projects/catalog-project/datasets/analytics/tables/churn_scores",
		"/bigquery/v2/projects/shared-project/datasets/shared/tables/retention_view",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_history",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_archive",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_other",
	}, schemaCalls)
	assert.Equal(t, []string{
		"/bigquery/v2/projects/shared-project/datasets/shared",
		"/bigquery/v2/projects/catalog-project/datasets/sales",
	}, datasetCalls)
	assert.False(t, result.Incomplete)
	assert.Equal(t, "dataset", result.Results[0].Kind)
	assert.Equal(t, "catalog-project.analytics", result.Results[0].Name)
	assert.Equal(t, "US", result.Results[0].Location)
	assert.Equal(t, "Catalog description", result.Results[0].Description)
	assert.Empty(t, result.Results[0].SchemaStatus)
	table := result.Results[1]
	assert.Equal(t, "table", table.Kind)
	assert.Equal(t, "catalog-project.analytics.churn_scores", table.Name)
	assert.EqualValues(t, "VIEW", table.TableType)
	assert.Equal(t, "Catalog description", table.Description)
	assert.Equal(t, "Catalog description", table.DatasetDescription)
	assert.Equal(t, "available", table.SchemaStatus)
	require.Len(t, table.Schema, 2)
	assert.Equal(t, "customer_id", table.Schema[0].Name)
	assert.Equal(t, "Stable billing identifier", table.Schema[0].Description)
	require.Len(t, table.Schema[1].Schema, 1)
	assert.Equal(t, "When the paid subscription ended", table.Schema[1].Schema[0].Description)
	assert.Equal(t, "shared-project.shared.retention_view", result.Results[2].Name)
	assert.Equal(t, "unavailable", result.Results[2].SchemaStatus)
	assert.Empty(t, result.Results[2].DatasetDescription)
	assert.Equal(t, "catalog-project.sales.churn_history", result.Results[3].Name)
	assert.Equal(t, "available", result.Results[3].SchemaStatus)
	assert.Equal(t, "BigQuery description", result.Results[3].Description)
	assert.Equal(t, "catalog-project.sales.churn_snapshot", result.Results[6].Name)
	assert.Equal(t, "not_fetched", result.Results[6].SchemaStatus)
	assert.Equal(t, "Historical sales and churn", result.Results[6].DatasetDescription)
}

func TestSearchCatalogResultLimits(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		results := make([]*dataplex.GoogleCloudDataplexV1SearchEntriesResult, 21)
		for i := range results {
			results[i] = catalogTestEntry("catalog-project", fmt.Sprintf("dataset_%d", i), "")
		}
		require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{Results: results}))
	})
	settings := catalogTestSettings("")
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"query":"customer churn"}`, 5},
		{`{"query":"customer churn","limit":20}`, 20},
	} {
		res := callCatalogResource(t, ctx, settings, http.MethodPost, tc.body)
		require.Equal(t, http.StatusOK, res.Status, string(res.Body))
		var result SearchCatalogResponse
		require.NoError(t, json.Unmarshal(res.Body, &result))
		assert.Len(t, result.Results, tc.want)
	}
}

func TestSearchCatalogDatasetDescription(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		assert.Equal(t, "description:subscriptions type=dataset system=bigquery (type=dataset OR type=table OR type=view)", req.URL.Query().Get("query"))
		hit := catalogTestEntry("catalog-project", "retention", "")
		hit.DataplexEntry.EntrySource.Description = "Tracks canceled subscriptions."
		require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
			Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{hit},
		}))
	})
	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"description:subscriptions type=dataset"}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.JSONEq(t, `{"results":[{"name":"catalog-project.retention","kind":"dataset","project":"catalog-project","dataset":"retention","location":"US","description":"Tracks canceled subscriptions."}]}`, string(res.Body))
}

func TestSearchCatalogBoundsFilteredPages(t *testing.T) {
	calls := 0
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		calls++
		assert.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		assert.Equal(t, "projects/catalog-project", req.URL.Query().Get("scope"))
		require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
			Results:       []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{catalogTestEntry("other-project", "analytics", "outside")},
			NextPageToken: fmt.Sprintf("page-%d", calls),
		}))
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn"}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.Equal(t, maxCatalogSearchPages, calls)
	assert.JSONEq(t, `{"results":[],"incomplete":true}`, string(res.Body))
}

func TestSearchCatalogResourceInvalidRequests(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(http.ResponseWriter, *http.Request) {
		t.Fatal("invalid catalog request reached Dataplex")
	})
	settings := catalogTestSettings("")
	for _, tc := range []struct {
		method string
		body   string
		status int
	}{
		{http.MethodGet, `{"query":"churn"}`, http.StatusMethodNotAllowed},
		{http.MethodPost, "", http.StatusBadRequest},
		{http.MethodPost, `{"query":`, http.StatusBadRequest},
		{http.MethodPost, `{"query":" "}`, http.StatusBadRequest},
		{http.MethodPost, `{"query":"churn","limit":21}`, http.StatusBadRequest},
	} {
		res := callCatalogResource(t, ctx, settings, tc.method, tc.body)
		assert.Equal(t, tc.status, res.Status, "%s %s: %s", tc.method, tc.body, res.Body)
	}
}

func TestSearchCatalogResourceGoogleErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		details string
		reason  string
		service string
	}{
		{
			name:   "missing credentials",
			status: http.StatusUnauthorized,
			reason: "authentication_required",
		},
		{
			name:   "insufficient scope",
			status: http.StatusForbidden,
			details: `[
				{"@type":"type.googleapis.com/google.rpc.Help"},
				{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"googleapis.com","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}
			]`,
			reason: "insufficient_scope",
		},
		{
			name:    "Dataplex API disabled",
			status:  http.StatusForbidden,
			details: `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"googleapis.com","reason":"SERVICE_DISABLED"}]`,
			reason:  "api_disabled",
		},
		{
			name:   "Google identifies a dependent API",
			status: http.StatusForbidden,
			details: `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"googleapis.com",
				"reason":"SERVICE_DISABLED","metadata":{"service":"iamcredentials.googleapis.com"}}]`,
			reason:  "api_disabled",
			service: "iamcredentials.googleapis.com",
		},
		{
			name:    "catalog IAM permission denied",
			status:  http.StatusForbidden,
			details: `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"googleapis.com","reason":"IAM_PERMISSION_DENIED"}]`,
			reason:  "permission_denied",
		},
		{
			name:   "unclassified forbidden response",
			status: http.StatusForbidden,
			reason: "permission_denied",
		},
		{
			name:   "transient service error",
			status: http.StatusServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const message = "Dataplex request failed."
			ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
				assert.Equal(t, "dataplex.googleapis.com", req.URL.Host)
				googleError := map[string]any{"code": tc.status, "message": message}
				if tc.details != "" {
					googleError["details"] = json.RawMessage(tc.details)
				}
				rw.WriteHeader(tc.status)
				require.NoError(t, json.NewEncoder(rw).Encode(map[string]any{"error": googleError}))
			})

			res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn"}`)
			require.Equal(t, tc.status, res.Status, string(res.Body))
			assert.Equal(t, []string{"application/json"}, res.Headers["Content-Type"])
			var response utils.ErrorResponse
			require.NoError(t, json.Unmarshal(res.Body, &response))
			assert.Equal(t, tc.reason, response.Reason)
			wantService := tc.service
			if wantService == "" {
				wantService = "dataplex.googleapis.com"
			}
			assert.Equal(t, wantService, response.Service)
			assert.Equal(t, tc.status, response.Code)
			assert.Equal(t, message, response.Error)
			assert.Equal(t, "Google API error: "+message, response.Message)
			if tc.reason == "" {
				assert.NotContains(t, string(res.Body), `"reason"`)
			}
		})
	}
}

func TestSearchCatalogResourceTokenErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		service string
	}{
		{
			name:   "untyped impersonation error",
			err:    errors.New("impersonate: status code 403: permission denied"),
			status: http.StatusInternalServerError,
		},
		{
			name:    "GCE metadata token error",
			err:     &metadata.Error{Code: http.StatusForbidden, Message: "metadata access denied"},
			status:  http.StatusForbidden,
			service: "metadata.google.internal",
		},
		{
			name: "typed OAuth token error",
			err: &oauth2.RetrieveError{
				ErrorCode: "invalid_grant",
				Response: &http.Response{
					StatusCode: http.StatusBadRequest,
					Request:    &http.Request{URL: &url.URL{Scheme: "https", Host: "oauth2.googleapis.com", Path: "/token"}},
				},
			},
			status:  http.StatusBadRequest,
			service: "oauth2.googleapis.com",
		},
		{
			name: "typed Google API token error",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied by the token endpoint",
				Details: []any{map[string]any{
					"@type":    "type.googleapis.com/google.rpc.ErrorInfo",
					"domain":   "googleapis.com",
					"reason":   "IAM_PERMISSION_DENIED",
					"metadata": map[string]any{"service": "iamcredentials.googleapis.com"},
				}},
			},
			status:  http.StatusForbidden,
			service: "iamcredentials.googleapis.com",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := newAccessTokenProvider(testTokenProvider(func(context.Context) (string, error) {
				return "", tc.err
			}))
			doNotSend := httpclient.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("unexpected request to %s", req.URL.Host)
			})
			client := &http.Client{Transport: tokenprovider.AuthMiddleware(provider).CreateMiddleware(httpclient.Options{}, doNotSend)}
			settings := catalogTestSettings("")
			settings.JSONData = []byte(`{"authenticationType":"gce","defaultProject":"catalog-project"}`)
			instance := newCatalogTestDatasource(t, t.Context(), settings)
			ds := instance.Completable.(*BigQueryDatasource)
			var err error
			ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client))
			require.NoError(t, err)

			res := requestCatalog(t, t.Context(), instance, settings, http.MethodPost, `{"query":"churn"}`)
			require.Equal(t, tc.status, res.Status, string(res.Body))
			var response utils.ErrorResponse
			require.NoError(t, json.Unmarshal(res.Body, &response))
			assert.Equal(t, tc.status, response.Code)
			assert.Equal(t, "credential_acquisition_failed", response.Reason)
			assert.Equal(t, tc.service, response.Service)
			assert.Equal(t, "Could not acquire a Google Cloud access token", response.Error)
		})
	}
}

func TestSearchCatalogResolvesDefaultGCEProjectWithoutAcquiringToken(t *testing.T) {
	var tokenRequests atomic.Int32
	tokenEndpoint := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		tokenRequests.Add(1)
		rw.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(tokenEndpoint.Close)
	credentials, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "inferred-project",
		"client_email": "test@example.test",
		"private_key":  testJWTPrivateKey(t),
		"token_uri":    tokenEndpoint.URL,
	})
	require.NoError(t, err)
	credentialsFile := filepath.Join(t.TempDir(), "adc.json")
	require.NoError(t, os.WriteFile(credentialsFile, credentials, 0600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentialsFile)

	settings := catalogTestSettings("")
	settings.JSONData = []byte(`{"authenticationType":"gce"}`)
	instance := newCatalogTestDatasource(t, t.Context(), settings)
	require.Zero(t, tokenRequests.Load(), "cold datasource initialization should only read the ADC project ID")
	ds := instance.Completable.(*BigQueryDatasource)
	client := &http.Client{Transport: catalogTestRoundTripper(func(rw http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "/v1/projects/inferred-project/locations/global:searchEntries", req.URL.Path)
		_, _ = fmt.Fprint(rw, `{}`)
	})}
	ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client))
	require.NoError(t, err)

	res := requestCatalog(t, t.Context(), instance, settings, http.MethodPost, `{"query":"churn"}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.JSONEq(t, `{"results":[]}`, string(res.Body))
	assert.Zero(t, tokenRequests.Load())
}

func TestSearchCatalogResourceProjectEnumeration(t *testing.T) {
	for _, tc := range []struct {
		name           string
		firstPage      string
		failedPageCode int
		failedPageBody string
		wantStatus     int
	}{
		{
			name:           "searches verified projects after a later page fails",
			firstPage:      `{"projects":[{"projectId":"verified-project"}],"nextPageToken":"second"}`,
			failedPageCode: http.StatusServiceUnavailable,
			failedPageBody: `{"error":{"message":"Please retry"}}`,
			wantStatus:     http.StatusOK,
		},
		{
			name:           "preserves the Resource Manager error when no projects were verified",
			failedPageCode: http.StatusForbidden,
			failedPageBody: `{"error":{"message":"Resource Manager API disabled","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"googleapis.com","reason":"SERVICE_DISABLED"}]}}`,
			wantStatus:     http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: catalogTestRoundTripper(func(rw http.ResponseWriter, req *http.Request) {
				switch req.URL.Host {
				case "cloudresourcemanager.googleapis.com":
					if tc.firstPage != "" && req.URL.Query().Get("pageToken") == "" {
						_, _ = fmt.Fprint(rw, tc.firstPage)
						return
					}
					rw.WriteHeader(tc.failedPageCode)
					_, _ = fmt.Fprint(rw, tc.failedPageBody)
				case "dataplex.googleapis.com":
					require.Equal(t, http.StatusOK, tc.wantStatus, "search requires verified projects or allowed datasets")
					assert.Equal(t, "projects/verified-project", req.URL.Query().Get("scope"))
					require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
						Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{
							catalogTestEntry("unverified-project", "analytics", ""),
							catalogTestEntry("verified-project", "analytics", ""),
						},
					}))
				default:
					t.Fatalf("unexpected request to %s", req.URL.Host)
				}
			})}
			settings := catalogTestSettings("")
			settings.JSONData = []byte(`{"authenticationType":"gce","defaultProject":"catalog-project","restrictToAccessibleDatasets":true}`)
			instance := newCatalogTestDatasource(t, t.Context(), settings)
			ds := instance.Completable.(*BigQueryDatasource)
			rmService, err := cloudresourcemanager.NewService(t.Context(), option.WithHTTPClient(client))
			require.NoError(t, err)
			ds.resourceManagerServices[settings.UID] = rmService
			ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client))
			require.NoError(t, err)

			res := requestCatalog(t, t.Context(), instance, settings, http.MethodPost, `{"query":"churn"}`)
			require.Equal(t, tc.wantStatus, res.Status, string(res.Body))
			if res.Status == http.StatusOK {
				var result SearchCatalogResponse
				require.NoError(t, json.Unmarshal(res.Body, &result))
				assert.True(t, result.Incomplete)
				require.Len(t, result.Results, 1)
				assert.Equal(t, "verified-project.analytics", result.Results[0].Name)
			} else {
				var response utils.ErrorResponse
				require.NoError(t, json.Unmarshal(res.Body, &response))
				assert.Equal(t, http.StatusForbidden, response.Code)
				assert.Equal(t, "api_disabled", response.Reason)
				assert.Equal(t, "cloudresourcemanager.googleapis.com", response.Service)
				assert.Equal(t, "Resource Manager API disabled", response.Error)
			}
		})
	}
}

func TestSearchCatalogSeparatesBigQueryHeadersAndForwardsCallerIdentity(t *testing.T) {
	const gatewayCredential = "test gateway credential"
	const gatewayCookie = "gateway_session=test-cookie"
	const idToken = "test-id-token"
	settings := catalogTestSettings(`
		"httpHeaderName1":"X-Private-Gateway",
		"serviceEndpoint":"https://gateway.example.test/bigquery/v2/",`)
	settings.DecryptedSecureJSONData = map[string]string{"httpHeaderValue1": gatewayCredential}
	instance := newCatalogTestDatasource(t, t.Context(), settings)
	ds := instance.Completable.(*BigQueryDatasource)
	bqSettings, err := loadSettings(&settings)
	require.NoError(t, err)
	opts, err := settings.HTTPClientOptions(t.Context())
	require.NoError(t, err)
	client, err := newHTTPClient(bqSettings, opts, dataplexRoute)
	require.NoError(t, err)
	var debugLog bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&debugLog, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client), option.WithLogger(logger))
	require.NoError(t, err)
	authorizations := make(map[string][]string)
	transport := catalogTestRoundTripper(func(rw http.ResponseWriter, req *http.Request) {
		key := req.URL.Host + req.URL.Path
		authorizations[key] = append(authorizations[key], req.Header.Get(backend.OAuthIdentityTokenHeaderName))
		switch {
		case req.URL.Host == "dataplex.googleapis.com":
			assert.Empty(t, req.Header.Values("X-Private-Gateway"))
			assert.Empty(t, req.Header.Values(backend.CookiesHeaderName))
			assert.Empty(t, req.Header.Values(backend.OAuthIdentityIDTokenHeaderName))
			require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
				Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{catalogTestEntry("catalog-project", "analytics", "churn_scores")},
			}))
		case req.URL.Query().Get("datasetView") == "METADATA":
			assert.Equal(t, gatewayCredential, req.Header.Get("X-Private-Gateway"))
			assert.Equal(t, gatewayCookie, req.Header.Get(backend.CookiesHeaderName))
			_, _ = fmt.Fprint(rw, `{"description":"Analytics dataset"}`)
		default:
			assert.Equal(t, gatewayCredential, req.Header.Get("X-Private-Gateway"))
			assert.Equal(t, gatewayCookie, req.Header.Get(backend.CookiesHeaderName))
			_, _ = fmt.Fprint(rw, `{"type":"TABLE","schema":{"fields":[{"name":"customer_id","type":"STRING"}]}}`)
		}
	})
	callers := []string{"Bearer test-user-one", "Bearer test-user-two"}
	for _, authorization := range callers {
		headers := http.Header{
			backend.OAuthIdentityTokenHeaderName:   {authorization},
			backend.CookiesHeaderName:              {gatewayCookie},
			backend.OAuthIdentityIDTokenHeaderName: {idToken},
		}
		// Model the SDK's request-scoped header forwarding with test credentials.
		ctx := httpclient.WithContextualMiddleware(t.Context(), httpclient.MiddlewareFunc(func(opts httpclient.Options, _ http.RoundTripper) http.RoundTripper {
			return httpclient.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if opts.ForwardHTTPHeaders {
					for key, values := range headers {
						if req.Header.Get(key) == "" {
							for _, value := range values {
								req.Header.Add(key, value)
							}
						}
					}
				}
				return transport.RoundTrip(req)
			})
		}))
		res := sendCatalogRequest(t, ctx, instance, &backend.CallResourceRequest{
			PluginContext: backend.PluginContext{DataSourceInstanceSettings: &settings},
			Path:          "search_catalog",
			Method:        http.MethodPost,
			Headers:       headers,
			Body:          []byte(`{"query":"churn"}`),
		})
		require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	}
	assert.Equal(t, map[string][]string{
		"dataplex.googleapis.com/v1/projects/catalog-project/locations/global:searchEntries":               callers,
		"gateway.example.test/bigquery/v2/projects/catalog-project/datasets/analytics":                     callers,
		"gateway.example.test/bigquery/v2/projects/catalog-project/datasets/analytics/tables/churn_scores": callers,
	}, authorizations)
	assert.Contains(t, debugLog.String(), "api request")
	for _, authorization := range callers {
		assert.NotContains(t, debugLog.String(), authorization)
	}
}

func TestSearchCatalogPreservesHitsAfterEnrichmentTimeout(t *testing.T) {
	var parentDeadline time.Time
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Host == "dataplex.googleapis.com" {
			require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
				Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{
					catalogTestEntry("catalog-project", "analytics", "ready"),
					catalogTestEntry("catalog-project", "analytics", "retrying"),
					catalogTestEntry("catalog-project", "analytics", "later"),
				},
			}))
			return
		}

		deadline, ok := req.Context().Deadline()
		require.True(t, ok && deadline.Before(parentDeadline), "enrichment needs a deadline before the parent request")
		switch req.URL.Path {
		case "/bigquery/v2/projects/catalog-project/datasets/analytics/tables/ready":
			_, _ = fmt.Fprint(rw, `{"type":"TABLE","schema":{"fields":[{"name":"customer_id","type":"STRING"}]}}`)
		case "/bigquery/v2/projects/catalog-project/datasets/analytics":
			_, _ = fmt.Fprint(rw, `{"description":"Analytics dataset"}`)
		case "/bigquery/v2/projects/catalog-project/datasets/analytics/tables/retrying":
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(rw, `{"error":{"message":"Temporarily unavailable"}}`)
		default:
			t.Fatalf("unexpected metadata request to %s", req.URL.Path)
		}
	})
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	parentDeadline, _ = ctx.Deadline()

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn"}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	require.NoError(t, ctx.Err())
	var result SearchCatalogResponse
	require.NoError(t, json.Unmarshal(res.Body, &result))
	require.Len(t, result.Results, 3)
	assert.Equal(t, "ready", result.Results[0].Table)
	assert.Equal(t, "available", result.Results[0].SchemaStatus)
	assert.Equal(t, "retrying", result.Results[1].Table)
	assert.Equal(t, "unavailable", result.Results[1].SchemaStatus)
	assert.Equal(t, "later", result.Results[2].Table)
	assert.Equal(t, "not_fetched", result.Results[2].SchemaStatus)
	assert.Equal(t, "Analytics dataset", result.Results[2].DatasetDescription)
}

func TestSearchCatalogPreservesHitsWhenMetadataTokenRequestStalls(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	release := make(chan struct{})
	tokenEndpoint := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-req.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-release:
		case <-time.After(3 * time.Second):
			rw.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(tokenEndpoint.Close)
	t.Cleanup(func() { close(release) })

	settings := catalogTestSettings("")
	var err error
	settings.JSONData, err = json.Marshal(map[string]string{
		"authenticationType": "jwt",
		"defaultProject":     "catalog-project",
		"clientEmail":        "test@example.test",
		"tokenUri":           tokenEndpoint.URL,
	})
	require.NoError(t, err)
	settings.DecryptedSecureJSONData = map[string]string{"privateKey": testJWTPrivateKey(t)}
	instance := newCatalogTestDatasource(t, t.Context(), settings)
	ds := instance.Completable.(*BigQueryDatasource)
	client := &http.Client{Transport: catalogTestRoundTripper(func(rw http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
			Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{
				catalogTestEntry("catalog-project", "analytics", "first"),
				catalogTestEntry("catalog-project", "analytics", "second"),
			},
		}))
	})}
	ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res := requestCatalog(t, ctx, instance, settings, http.MethodPost, `{"query":"churn"}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	require.NoError(t, ctx.Err())
	var result SearchCatalogResponse
	require.NoError(t, json.Unmarshal(res.Body, &result))
	require.Len(t, result.Results, 2)
	assert.Equal(t, "first", result.Results[0].Table)
	assert.Equal(t, "unavailable", result.Results[0].SchemaStatus)
	assert.Equal(t, "second", result.Results[1].Table)
	assert.Equal(t, "not_fetched", result.Results[1].SchemaStatus)
	select {
	case <-started:
	default:
		t.Fatal("BigQuery did not attempt to acquire a token")
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("token request outlasted the enrichment deadline")
	}
}

func testJWTPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestSearchCatalogHonorsRequestCancellationDuringEnrichment(t *testing.T) {
	var cancel context.CancelFunc
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Host == "dataplex.googleapis.com" {
			require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
				Results: []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{catalogTestEntry("catalog-project", "analytics", "churn_scores")},
			}))
			return
		}
		cancel()
		rw.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	settings := catalogTestSettings("")
	ctx = backend.WithPluginContext(ctx, backend.PluginContext{DataSourceInstanceSettings: &settings})
	result, err := newBigQueryDatasource().SearchCatalog(ctx, SearchCatalogArgs{Query: "churn"}, "")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func catalogTestEntry(project, dataset, table string) *dataplex.GoogleCloudDataplexV1SearchEntriesResult {
	name := fmt.Sprintf("projects/123/locations/us/entryGroups/@bigquery/entries/bigquery.googleapis.com/projects/%s/datasets/%s", project, dataset)
	if table != "" {
		name += "/tables/" + table
	}
	return &dataplex.GoogleCloudDataplexV1SearchEntriesResult{
		DataplexEntry: &dataplex.GoogleCloudDataplexV1Entry{
			Name: name,
			EntrySource: &dataplex.GoogleCloudDataplexV1EntrySource{
				Location:    "US",
				Description: "Catalog description",
			},
		},
	}
}

func catalogTestSettings(fields string) backend.DataSourceInstanceSettings {
	return backend.DataSourceInstanceSettings{
		UID:  "catalog",
		Name: "BigQuery",
		Type: "grafana-bigquery-datasource",
		JSONData: []byte(`{` + fields + `
			"authenticationType": "forwardOAuthIdentity",
			"oauthPassThru": true,
			"defaultProject": "catalog-project",
			"restrictToAccessibleDatasets": true
		}`),
	}
}

func mockCatalogHTTP(t *testing.T, handler http.HandlerFunc) context.Context {
	return httpclient.WithContextualMiddleware(t.Context(), httpclient.MiddlewareFunc(func(_ httpclient.Options, _ http.RoundTripper) http.RoundTripper {
		return catalogTestRoundTripper(handler)
	}))
}

func catalogTestRoundTripper(handler http.HandlerFunc) http.RoundTripper {
	return httpclient.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rw := httptest.NewRecorder()
		rw.Header().Set("Content-Type", "application/json")
		handler(rw, req)
		return rw.Result(), nil
	})
}

func newCatalogTestDatasource(t *testing.T, ctx context.Context, settings backend.DataSourceInstanceSettings) *sqlds.SQLDatasource {
	t.Helper()
	instance, err := NewDatasource(ctx, settings)
	require.NoError(t, err)
	ds := instance.(*sqlds.SQLDatasource)
	t.Cleanup(ds.Dispose)
	return ds
}

func callCatalogResource(t *testing.T, ctx context.Context, settings backend.DataSourceInstanceSettings, method, body string) *backend.CallResourceResponse {
	t.Helper()
	return requestCatalog(t, ctx, newCatalogTestDatasource(t, ctx, settings), settings, method, body)
}

func requestCatalog(t *testing.T, ctx context.Context, handler backend.CallResourceHandler, settings backend.DataSourceInstanceSettings, method, body string) *backend.CallResourceResponse {
	t.Helper()
	return sendCatalogRequest(t, ctx, handler, &backend.CallResourceRequest{
		PluginContext: backend.PluginContext{DataSourceInstanceSettings: &settings},
		Path:          "search_catalog",
		Method:        method,
		Body:          []byte(body),
	})
}

func sendCatalogRequest(t *testing.T, ctx context.Context, handler backend.CallResourceHandler, request *backend.CallResourceRequest) *backend.CallResourceResponse {
	t.Helper()
	var response *backend.CallResourceResponse
	err := handler.CallResource(ctx, request, backend.CallResourceResponseSenderFunc(func(res *backend.CallResourceResponse) error {
		response = res
		return nil
	}))
	require.NoError(t, err)
	require.NotNil(t, response)
	return response
}
