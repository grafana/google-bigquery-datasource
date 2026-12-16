---
'grafana-bigquery-datasource': patch
---

A macro argument that contains a backslash-escaped quote (`\'`) now parses as one quoted string, with [macropro](https://github.com/grafana/macropro) updated to v1.3.0. For example, `$__timeFilter(IF(name = 'O\'Brien', closed_at, created_at))` now expands to a time filter instead of an argument count error. `$__timeFrom` with the same argument now returns the filter form instead of invalid SQL.
