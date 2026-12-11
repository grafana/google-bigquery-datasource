---
'grafana-bigquery-datasource': patch
---

Fix: Escape single quotes and backslashes in multi-value/All variables with a backslash, as BigQuery requires
