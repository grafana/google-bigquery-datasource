package bigquery

import (
	"flag"
	"testing"

	"github.com/grafana/macropro"
	"github.com/grafana/macropro/conformance"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestMacroConformance(t *testing.T) {
	conformance.Run(t, conformance.Suite[struct{}]{
		Macros:  macros,
		Options: []macropro.Option{macropro.WithComments(bigQueryComments)},
		Cases: []conformance.Case{
			{Query: "$__interval"},
			{Query: "$__interval_ms"},
			{Query: "$__table"},
			{Query: "$__column"},
			{Query: "$__timeFrom"},
			{Query: "$__timeFrom()"},
			{Query: "$__timeFrom(created_at)"},
			{Query: "$__timeFrom(COALESCE(a, b))"},
			{Query: `$__timeFrom(IF(name = 'O\'Brien', closed_at, created_at))`},
			{Query: "$__timeTo"},
			{Query: "$__timeTo()"},
			{Query: "$__timeTo(created_at)"},
			{Query: "$__timeTo(COALESCE(a, b))"},
			{Query: "$__timeFilter()"},
			{Query: "$__timeFilter(created_at)"},
			{Query: "$__timeFilter(`created_at`)"},
			{Query: "$__timeFilter(COALESCE(a, b))"},
			{Query: "$__timeFilter(COALESCE(closed_at, $__timeTo()))"},
			{Query: `$__timeFilter(IF(name = 'O\'Brien', closed_at, created_at))`},
			{Query: `$__timeFilter(TIMESTAMP(JSON_VALUE(raw, '$."it\'s"')))`},
			{Query: "$__timeGroup(created_at)"},
			{Query: "$__timeGroup(created_at, 5m)"},
			{Query: "$__timeGroup(created_at, '5m')"},
			{Query: "$__timeGroup(created_at, 1d)"},
			{Query: "$__timeGroup(created_at, 1M)"},
			{Query: "$__timeGroup(created_at, 3M)"},
			{Query: "$__timeGroup(COALESCE(a, b), 1h)"},
			{Query: `$__timeGroup(IF(name = 'O\'Brien', closed_at, created_at), 1h)`},
		},
	}, "testdata/macros.md", *update)
}
