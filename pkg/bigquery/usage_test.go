package bigquery

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	bq "cloud.google.com/go/bigquery"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data/sqlutil"
	"github.com/grafana/sqlds/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
)

func TestQueryUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/queries/") {
			if strings.HasSuffix(r.URL.Path, "/A") {
				_, _ = fmt.Fprint(w, `{"jobComplete":true,"schema":{"fields":[{"name":"n","type":"INTEGER"}]},"totalRows":"0"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"jobComplete":true,"schema":{"fields":[{"name":"n","type":"INTEGER"}]},"totalRows":"1","rows":[{"f":[{"v":"1"}]}]}`)
			return
		}
		id := "A"
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "SELECT 2") || strings.HasSuffix(r.URL.Path, "/B") {
			id = "B"
		}
		stats := `{"totalBytesProcessed":"123","totalBytesBilled":"456"}`
		if id == "B" {
			stats = `{"cacheHit":true}`
		}
		_, _ = fmt.Fprintf(w, `{"jobReference":{"projectId":"raintank-dev","jobId":"%s","location":"US"},"configuration":{"query":{"query":"SELECT 1"}},"status":{"state":"DONE"},"statistics":{"query":%s}}`, id, stats)
	}))
	defer srv.Close()
	s := newBigQueryDatasource()
	s.bqFactory = func(ctx context.Context, projectID string, _ ...option.ClientOption) (*bq.Client, error) {
		return bq.NewClient(ctx, projectID, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	}
	sqlDS := sqlds.NewDatasource(s)
	sqlDS.EnableMultipleConnections = true
	settings := backend.DataSourceInstanceSettings{
		ID:                      1,
		UID:                     "uid-1",
		DecryptedSecureJSONData: map[string]string{"privateKey": "randomPrivateKey"},
		JSONData:                []byte(`{"authenticationType":"jwt","defaultProject": "raintank-dev","tokenUri":"token","clientEmail":"test@grafana.com"}`),
	}
	inst, err := sqlDS.NewDatasource(context.Background(), settings)
	require.NoError(t, err)
	qd := &usageDatasource{inst.(*sqlds.SQLDatasource)}

	pluginCtx := backend.PluginContext{Namespace: "org-3", DataSourceInstanceSettings: &settings}

	for name, format := range map[string]sqlutil.FormatQueryOption{
		"empty table":       sqlutil.FormatOptionTable,
		"empty time series": sqlutil.FormatOptionTimeSeries,
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := qd.QueryData(backend.WithPluginContext(context.Background(), pluginCtx), &backend.QueryDataRequest{PluginContext: pluginCtx, Queries: []backend.DataQuery{
				{RefID: "A", JSON: []byte(fmt.Sprintf(`{"rawSql":"SELECT 1","format":%d,"connectionArgs":{"location":"US"}}`, format))},
				{RefID: "B", JSON: []byte(`{"rawSql":"SELECT 2","format":1,"connectionArgs":{"location":"US"}}`)},
			}})
			require.NoError(t, err)
			for ref, want := range map[string][]float64{"A": {123, 456, 0}, "B": {0, 0, 1}} {
				r := resp.Responses[ref]
				require.NoError(t, r.Error)
				require.NotEmpty(t, r.Frames)
				require.NotNil(t, r.Frames[0])
				if ref == "A" {
					require.Zero(t, r.Frames[0].Rows())
				}
				require.NotNil(t, r.Frames[0].Meta)
				stats := r.Frames[0].Meta.Stats
				require.Len(t, stats, 3)
				for i, n := range want {
					require.Equal(t, []string{"BigQuery bytes processed", "BigQuery bytes billed", "BigQuery cache hits"}[i], stats[i].DisplayName)
					require.Equal(t, n, stats[i].Value)
				}
			}
		})
	}
}
