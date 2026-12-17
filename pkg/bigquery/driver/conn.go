package driver

import (
	"context"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	bq "cloud.google.com/go/bigquery"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/utils"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

type Dataset interface {
	// Create creates a dataset in the BigQuery service. An error will be returned if the
	// dataset already exists. Pass in a DatasetMetadata value to configure the dataset.
	Create(ctx context.Context, md *bq.DatasetMetadata) (err error)
	// Delete deletes the dataset.  Delete will fail if the dataset is not empty.
	Delete(ctx context.Context) (err error)
	// DeleteWithContents deletes the dataset, as well as contained resources.
	DeleteWithContents(ctx context.Context) (err error)
	// Metadata fetches the metadata for the dataset.
	Metadata(ctx context.Context) (md *bq.DatasetMetadata, err error)
	// Update modifies specific Dataset metadata fields.
	// To perform a read-modify-write that protects against intervening reads,
	// set the etag argument to the DatasetMetadata.ETag field from the read.
	// Pass the empty string for etag for a "blind write" that will always succeed.
	Update(ctx context.Context, dm bq.DatasetMetadataToUpdate, etag string) (md *bq.DatasetMetadata, err error)
	// Table creates a handle to a BigQuery table in the dataset.
	// To determine if a table exists, call Table.Metadata.
	// If the table does not already exist, use Table.Create to create it.
	Table(tableID string) *bq.Table
	// Tables returns an iterator over the tables in the Dataset.
	Tables(ctx context.Context) *bq.TableIterator
	// Model creates a handle to a BigQuery model in the dataset.
	// To determine if a model exists, call Model.Metadata.
	// If the model does not already exist, you can create it via execution
	// of a CREATE MODEL query.
	Model(modelID string) *bq.Model
	// Models returns an iterator over the models in the Dataset.
	Models(ctx context.Context) *bq.ModelIterator
	// Routine creates a handle to a BigQuery routine in the dataset.
	// To determine if a routine exists, call Routine.Metadata.
	Routine(routineID string) *bq.Routine
	// Routines returns an iterator over the routines in the Dataset.
	Routines(ctx context.Context) *bq.RoutineIterator
}

type Conn struct {
	cfg    *types.ConnectionSettings
	client *bq.Client
	bad    bool
	closed bool
}

func namedValueToValue(named []driver.NamedValue) ([]driver.Value, error) {
	args := make([]driver.Value, len(named))
	for n, param := range named {
		if len(param.Name) > 0 {
			return nil, fmt.Errorf("driver does not support the use of Named Parameters")
		}
		args[n] = param.Value
	}
	return args, nil
}

func prepareQuery(query string, args []driver.Value) (out string, err error) {
	if len(args) > 0 {
		for _, arg := range args {
			switch value := arg.(type) {
			case string:
				query = strings.Replace(query, "?", fmt.Sprintf("'%s'", value), 1)
			case int, int64, int8, int32, int16:
				query = strings.Replace(query, "?", fmt.Sprintf("%d", value), 1)
			case float32, float64:
				query = strings.Replace(query, "?", fmt.Sprintf("%f", value), 1)
			case time.Time:
				query = strings.Replace(query, "?", fmt.Sprintf("'%s'", value.Format("2006-01-02T15:04:05Z07:00")), 1)
			case bool:
				query = strings.Replace(query, "?", fmt.Sprintf("%t", value), 1)
			case []byte:
				if len(value) == 0 {
					query = strings.Replace(query, "?", "NULL", 1)
				} else {
					data64 := base64.StdEncoding.EncodeToString(value)
					query = strings.Replace(query, "?", fmt.Sprintf("FROM_BASE64('%s')", data64), 1)
				}
			default:
				log.DefaultLogger.Warn(fmt.Sprintf("Unknown query arg type: %s", reflect.TypeOf(value).String()))
				query = strings.Replace(query, "?", fmt.Sprintf("'%s'", value), 1)
			}

		}
		out = query

	} else {
		out = query
	}
	return
}

// database/sql only falls back to the deprecated Query/Exec methods, which have no
// request context and so no job labels, when these interfaces are missing.
var (
	_ driver.QueryerContext = (*Conn)(nil)
	_ driver.ExecerContext  = (*Conn)(nil)
)

// Deprecated: Drivers should implement ExecerContext instead.
func (c *Conn) Exec(query string, args []driver.Value) (res driver.Result, err error) {
	return c.execContext(context.Background(), query, args)
}

func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	_args, err := namedValueToValue(args)
	if err != nil {
		return nil, err
	}
	return c.execContext(ctx, query, _args)
}

func (c *Conn) execContext(ctx context.Context, query string, args []driver.Value) (res driver.Result, err error) {
	if query, err = prepareQuery(query, args); err != nil {
		return nil, err
	}

	if err = c.enforceAllowedDatasets(ctx, query); err != nil {
		return nil, err
	}

	q := c.client.Query(query)

	q.Labels = c.headersAsLabels(ctx)

	if c.cfg.MaxBytesBilled > 0 {
		q.MaxBytesBilled = c.cfg.MaxBytesBilled
	}

	// q.DefaultProjectID = c.cfg.Project // allows omitting project in table reference
	// q.DefaultDatasetID = c.cfg.Dataset // allows omitting dataset in table reference

	it, err := q.Read(ctx)
	if err != nil {
		return nil, err
	}

	for {
		var row []bq.Value
		err := it.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
	}

	res = &result{
		rowsAffected: int64(it.TotalRows),
	}

	return
}

// NewConn returns a connection for this Config
func NewConn(ctx context.Context, cfg types.ConnectionSettings, client *bq.Client) (c *Conn, err error) {
	c = &Conn{
		cfg: &cfg,
	}

	// c.client, err = bigquery.NewClient(ctx, cfg.Project, option.WithHTTPClient(client))
	c.client = client

	// if err != nil {
	// 	return nil, err
	// }
	return
}

type BigQueryConnector struct {
	Info     map[string]string
	Client   *bq.Client
	settings types.ConnectionSettings
	bqClient *bq.Client
	closed   atomic.Bool
}

func NewConnector(settings types.ConnectionSettings, client *bq.Client) *BigQueryConnector {
	return &BigQueryConnector{settings: settings, bqClient: client}
}

func (c *BigQueryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := NewConn(ctx, c.settings, c.bqClient)

	if err != nil {
		return nil, err
	}

	return conn, nil
}

// Close is called by database/sql when the *sql.DB opened with this connector is closed.
func (c *BigQueryConnector) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *BigQueryConnector) Driver() driver.Driver {
	return &Driver{}
}

// Ping the BigQuery service and make sure it's reachable
func (c *Conn) Ping(ctx context.Context) (err error) {
	q := c.client.Query("SELECT 1")
	logger := log.DefaultLogger.FromContext(ctx)

	q.DryRun = true
	job, err := q.Run(ctx)

	if err != nil {
		// Categorize the error for a consistent, actionable message. Only the
		// category (not the raw error) is logged server-side: the raw message
		// can carry project/dataset/service-account identifiers.
		category := utils.CategorizeConnectionError(err)
		logger.Warn("BigQuery connection check failed", "category", string(category), "authenticationType", c.cfg.AuthenticationType)

		statusCode := 0
		gcpMsg := ""
		if gErr, ok := errors.AsType[*googleapi.Error](err); ok {
			statusCode = gErr.Code
			if gErr.Message != "" {
				gcpMsg = ": " + gErr.Message
			}
		}

		isTokenForwarding := c.cfg.AuthenticationType == "forwardOAuthIdentity" ||
			c.cfg.AuthenticationType == "workloadIdentityFederation"
		// Workload Identity Federation with an application identity gets its token
		// from the identity provider itself, so token failures are described with the
		// shared messages from grafana-google-sdk-go.
		isWIFApp := c.cfg.AuthenticationType == tokenprovider.AuthTypeWIFApp
		if isWIFApp {
			if msg, ok := tokenprovider.WIFAppTokenErrorMessage(err); ok {
				return backend.DownstreamErrorf("[%s] %s", category, msg)
			}
		}
		if statusCode == 403 && (isTokenForwarding || isWIFApp) {
			return backend.DownstreamErrorf("[%s] connected to BigQuery but missing permissions to run queries%s. Verify the authenticated principal has bigquery.jobs.create on the project and bigquery.dataViewer on the dataset/table", category, gcpMsg)
		} else if statusCode == 401 && isWIFApp {
			return backend.DownstreamErrorf("[%s] Google rejected the Workload Identity Federation (application) token%s. %s", category, gcpMsg, tokenprovider.WIFAppUnauthorizedHint)
		} else if statusCode == 401 && isTokenForwarding {
			return backend.DownstreamErrorf("[%s] unauthorized to connect to BigQuery%s. Verify the identity token is valid and not expired", category, gcpMsg)
		}
		return fmt.Errorf("[%s] %w", category, err)
	}

	logger.Info("Successful Ping", "status", job.LastStatus().State)
	return
}

// Deprecated: Drivers should implement QueryerContext instead.
func (c *Conn) Query(query string) (rows driver.Rows, err error) {
	return c.queryContext(context.Background(), query)
}

func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.queryContext(ctx, query)
}

func (c *Conn) queryContext(ctx context.Context, query string) (driver.Rows, error) {
	if err := c.enforceAllowedDatasets(ctx, query); err != nil {
		return nil, err
	}

	q := c.client.Query(query)
	q.Location = c.client.Location

	q.Labels = c.headersAsLabels(ctx)

	if c.cfg.MaxBytesBilled > 0 {
		q.MaxBytesBilled = c.cfg.MaxBytesBilled
	}

	job, err := q.Run(ctx)
	if err != nil {
		return nil, err
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return nil, err
	}
	if err := status.Err(); err != nil {
		return nil, err
	}
	recordUsage(ctx, status.Statistics)
	rowsIterator, err := job.Read(ctx)
	if err != nil {
		return nil, backend.DownstreamError(err)
	}

	log.DefaultLogger.Debug("Executed query", "usingStorageAPI", rowsIterator.IsAccelerated())

	res := &rows{
		rs: resultSet{},
	}
	for {
		var row []bq.Value
		err := rowsIterator.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, backend.DownstreamError(err)
		}
		res.rs.data = append(res.rs.data, row)
	}

	for _, column := range rowsIterator.Schema {
		res.columns = append(res.columns, column.Name)
		res.fieldSchemas = append(res.fieldSchemas, column)
		res.types = append(res.types, fmt.Sprintf("%v", column.Type))
	}

	return res, nil
}

// Prepare is stubbed out and not used
func (c *Conn) Prepare(query string) (stmt driver.Stmt, err error) {
	stmt = NewStmt(query, c)
	return
}

// Begin  is stubbed out and not used
func (c *Conn) Begin() (driver.Tx, error) {
	return newTx(c)
}

// Close closes the connection
func (c *Conn) Close() (err error) {
	if c.closed {
		return nil
	}
	if c.bad {
		return driver.ErrBadConn
	}
	c.closed = true
	// BigQuery advises not to close the client. Closing it will cause storage API reads to fail. See [bq.Client.Close()](https://pkg.go.dev/cloud.google.com/go/bigquery#Client.Close)
	return nil
}
