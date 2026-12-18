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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"github.com/grafana/sqlds/v5"
	"github.com/grafana/sqlds/v5/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/dataplex/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const catalogTestSearchPath = "/v1/projects/catalog-project/locations/global:searchEntries"

func TestSearchCatalogMapsHitsToTheSharedContract(t *testing.T) {
	var searchCalls []string
	var schemaCalls []string
	var datasetCalls []string
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Host {
		case "dataplex.googleapis.com":
			assert.Equal(t, http.MethodPost, req.Method)
			assert.Equal(t, catalogTestSearchPath, req.URL.Path)
			assert.Zero(t, req.ContentLength)
			query := req.URL.Query()
			assert.Equal(t, "customer churn system=bigquery (type=dataset OR type=table OR type=view)", query.Get("query"))
			assert.Equal(t, "true", query.Get("semanticSearch"))
			assert.Equal(t, "relevance", query.Get("orderBy"))
			assert.Equal(t, "50", query.Get("pageSize"))
			assert.Equal(t, "projects/catalog-project", query.Get("scope"))
			assert.Contains(t, query.Get("fields"), "entryType")

			pageToken := query.Get("pageToken")
			searchCalls = append(searchCalls, pageToken)
			topHit := catalogTestEntry("catalog-project", "analytics", "churn_scores")
			switch pageToken {
			case "":
				malformed := catalogTestEntry("catalog-project", "analytics", "fake")
				malformed.DataplexEntry.Name = "projects/123/locations/us/entryGroups/custom/entries/fake"
				writeCatalogTestPage(t, rw, "second",
					catalogTestEntry("catalog-project-other", "analytics", "outside"),
					malformed,
					catalogTestEntry("catalog-project", "analytics", ""),
					topHit,
				)
			case "second":
				history := catalogTestEntry("catalog-project", "sales", "churn_history")
				history.DataplexEntry.EntrySource.Description = ""
				writeCatalogTestPage(t, rw, "third",
					topHit,
					// Only BigQuery metadata shows this is a view.
					catalogTestEntry("catalog-project", "sales", "churn_view"),
					history,
					catalogTestEntry("catalog-project", "sales", "churn_archive"),
					catalogTestEntry("catalog-project", "sales", "churn_other"),
					catalogTestEntry("catalog-project", "sales", "churn_snapshot"),
				)
			default:
				t.Fatalf("unexpected page token %q", pageToken)
			}
		case "bigquery.googleapis.com":
			assert.Equal(t, http.MethodGet, req.Method)
			if req.URL.Query().Get("datasetView") == "METADATA" {
				datasetCalls = append(datasetCalls, req.URL.Path)
				_, _ = fmt.Fprint(rw, `{"description":"Historical sales and churn"}`)
				return
			}
			schemaCalls = append(schemaCalls, req.URL.Path)
			switch req.URL.Path {
			case "/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_archive":
				rw.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(rw, `{"error":{"code":403,"message":"metadata unavailable"}}`)
			case "/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_view":
				_, _ = fmt.Fprint(rw, `{"type":"MATERIALIZED_VIEW","schema":{"fields":[{"name":"customer_id","type":"STRING"}]}}`)
			default:
				_, _ = fmt.Fprint(rw, `{"type":"TABLE","description":"BigQuery description","schema":{"fields":[
					{"name":"customer_id","type":"STRING","description":"Stable billing identifier"},
					{"name":"subscription","type":"RECORD","fields":[{"name":"ended_at","type":"TIMESTAMP","description":"When the paid subscription ended"}]},
					{"name":"tags","type":"STRING","mode":"REPEATED"}
				]}}`)
			}
		default:
			t.Fatalf("unexpected request to %s", req.URL.Host)
		}
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":" customer churn ","limit":7}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	require.NotContains(t, string(res.Body), "nextPageToken")

	result := decodeCatalogResponse(t, res)
	assert.Equal(t, "google-knowledge-catalog", result.Source)
	assert.Equal(t, catalog.RankingSemantic, result.Ranking)
	assert.False(t, result.Incomplete)
	assert.Equal(t, []string{"", "second"}, searchCalls)
	assert.Equal(t, []string{
		"/bigquery/v2/projects/catalog-project/datasets/analytics/tables/churn_scores",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_view",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_history",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_archive",
		"/bigquery/v2/projects/catalog-project/datasets/sales/tables/churn_other",
	}, schemaCalls)
	assert.Equal(t, []string{"/bigquery/v2/projects/catalog-project/datasets/sales"}, datasetCalls)

	require.Len(t, result.Results, 7)
	assert.Equal(t, catalog.Entry{
		Kind:        catalog.KindSchema,
		Name:        "catalog-project.analytics",
		Path:        []string{"catalog-project", "analytics"},
		Description: "Catalog description",
		Attributes:  map[string]string{"location": "US"},
	}, result.Results[0])
	assert.Equal(t, catalog.Entry{
		Kind:              catalog.KindTable,
		Name:              "catalog-project.analytics.churn_scores",
		Path:              []string{"catalog-project", "analytics", "churn_scores"},
		Description:       "Catalog description",
		ParentDescription: "Catalog description",
		Columns: []catalog.Column{
			{Name: "customer_id", Type: "STRING", Description: "Stable billing identifier"},
			{Name: "subscription", Type: "STRUCT", Fields: []catalog.Column{
				{Name: "ended_at", Type: "TIMESTAMP", Description: "When the paid subscription ended"},
			}},
			{Name: "tags", Type: "ARRAY<STRING>"},
		},
		ColumnsStatus: catalog.ColumnsAvailable,
		Attributes:    map[string]string{"location": "US", "tableType": "TABLE"},
	}, result.Results[1])

	view := result.Results[2]
	assert.Equal(t, "catalog-project.sales.churn_view", view.Name)
	assert.Equal(t, catalog.KindView, view.Kind)
	assert.Equal(t, "MATERIALIZED_VIEW", view.Attributes["tableType"])
	assert.Equal(t, "Historical sales and churn", view.ParentDescription)

	history := result.Results[3]
	assert.Equal(t, "catalog-project.sales.churn_history", history.Name)
	assert.Equal(t, "BigQuery description", history.Description, "falls back to the BigQuery description")
	assert.Equal(t, catalog.ColumnsAvailable, history.ColumnsStatus)

	archive := result.Results[4]
	assert.Equal(t, "catalog-project.sales.churn_archive", archive.Name)
	assert.Equal(t, catalog.ColumnsUnavailable, archive.ColumnsStatus)
	assert.Empty(t, archive.Columns)

	snapshot := result.Results[6]
	assert.Equal(t, "catalog-project.sales.churn_snapshot", snapshot.Name)
	assert.Equal(t, catalog.KindTable, snapshot.Kind)
	assert.Equal(t, catalog.ColumnsNotFetched, snapshot.ColumnsStatus)
	assert.Equal(t, "Historical sales and churn", snapshot.ParentDescription)
}

func TestSearchCatalogReportsViewsFromTheCatalogEntryType(t *testing.T) {
	// Fill the metadata budget so the view is reported from its catalog entry alone.
	ctx := mockCatalogHTTP(t, withCatalogTestMetadata(func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		results := make([]*dataplex.GoogleCloudDataplexV1SearchEntriesResult, 0, maxCatalogSchemas+1)
		for i := range maxCatalogSchemas {
			results = append(results, catalogTestEntry("catalog-project", "analytics", fmt.Sprintf("table_%d", i)))
		}
		writeCatalogTestPage(t, rw, "", append(results, catalogTestView("catalog-project", "analytics", "late_view"))...)
	}))

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn","limit":6}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))

	result := decodeCatalogResponse(t, res)
	require.Len(t, result.Results, 6)
	last := result.Results[5]
	assert.Equal(t, "catalog-project.analytics.late_view", last.Name)
	assert.Equal(t, catalog.KindView, last.Kind)
	assert.Equal(t, catalog.ColumnsNotFetched, last.ColumnsStatus)
}

func TestSearchCatalogKinds(t *testing.T) {
	for _, tc := range []struct {
		kinds string
		want  string
	}{
		{kinds: `[]`, want: "churn system=bigquery (type=dataset OR type=table OR type=view)"},
		{kinds: `["view"]`, want: "churn system=bigquery (type=view)"},
		{kinds: `["schema","table"]`, want: "churn system=bigquery (type=dataset OR type=table)"},
	} {
		t.Run(tc.kinds, func(t *testing.T) {
			var queries []string
			ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
				queries = append(queries, req.URL.Query().Get("query"))
				writeCatalogTestPage(t, rw, "")
			})

			res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn","kinds":`+tc.kinds+`}`)

			require.Equal(t, http.StatusOK, res.Status, string(res.Body))
			assert.Equal(t, []string{tc.want}, queries)
		})
	}
}

func TestSearchCatalogDropsResultsWhoseMetadataChangesTheirKind(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Host {
		case "dataplex.googleapis.com":
			assert.Equal(t, "churn system=bigquery (type=table)", req.URL.Query().Get("query"))
			writeCatalogTestPage(t, rw, "",
				catalogTestEntry("catalog-project", "analytics", "churn_view"),
				catalogTestEntry("catalog-project", "analytics", "churn_scores"),
			)
		case "bigquery.googleapis.com":
			if strings.HasSuffix(req.URL.Path, "/tables/churn_view") {
				_, _ = fmt.Fprint(rw, `{"type":"VIEW"}`)
				return
			}
			writeCatalogTestMetadata(rw, req)
		default:
			t.Fatalf("unexpected request to %s", req.URL.Host)
		}
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn","kinds":["table"]}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	result := decodeCatalogResponse(t, res)
	assert.Equal(t, []string{"catalog-project.analytics.churn_scores"}, catalogEntryNames(result))
	// The dropped view took the place of a table that might have matched.
	assert.True(t, result.Incomplete)
}

func TestSearchCatalogReadsMetadataInEveryProjectWithOneClient(t *testing.T) {
	ctx := mockCatalogHTTP(t, withCatalogTestMetadata(func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		first := catalogTestEntry("first-project", "analytics", "churn")
		second := catalogTestEntry("second-project", "analytics", "churn")
		second.DataplexEntry.EntrySource.Location = "EU"
		writeCatalogTestPage(t, rw, "", first, second)
	}))
	settings := catalogTestSettings(`"restrictToAccessibleDatasets": false,`)
	instance := newCatalogTestDatasource(t, ctx, settings)
	ds := instance.Completable.(*BigQueryDatasource)
	clients := func() int {
		count := 0
		ds.apiClients.Range(func(_, _ any) bool {
			count++
			return true
		})
		return count
	}
	before := clients()

	res := requestCatalog(t, ctx, instance, settings, http.MethodPost, `{"query":"churn"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	result := decodeCatalogResponse(t, res)
	require.Len(t, result.Results, 2)
	for _, entry := range result.Results {
		assert.Equal(t, catalog.ColumnsAvailable, entry.ColumnsStatus, entry.Name)
		assert.Equal(t, "Dataset description", entry.ParentDescription, entry.Name)
	}
	assert.LessOrEqual(t, clients()-before, 1, "metadata reads share the search project's client")
}

func TestSearchCatalogScope(t *testing.T) {
	for _, tc := range []struct {
		name       string
		settings   string
		scope      string
		wantQuery  string
		wantScopes []string
		wantNames  []string
	}{
		{
			name:       "an allowed project",
			scope:      `{"catalog":"catalog-project"}`,
			wantScopes: []string{"projects/catalog-project"},
			wantNames:  []string{"catalog-project.sales", "catalog-project.sales.orders", "catalog-project.marketing.orders"},
		},
		{
			name:       "a dataset of an allowed project",
			scope:      `{"catalog":"catalog-project","schema":"sales"}`,
			wantQuery:  "orders system=bigquery (type=dataset OR type=table OR type=view) (parent:sales OR (type=dataset name:sales))",
			wantScopes: []string{"projects/catalog-project"},
			wantNames:  []string{"catalog-project.sales", "catalog-project.sales.orders"},
		},
		{
			name:       "a dataset in every allowed project",
			scope:      `{"schema":"sales"}`,
			wantQuery:  "orders system=bigquery (type=dataset OR type=table OR type=view) (parent:sales OR (type=dataset name:sales))",
			wantScopes: []string{"projects/catalog-project"},
			wantNames:  []string{"catalog-project.sales", "catalog-project.sales.orders"},
		},
		{
			name:       "a schema that isn't a dataset ID",
			scope:      `{"schema":"sales) OR (type=table"}`,
			wantScopes: []string{"projects/catalog-project"},
		},
		{
			name:  "a project the data source can't access",
			scope: `{"catalog":"other-project"}`,
		},
		{
			name:       "a project when the data source isn't restricted",
			settings:   `"restrictToAccessibleDatasets": false,`,
			scope:      `{"catalog":"other-project"}`,
			wantScopes: []string{"projects/other-project"},
			wantNames:  []string{"catalog-project.sales", "catalog-project.sales.orders", "catalog-project.marketing.orders"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantQuery == "" {
				tc.wantQuery = "orders system=bigquery (type=dataset OR type=table OR type=view)"
			}
			var scopes []string
			ctx := mockCatalogHTTP(t, withCatalogTestMetadata(func(rw http.ResponseWriter, req *http.Request) {
				require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
				assert.Equal(t, tc.wantQuery, req.URL.Query().Get("query"))
				scopes = append(scopes, req.URL.Query().Get("scope"))
				writeCatalogTestPage(t, rw, "",
					catalogTestEntry("catalog-project", "sales", ""),
					catalogTestEntry("catalog-project", "sales", "orders"),
					catalogTestEntry("catalog-project", "marketing", "orders"),
				)
			}))

			res := callCatalogResource(t, ctx, catalogTestSettings(tc.settings), http.MethodPost, `{"query":"orders","scope":`+tc.scope+`}`)

			require.Equal(t, http.StatusOK, res.Status, string(res.Body))
			assert.Equal(t, tc.wantScopes, scopes)
			assert.Equal(t, tc.wantNames, catalogEntryNames(decodeCatalogResponse(t, res)))
		})
	}
}

func TestSearchCatalogUnrestrictedSearchesTheSearchProjectOrganization(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		assert.Equal(t, catalogTestSearchPath, req.URL.Path)
		assert.Empty(t, req.URL.Query().Get("scope"))
		assert.Equal(t, "churn system=bigquery (type=dataset OR type=table OR type=view)", req.URL.Query().Get("query"))
		writeCatalogTestPage(t, rw, "", catalogTestEntry("other-project", "analytics", ""))
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(`"restrictToAccessibleDatasets": false,`), http.MethodPost, `{"query":"churn"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.Equal(t, []string{"other-project.analytics"}, catalogEntryNames(decodeCatalogResponse(t, res)))
}

// Knowledge Catalog searches the organization of the search project unless a
// request names a scope, so an allowed dataset in another organization is
// found only through its own project scope.
func TestSearchCatalogSearchesEachAllowedProject(t *testing.T) {
	var mu sync.Mutex
	var scopes []string
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Host != "dataplex.googleapis.com" {
			writeCatalogTestMetadata(rw, req)
			return
		}
		query := req.URL.Query()
		assert.Equal(t, catalogTestSearchPath, req.URL.Path)
		assert.NotContains(t, query.Get("query"), "projectid:")
		mu.Lock()
		scopes = append(scopes, query.Get("scope"))
		mu.Unlock()
		switch query.Get("scope") {
		case "projects/catalog-project":
			writeCatalogTestPage(t, rw, "",
				catalogTestEntry("catalog-project", "analytics", "first"),
				catalogTestEntry("catalog-project", "analytics", "second"),
			)
		case "projects/archive-project":
			writeCatalogTestPage(t, rw, "",
				catalogTestEntry("archive-project", "private", "hidden"),
				catalogTestEntry("archive-project", "shared", "first"),
				catalogTestEntry("archive-project", "shared", "second"),
			)
		default:
			t.Errorf("unexpected scope %q", query.Get("scope"))
		}
	})

	settings := catalogTestSettings(`"additionalAllowedDatasets": "archive-project.shared",`)
	res := callCatalogResource(t, ctx, settings, http.MethodPost, `{"query":"churn","limit":4}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.ElementsMatch(t, []string{"projects/catalog-project", "projects/archive-project"}, scopes)
	result := decodeCatalogResponse(t, res)
	assert.False(t, result.Incomplete)
	// Results alternate between the projects, keeping each project's ranking,
	// starting with the search project.
	assert.Equal(t, []string{
		"catalog-project.analytics.first",
		"archive-project.shared.first",
		"catalog-project.analytics.second",
		"archive-project.shared.second",
	}, catalogEntryNames(result))
}

func TestSearchCatalogBeyondTheProjectScopeLimit(t *testing.T) {
	accessible := make([]string, maxCatalogProjectScopes+1)
	for i := range accessible {
		accessible[i] = fmt.Sprintf("project-%02d", i)
	}
	var mu sync.Mutex
	var scopes []string
	client := &http.Client{Transport: catalogTestRoundTripper(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Host {
		case "cloudresourcemanager.googleapis.com":
			projects := make([]map[string]string, len(accessible))
			for i, id := range accessible {
				projects[i] = map[string]string{"projectId": id}
			}
			require.NoError(t, json.NewEncoder(rw).Encode(map[string]any{"projects": projects}))
		case "dataplex.googleapis.com":
			query := req.URL.Query()
			mu.Lock()
			scopes = append(scopes, query.Get("scope"))
			mu.Unlock()
			switch query.Get("scope") {
			case "":
				assert.Contains(t, query.Get("query"), "projectid:(other-org-project|project-00|")
				writeCatalogTestPage(t, rw, "", catalogTestEntry("project-03", "analytics", ""))
			case "projects/other-org-project":
				writeCatalogTestPage(t, rw, "", catalogTestEntry("other-org-project", "shared", ""))
			default:
				t.Errorf("unexpected scope %q", query.Get("scope"))
			}
		default:
			t.Fatalf("unexpected request to %s", req.URL.Host)
		}
	})}
	settings := catalogTestSettings("")
	settings.JSONData = []byte(`{"authenticationType":"gce","defaultProject":"catalog-project","restrictToAccessibleDatasets":true,
		"additionalAllowedDatasets":"other-org-project.shared"}`)
	instance := newCatalogTestDatasource(t, t.Context(), settings)
	setCatalogTestServices(t, instance, settings, client)

	res := requestCatalog(t, t.Context(), instance, settings, http.MethodPost, `{"query":"churn"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	// Too many projects to search one by one: the organization search covers
	// the accessible projects, and each allowed dataset's project gets its own.
	assert.ElementsMatch(t, []string{"", "projects/other-org-project"}, scopes)
	result := decodeCatalogResponse(t, res)
	assert.Equal(t, []string{"project-03.analytics", "other-org-project.shared"}, catalogEntryNames(result))
	// The organization search can't reach accessible projects in other
	// organizations, and nothing says which those are.
	assert.True(t, result.Incomplete)
}

func TestSearchCatalogMarksResultsIncompleteWhenAProjectWithHitsIsLeftOut(t *testing.T) {
	accessible := []string{"catalog-project", "p-a", "p-b", "p-c", "p-d", "p-e", "p-f"}
	client := &http.Client{Transport: catalogTestRoundTripper(withCatalogTestMetadata(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Host {
		case "cloudresourcemanager.googleapis.com":
			projects := make([]map[string]string, len(accessible))
			for i, id := range accessible {
				projects[i] = map[string]string{"projectId": id}
			}
			require.NoError(t, json.NewEncoder(rw).Encode(map[string]any{"projects": projects}))
		case "dataplex.googleapis.com":
			project := strings.TrimPrefix(req.URL.Query().Get("scope"), "projects/")
			writeCatalogTestPage(t, rw, "", catalogTestEntry(project, "analytics", ""))
		default:
			t.Fatalf("unexpected request to %s", req.URL.Host)
		}
	}))}
	settings := catalogTestSettings("")
	settings.JSONData = []byte(`{"authenticationType":"gce","defaultProject":"catalog-project","restrictToAccessibleDatasets":true}`)
	instance := newCatalogTestDatasource(t, t.Context(), settings)
	setCatalogTestServices(t, instance, settings, client)

	res := requestCatalog(t, t.Context(), instance, settings, http.MethodPost, `{"query":"churn"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	result := decodeCatalogResponse(t, res)
	assert.Equal(t, []string{
		"catalog-project.analytics", "p-a.analytics", "p-b.analytics", "p-c.analytics", "p-d.analytics",
	}, catalogEntryNames(result))
	// p-e and p-f had hits that didn't fit, so a narrower scope could find them.
	assert.True(t, result.Incomplete)
}

func TestSearchCatalogKeepsResultsWhenOneProjectFails(t *testing.T) {
	for _, tc := range []struct {
		name       string
		catalogOK  bool
		wantStatus int
	}{
		{name: "one project fails", catalogOK: true, wantStatus: http.StatusOK},
		{name: "every project fails", wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
				if req.URL.Host != "dataplex.googleapis.com" {
					writeCatalogTestMetadata(rw, req)
					return
				}
				if req.URL.Query().Get("scope") == "projects/catalog-project" && tc.catalogOK {
					writeCatalogTestPage(t, rw, "", catalogTestEntry("catalog-project", "analytics", ""))
					return
				}
				rw.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(rw, `{"error":{"code":403,"message":"The caller does not have permission"}}`)
			})

			settings := catalogTestSettings(`"additionalAllowedDatasets": "shared-project.shared",`)
			res := callCatalogResource(t, ctx, settings, http.MethodPost, `{"query":"churn"}`)

			require.Equal(t, tc.wantStatus, res.Status, string(res.Body))
			if tc.wantStatus != http.StatusOK {
				assert.JSONEq(t, `{"error":"The caller does not have permission","reason":"permission_denied","service":"dataplex.googleapis.com"}`, string(res.Body))
				return
			}
			result := decodeCatalogResponse(t, res)
			assert.True(t, result.Incomplete)
			assert.Equal(t, []string{"catalog-project.analytics"}, catalogEntryNames(result))
		})
	}
}

func TestSearchCatalogReportsUnreachableLocations(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
			Results:     []*dataplex.GoogleCloudDataplexV1SearchEntriesResult{catalogTestEntry("catalog-project", "analytics", "")},
			Unreachable: []string{"projects/catalog-project/locations/europe-west2"},
		}))
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	result := decodeCatalogResponse(t, res)
	assert.True(t, result.Incomplete)
	assert.Equal(t, []string{"catalog-project.analytics"}, catalogEntryNames(result))
}

func TestSearchCatalogResultLimits(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		results := make([]*dataplex.GoogleCloudDataplexV1SearchEntriesResult, 21)
		for i := range results {
			results[i] = catalogTestEntry("catalog-project", fmt.Sprintf("dataset_%d", i), "")
		}
		writeCatalogTestPage(t, rw, "", results...)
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
		assert.Len(t, decodeCatalogResponse(t, res).Results, tc.want)
	}
}

func TestSearchCatalogPassesVendorQualifiersUnchanged(t *testing.T) {
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		require.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		assert.Equal(t, "description:subscriptions type=dataset system=bigquery (type=dataset OR type=table OR type=view)", req.URL.Query().Get("query"))
		hit := catalogTestEntry("catalog-project", "retention", "")
		hit.DataplexEntry.EntrySource.Description = "Tracks canceled subscriptions."
		writeCatalogTestPage(t, rw, "", hit)
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"description:subscriptions type=dataset"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.JSONEq(t, `{
		"results":[{
			"kind":"schema",
			"name":"catalog-project.retention",
			"path":["catalog-project","retention"],
			"description":"Tracks canceled subscriptions.",
			"attributes":{"location":"US"}
		}],
		"source":"google-knowledge-catalog",
		"ranking":"semantic"
	}`, string(res.Body))
}

func TestSearchCatalogBoundsFilteredPages(t *testing.T) {
	calls := 0
	ctx := mockCatalogHTTP(t, func(rw http.ResponseWriter, req *http.Request) {
		calls++
		assert.Equal(t, "dataplex.googleapis.com", req.URL.Host)
		assert.Equal(t, "projects/catalog-project", req.URL.Query().Get("scope"))
		writeCatalogTestPage(t, rw, fmt.Sprintf("page-%d", calls), catalogTestEntry("other-project", "analytics", "outside"))
	})

	res := callCatalogResource(t, ctx, catalogTestSettings(""), http.MethodPost, `{"query":"churn"}`)

	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	assert.Equal(t, maxCatalogSearchPages, calls)
	assert.JSONEq(t, `{"results":[],"source":"google-knowledge-catalog","ranking":"semantic","incomplete":true}`, string(res.Body))
}

func TestSearchCatalogResourceRejectsInvalidRequests(t *testing.T) {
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
		assert.Contains(t, string(res.Body), `"reason":"invalid_request"`)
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
			reason:  "service_disabled",
		},
		{
			name:   "Google identifies a dependent API",
			status: http.StatusForbidden,
			details: `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"googleapis.com",
				"reason":"SERVICE_DISABLED","metadata":{"service":"iamcredentials.googleapis.com"}}]`,
			reason:  "service_disabled",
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
			name:   "rate limited",
			status: http.StatusTooManyRequests,
			reason: "rate_limited",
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
			want := map[string]string{"error": message, "service": "dataplex.googleapis.com"}
			if tc.service != "" {
				want["service"] = tc.service
			}
			if tc.reason != "" {
				want["reason"] = tc.reason
			}
			var body map[string]string
			require.NoError(t, json.Unmarshal(res.Body, &body))
			assert.Equal(t, want, body)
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
			name: "OAuth token error with a non-error status",
			err: &oauth2.RetrieveError{
				Response: &http.Response{
					StatusCode: http.StatusFound,
					Request:    &http.Request{URL: &url.URL{Scheme: "https", Host: "oauth2.googleapis.com", Path: "/token"}},
				},
			},
			status:  http.StatusInternalServerError,
			service: "oauth2.googleapis.com",
		},
		{
			name:   "Google API token error without a service",
			err:    &googleapi.Error{Code: http.StatusForbidden, Message: "permission denied by the token endpoint"},
			status: http.StatusForbidden,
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
			want := map[string]string{"error": "could not acquire a Google Cloud access token", "reason": "credential_acquisition_failed"}
			if tc.service != "" {
				want["service"] = tc.service
			}
			var body map[string]string
			require.NoError(t, json.Unmarshal(res.Body, &body))
			assert.Equal(t, want, body)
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
	assert.JSONEq(t, `{"results":[],"source":"google-knowledge-catalog","ranking":"semantic"}`, string(res.Body))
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
					writeCatalogTestPage(t, rw, "",
						catalogTestEntry("unverified-project", "analytics", ""),
						catalogTestEntry("verified-project", "analytics", ""),
					)
				default:
					t.Fatalf("unexpected request to %s", req.URL.Host)
				}
			})}
			settings := catalogTestSettings("")
			settings.JSONData = []byte(`{"authenticationType":"gce","defaultProject":"catalog-project","restrictToAccessibleDatasets":true}`)
			instance := newCatalogTestDatasource(t, t.Context(), settings)
			setCatalogTestServices(t, instance, settings, client)

			res := requestCatalog(t, t.Context(), instance, settings, http.MethodPost, `{"query":"churn"}`)

			require.Equal(t, tc.wantStatus, res.Status, string(res.Body))
			if res.Status == http.StatusOK {
				result := decodeCatalogResponse(t, res)
				assert.True(t, result.Incomplete)
				assert.Equal(t, []string{"verified-project.analytics"}, catalogEntryNames(result))
				return
			}
			assert.JSONEq(t, `{"error":"Resource Manager API disabled","reason":"service_disabled","service":"cloudresourcemanager.googleapis.com"}`, string(res.Body))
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
			writeCatalogTestPage(t, rw, "", catalogTestEntry("catalog-project", "analytics", "churn_scores"))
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
		"dataplex.googleapis.com" + catalogTestSearchPath:                                                  callers,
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
			writeCatalogTestPage(t, rw, "",
				catalogTestEntry("catalog-project", "analytics", "ready"),
				catalogTestEntry("catalog-project", "analytics", "retrying"),
				catalogTestEntry("catalog-project", "analytics", "later"),
			)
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
	result := decodeCatalogResponse(t, res)
	require.Len(t, result.Results, 3)
	assert.Equal(t, "catalog-project.analytics.ready", result.Results[0].Name)
	assert.Equal(t, catalog.ColumnsAvailable, result.Results[0].ColumnsStatus)
	assert.Equal(t, "catalog-project.analytics.retrying", result.Results[1].Name)
	assert.Equal(t, catalog.ColumnsUnavailable, result.Results[1].ColumnsStatus)
	assert.Equal(t, "catalog-project.analytics.later", result.Results[2].Name)
	assert.Equal(t, catalog.ColumnsNotFetched, result.Results[2].ColumnsStatus)
	assert.Equal(t, "Analytics dataset", result.Results[2].ParentDescription)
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
		writeCatalogTestPage(t, rw, "",
			catalogTestEntry("catalog-project", "analytics", "first"),
			catalogTestEntry("catalog-project", "analytics", "second"),
		)
	})}
	ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res := requestCatalog(t, ctx, instance, settings, http.MethodPost, `{"query":"churn"}`)
	require.Equal(t, http.StatusOK, res.Status, string(res.Body))
	require.NoError(t, ctx.Err())
	result := decodeCatalogResponse(t, res)
	require.Len(t, result.Results, 2)
	assert.Equal(t, "catalog-project.analytics.first", result.Results[0].Name)
	assert.Equal(t, catalog.ColumnsUnavailable, result.Results[0].ColumnsStatus)
	assert.Equal(t, "catalog-project.analytics.second", result.Results[1].Name)
	assert.Equal(t, catalog.ColumnsNotFetched, result.Results[1].ColumnsStatus)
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
			writeCatalogTestPage(t, rw, "", catalogTestEntry("catalog-project", "analytics", "churn_scores"))
			return
		}
		cancel()
		rw.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	settings := catalogTestSettings("")
	ctx = backend.WithPluginContext(ctx, backend.PluginContext{DataSourceInstanceSettings: &settings})

	result, err := newBigQueryDatasource().SearchCatalog(ctx, catalog.SearchRequest{Query: "churn"})

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

const catalogTestEntryTypes = "projects/655216118709/locations/global/entryTypes/"

func catalogTestEntry(project, dataset, table string) *dataplex.GoogleCloudDataplexV1SearchEntriesResult {
	name := fmt.Sprintf("projects/123/locations/us/entryGroups/@bigquery/entries/bigquery.googleapis.com/projects/%s/datasets/%s", project, dataset)
	entryType := catalogTestEntryTypes + "bigquery-dataset"
	if table != "" {
		name += "/tables/" + table
		entryType = catalogTestEntryTypes + "bigquery-table"
	}
	return &dataplex.GoogleCloudDataplexV1SearchEntriesResult{
		DataplexEntry: &dataplex.GoogleCloudDataplexV1Entry{
			Name:      name,
			EntryType: entryType,
			EntrySource: &dataplex.GoogleCloudDataplexV1EntrySource{
				Location:    "US",
				Description: "Catalog description",
			},
		},
	}
}

func catalogTestView(project, dataset, view string) *dataplex.GoogleCloudDataplexV1SearchEntriesResult {
	entry := catalogTestEntry(project, dataset, view)
	entry.DataplexEntry.EntryType = catalogTestEntryTypes + "bigquery-view"
	return entry
}

func writeCatalogTestPage(t *testing.T, rw http.ResponseWriter, nextPageToken string, results ...*dataplex.GoogleCloudDataplexV1SearchEntriesResult) {
	t.Helper()
	require.NoError(t, json.NewEncoder(rw).Encode(dataplex.GoogleCloudDataplexV1SearchEntriesResponse{
		Results:       results,
		NextPageToken: nextPageToken,
	}))
}

// writeCatalogTestMetadata answers BigQuery metadata lookups with one table schema.
func writeCatalogTestMetadata(rw http.ResponseWriter, req *http.Request) {
	if req.URL.Query().Get("datasetView") == "METADATA" {
		_, _ = fmt.Fprint(rw, `{"description":"Dataset description"}`)
		return
	}
	_, _ = fmt.Fprint(rw, `{"type":"TABLE","schema":{"fields":[{"name":"customer_id","type":"STRING"}]}}`)
}

// withCatalogTestMetadata answers BigQuery metadata lookups, so handler only
// sees the other requests.
func withCatalogTestMetadata(handler http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Host == "bigquery.googleapis.com" {
			writeCatalogTestMetadata(rw, req)
			return
		}
		handler(rw, req)
	}
}

// catalogTestSettings returns forwarded OAuth settings restricted to the
// default project. Fields, each ending in a comma, override or add settings.
func catalogTestSettings(fields string) backend.DataSourceInstanceSettings {
	return backend.DataSourceInstanceSettings{
		UID:  "catalog",
		Name: "BigQuery",
		Type: "grafana-bigquery-datasource",
		JSONData: []byte(`{
			"authenticationType": "forwardOAuthIdentity",
			"oauthPassThru": true,
			"defaultProject": "catalog-project",
			"restrictToAccessibleDatasets": true,` + fields + `
			"processingLocation": ""
		}`),
	}
}

func decodeCatalogResponse(t *testing.T, res *backend.CallResourceResponse) catalog.SearchResponse {
	t.Helper()
	var result catalog.SearchResponse
	require.NoError(t, json.Unmarshal(res.Body, &result), string(res.Body))
	return result
}

func catalogEntryNames(result catalog.SearchResponse) []string {
	var names []string
	for _, entry := range result.Results {
		names = append(names, entry.Name)
	}
	return names
}

func setCatalogTestServices(t *testing.T, instance *sqlds.SQLDatasource, settings backend.DataSourceInstanceSettings, client *http.Client) {
	t.Helper()
	ds := instance.Completable.(*BigQueryDatasource)
	rmService, err := cloudresourcemanager.NewService(t.Context(), option.WithHTTPClient(client))
	require.NoError(t, err)
	ds.resourceManagerServices[settings.UID] = rmService
	ds.catalogService, err = dataplex.NewService(t.Context(), option.WithHTTPClient(client))
	require.NoError(t, err)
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
	ds := instance.(*usageDatasource)
	t.Cleanup(ds.Dispose)
	return ds.SQLDatasource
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
