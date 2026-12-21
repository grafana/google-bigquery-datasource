# Macro conformance

- From: 2024-01-01T00:00:00Z
- To: 2024-01-02T00:00:00Z
- Interval: 5m0s
- IntervalMS: 300000
- Table: `metrics`
- Column: `value`

| Case | Invocation | Output |
|---|---|---|
| `$__interval` | `$__interval` | `5m` |
| `$__interval_ms` | `$__interval_ms` | `300000` |
| `$__table` | `$__table` | `error: macro $__table(): $__table macro is not supported` |
| `$__column` | `$__column` | `error: macro $__column(): $__column macro is not supported` |
| `$__timeFrom` | `$__timeFrom` | `TIMESTAMP('2024-01-01T00:00:00Z')` |
| `$__timeFrom()` | `$__timeFrom()` | `TIMESTAMP('2024-01-01T00:00:00Z')` |
| `$__timeFrom(created_at)` | `$__timeFrom(created_at)` | `created_at >= '2024-01-01T00:00:00Z'` |
| `$__timeFrom(COALESCE(a, b))` | `$__timeFrom(COALESCE(a, b))` | `COALESCE(a, b) >= '2024-01-01T00:00:00Z'` |
| `$__timeFrom(IF(name = 'O\\'Brien', closed_at, created_at))` | `$__timeFrom(IF(name = 'O\\'Brien', closed_at, created_at))` | `IF(name = 'O\\'Brien', closed_at, created_at) >= '2024-01-01T00:00:00Z'` |
| `$__timeTo` | `$__timeTo` | `TIMESTAMP('2024-01-02T00:00:00Z')` |
| `$__timeTo()` | `$__timeTo()` | `TIMESTAMP('2024-01-02T00:00:00Z')` |
| `$__timeTo(created_at)` | `$__timeTo(created_at)` | `created_at <= '2024-01-02T00:00:00Z'` |
| `$__timeTo(COALESCE(a, b))` | `$__timeTo(COALESCE(a, b))` | `COALESCE(a, b) <= '2024-01-02T00:00:00Z'` |
| `$__timeFilter()` | `$__timeFilter()` | `error: macro $__timeFilter(): $__timeFilter requires exactly 1 argument (column name), got 0` |
| `$__timeFilter(created_at)` | `$__timeFilter(created_at)` | `created_at >= '2024-01-01T00:00:00Z' AND created_at <= '2024-01-02T00:00:00Z'` |
| ``$__timeFilter(`created_at`)`` | ``$__timeFilter(`created_at`)`` | `` `created_at` >= '2024-01-01T00:00:00Z' AND `created_at` <= '2024-01-02T00:00:00Z' `` |
| `$__timeFilter(COALESCE(a, b))` | `$__timeFilter(COALESCE(a, b))` | `COALESCE(a, b) >= '2024-01-01T00:00:00Z' AND COALESCE(a, b) <= '2024-01-02T00:00:00Z'` |
| `$__timeFilter(COALESCE(closed_at, $__timeTo()))` | `$__timeFilter(COALESCE(closed_at, $__timeTo()))` | `COALESCE(closed_at, TIMESTAMP('2024-01-02T00:00:00Z')) >= '2024-01-01T00:00:00Z' AND COALESCE(closed_at, TIMESTAMP('2024-01-02T00:00:00Z')) <= '2024-01-02T00:00:00Z'` |
| `$__timeFilter(IF(name = 'O\\'Brien', closed_at, created_at))` | `$__timeFilter(IF(name = 'O\\'Brien', closed_at, created_at))` | `IF(name = 'O\\'Brien', closed_at, created_at) >= '2024-01-01T00:00:00Z' AND IF(name = 'O\\'Brien', closed_at, created_at) <= '2024-01-02T00:00:00Z'` |
| `$__timeFilter(TIMESTAMP(JSON_VALUE(raw, '$."it\\'s"')))` | `$__timeFilter(TIMESTAMP(JSON_VALUE(raw, '$."it\\'s"')))` | `TIMESTAMP(JSON_VALUE(raw, '$."it\\'s"')) >= '2024-01-01T00:00:00Z' AND TIMESTAMP(JSON_VALUE(raw, '$."it\\'s"')) <= '2024-01-02T00:00:00Z'` |
| `$__timeGroup(created_at)` | `$__timeGroup(created_at)` | `error: macro $__timeGroup(created_at): macro $__timeGroup needs time column and interval: expected 2 arguments, received 1` |
| `$__timeGroup(created_at, 5m)` | `$__timeGroup(created_at, 5m)` | `TIMESTAMP_MILLIS(DIV(UNIX_MILLIS(created_at), 300000) * 300000)` |
| `$__timeGroup(created_at, '5m')` | `$__timeGroup(created_at, '5m')` | `TIMESTAMP_MILLIS(DIV(UNIX_MILLIS(created_at), 300000) * 300000)` |
| `$__timeGroup(created_at, 1d)` | `$__timeGroup(created_at, 1d)` | `TIMESTAMP_MILLIS(DIV(UNIX_MILLIS(created_at), 86400000) * 86400000)` |
| `$__timeGroup(created_at, 1M)` | `$__timeGroup(created_at, 1M)` | `TIMESTAMP((PARSE_DATE("%Y-%m-%d",CONCAT( CAST((EXTRACT(YEAR FROM created_at)) AS STRING),'-',CAST((EXTRACT(MONTH FROM created_at)) AS STRING),'-','01'))))` |
| `$__timeGroup(created_at, 3M)` | `$__timeGroup(created_at, 3M)` | `TIMESTAMP(DATE(EXTRACT(YEAR FROM created_at), CAST(FLOOR((EXTRACT(MONTH FROM created_at) - 1) / 3) * 3 + 1 AS INT64), 1))` |
| `$__timeGroup(COALESCE(a, b), 1h)` | `$__timeGroup(COALESCE(a, b), 1h)` | `TIMESTAMP_MILLIS(DIV(UNIX_MILLIS(COALESCE(a, b)), 3600000) * 3600000)` |
| `$__timeGroup(IF(name = 'O\\'Brien', closed_at, created_at), 1h)` | `$__timeGroup(IF(name = 'O\\'Brien', closed_at, created_at), 1h)` | `TIMESTAMP_MILLIS(DIV(UNIX_MILLIS(IF(name = 'O\\'Brien', closed_at, created_at)), 3600000) * 3600000)` |
| `engine: unknown macro passes through` | `SELECT $__conformanceUnknown(a, b)` | `SELECT $__conformanceUnknown(a, b)` |
| `engine: macro inside a line comment` | `SELECT 1 -- $__conformanceProbe` | ` SELECT 1                        ` |
| `engine: macro inside a block comment` | `SELECT /* $__conformanceProbe */ 1` | `SELECT                           1` |
| `engine: trailing SQLCommenter tag` | `SELECT $__conformanceProbe /*traceparent='00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01'*/` | `SELECT PROBE /*traceparent='00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01'*/` |
