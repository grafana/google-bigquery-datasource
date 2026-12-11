---
'grafana-bigquery-datasource': patch
---

Fix the `Restrict to accessible datasets` check so that it covers every project the data source credentials can list, not only the first page of results
