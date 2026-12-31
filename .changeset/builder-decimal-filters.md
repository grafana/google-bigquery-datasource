---
'grafana-bigquery-datasource': patch
---

Fix number filters in the query builder dropping decimals and minus signs, for example `0.5` becoming `0`
