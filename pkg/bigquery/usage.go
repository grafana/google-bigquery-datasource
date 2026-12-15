package bigquery

import (
	"context"
	"sync"

	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/driver"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	"github.com/grafana/sqlds/v5"
)

type usageDatasource struct{ *sqlds.SQLDatasource }
type requestUsageKey struct{}

var _ sqlds.QueryMutator = (*BigQueryDatasource)(nil)

// sqlds runs one goroutine per query and builds the final frames after the driver returns.
func (s *BigQueryDatasource) MutateQuery(ctx context.Context, q backend.DataQuery) (context.Context, backend.DataQuery) {
	if usage, ok := ctx.Value(requestUsageKey{}).(*sync.Map); ok {
		ctx = driver.WithUsage(ctx, func(u driver.Usage) { usage.Store(q.RefID, u) })
	}
	return ctx, q
}

func (ds *usageDatasource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	var usage sync.Map
	resp, err := ds.SQLDatasource.QueryData(context.WithValue(ctx, requestUsageKey{}, &usage), req)
	if resp != nil {
		for ref, r := range resp.Responses {
			if u, ok := usage.Load(ref); ok && len(r.Frames) > 0 && r.Frames[0] != nil {
				addUsage(r.Frames[0], u.(driver.Usage))
			}
		}
	}
	return resp, err
}

func addUsage(f *data.Frame, u driver.Usage) {
	if f.Meta == nil {
		f.Meta = &data.FrameMeta{}
	}
	var hits float64
	if u.CacheHit {
		hits = 1
	}
	f.Meta.Stats = append(f.Meta.Stats,
		data.QueryStat{FieldConfig: data.FieldConfig{DisplayName: "BigQuery bytes processed", Unit: "bytes"}, Value: float64(u.Processed)},
		data.QueryStat{FieldConfig: data.FieldConfig{DisplayName: "BigQuery bytes billed", Unit: "bytes"}, Value: float64(u.Billed)},
		data.QueryStat{FieldConfig: data.FieldConfig{DisplayName: "BigQuery cache hits"}, Value: hits})
}
