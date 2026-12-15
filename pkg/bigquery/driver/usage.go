package driver

import (
	"context"

	bq "cloud.google.com/go/bigquery"
)

type usageKey struct{}

type Usage struct {
	Processed, Billed int64
	CacheHit          bool
}

func WithUsage(ctx context.Context, save func(Usage)) context.Context {
	return context.WithValue(ctx, usageKey{}, save)
}

func recordUsage(ctx context.Context, stats *bq.JobStatistics) {
	save, ok := ctx.Value(usageKey{}).(func(Usage))
	if !ok || stats == nil {
		return
	}
	if q, ok := stats.Details.(*bq.QueryStatistics); ok && q != nil {
		save(Usage{Processed: q.TotalBytesProcessed, Billed: q.TotalBytesBilled, CacheHit: q.CacheHit})
	}
}
