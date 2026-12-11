package bigquery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	bq "cloud.google.com/go/bigquery"
	"cloud.google.com/go/compute/metadata"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/driver"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/utils"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"golang.org/x/oauth2"
	"google.golang.org/api/dataplex/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const (
	defaultCatalogSearchLimit    = 5
	maxCatalogSearchLimit        = 20
	catalogSearchPageSize        = 50
	maxCatalogSearchPages        = 5
	maxCatalogSchemas            = defaultCatalogSearchLimit
	catalogEnrichmentTimeout     = 5 * time.Second
	maxCatalogProjectFilterBytes = 1024
	catalogDataplexAPI           = "dataplex.googleapis.com"
	catalogResourceManagerAPI    = "cloudresourcemanager.googleapis.com"
	gceMetadataService           = "metadata.google.internal"
)

var (
	catalogProjectFilterPattern = regexp.MustCompile(`^[a-z0-9-]+(\|[a-z0-9-]+)*$`)
	errInvalidCatalogSearch     = errors.New("invalid catalog search")
)

type SearchCatalogArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type SearchCatalogResponse struct {
	Results    []CatalogSearchResult `json:"results"`
	Incomplete bool                  `json:"incomplete,omitempty"`
}

type CatalogSearchResult struct {
	Kind               string            `json:"kind"`
	Name               string            `json:"name"`
	Project            string            `json:"project"`
	Dataset            string            `json:"dataset"`
	Table              string            `json:"table,omitempty"`
	TableType          bq.TableType      `json:"tableType,omitempty"`
	Location           string            `json:"location"`
	DisplayName        string            `json:"displayName,omitempty"`
	Description        string            `json:"description,omitempty"`
	DatasetDescription string            `json:"datasetDescription,omitempty"`
	SchemaStatus       string            `json:"schemaStatus,omitempty"`
	Schema             types.TableSchema `json:"schema,omitempty"`
}

type catalogAPIError struct {
	service string
	err     error
}

func (e *catalogAPIError) Error() string { return e.err.Error() }

func (e *catalogAPIError) Unwrap() error { return e.err }

func catalogErrorResponse(ctx context.Context, err error) (utils.ErrorResponse, int) {
	tokenErr, ok := errors.AsType[*accessTokenError](err)
	if !ok {
		response, status := utils.HandleError(ctx, err, "searching BigQuery catalog")
		response.Reason, response.Service = catalogErrorDetails(err)
		return response, status
	}

	status := http.StatusInternalServerError
	_, service := catalogErrorDetails(tokenErr)
	if googleErr, ok := errors.AsType[*googleapi.Error](tokenErr); ok {
		status = googleErr.Code
	} else if metadataErr, ok := errors.AsType[*metadata.Error](tokenErr); ok {
		status = metadataErr.Code
		service = gceMetadataService
	} else if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](tokenErr); ok && retrieveErr.Response != nil {
		status = retrieveErr.Response.StatusCode
		if request := retrieveErr.Response.Request; request != nil && request.URL != nil {
			service = request.URL.Hostname()
		}
	}
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusInternalServerError
	}
	const message = "Could not acquire a Google Cloud access token"
	backend.Logger.FromContext(ctx).Warn(message, "code", status, "service", service)
	return utils.ErrorResponse{
		Error:   message,
		Message: message,
		Code:    status,
		Source:  backend.ErrorSourceFromHTTPStatus(status),
		Reason:  "credential_acquisition_failed",
		Service: service,
	}, status
}

func catalogErrorDetails(err error) (reason, service string) {
	if apiErr, ok := errors.AsType[*catalogAPIError](err); ok {
		service = apiErr.service
	}
	googleErr, ok := errors.AsType[*googleapi.Error](err)
	if !ok {
		return "", service
	}
	switch googleErr.Code {
	case http.StatusUnauthorized:
		return "authentication_required", service
	case http.StatusForbidden:
		// Google APIs use 403 for insufficient scopes, a disabled API, and
		// permission failures. ErrorInfo distinguishes these cases.
		for _, detail := range googleErr.Details {
			info, ok := detail.(map[string]any)
			if !ok || info["@type"] != "type.googleapis.com/google.rpc.ErrorInfo" || info["domain"] != "googleapis.com" {
				continue
			}
			metadata, _ := info["metadata"].(map[string]any)
			if name, _ := metadata["service"].(string); name != "" {
				service = name
			}
			switch info["reason"] {
			case "ACCESS_TOKEN_SCOPE_INSUFFICIENT":
				return "insufficient_scope", service
			case "SERVICE_DISABLED":
				return "api_disabled", service
			}
		}
		return "permission_denied", service
	default:
		return "", service
	}
}

func (s *BigQueryDatasource) SearchCatalog(ctx context.Context, args SearchCatalogArgs, authorization string) (*SearchCatalogResponse, error) {
	args.Query = strings.TrimSpace(args.Query)
	if args.Query == "" {
		return nil, fmt.Errorf("%w: query is required", errInvalidCatalogSearch)
	}
	if args.Limit == 0 {
		args.Limit = defaultCatalogSearchLimit
	}
	if args.Limit < 1 || args.Limit > maxCatalogSearchLimit {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", errInvalidCatalogSearch, maxCatalogSearchLimit)
	}

	config := getDatasourceSettings(ctx)
	if config == nil {
		return nil, fmt.Errorf("missing datasource settings in context")
	}
	settings, err := loadSettings(config)
	if err != nil {
		return nil, err
	}

	project := settings.DefaultProject
	if project == "" && settings.AuthenticationType == "gce" {
		project, err = gceDefaultProject(ctx)
		if err != nil {
			return nil, fmt.Errorf("could not resolve the catalog search project: %w", err)
		}
	}
	if project == "" {
		return nil, fmt.Errorf("catalog search requires a default project")
	}

	response := &SearchCatalogResponse{Results: make([]CatalogSearchResult, 0, args.Limit)}
	query := args.Query + " system=bigquery (type=dataset OR type=table OR type=view)"
	var allowlist *driver.DatasetAllowlist
	var scope string
	if settings.RestrictToAccessibleDatasets {
		datasets := parseAllowedDatasets(settings.AdditionalAllowedDatasets)
		projects, err := s.accessibleProjects(ctx, *config, settings)
		allowed := driver.NewDatasetAllowlist(projects, datasets, project)
		projectIDs := allowed.ProjectIDs()
		if err != nil {
			if len(projectIDs) == 0 {
				return nil, &catalogAPIError{
					service: catalogResourceManagerAPI,
					err:     fmt.Errorf("could not list accessible projects for catalog search: %w", err),
				}
			}
			s.logger.FromContext(ctx).Warn("Catalog search using a partial project list", "error", err)
			response.Incomplete = true
		}
		allowlist = &allowed
		switch len(projectIDs) {
		case 0:
			return response, nil
		case 1:
			scope = "projects/" + projectIDs[0]
		default:
			// Dataplex projectid predicates match substrings. This narrows multi-project
			// searches while the allowlist below enforces exact project and dataset IDs.
			filter := strings.Join(projectIDs, "|")
			if len(filter) <= maxCatalogProjectFilterBytes && catalogProjectFilterPattern.MatchString(filter) {
				query += " projectid:(" + filter + ")"
			}
		}
	}

	service, err := s.getCatalogService(ctx, config, settings)
	if err != nil {
		return nil, err
	}
	call := service.Projects.Locations.SearchEntries("projects/"+project+"/locations/global").
		Context(ctx).
		Query(query).
		SemanticSearch(true).
		OrderBy("relevance").
		PageSize(catalogSearchPageSize).
		Fields("results(dataplexEntry(name,entrySource(displayName,description,location)))", "nextPageToken", "unreachable")
	if settings.OAuthPassthroughEnabled {
		parts := strings.Fields(authorization)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			call.Context(context.WithValue(ctx, dataplexAuthorizationKey{}, "Bearer "+parts[1]))
		}
	}
	if scope != "" {
		call.Scope(scope)
	}

	seen := make(map[string]bool, args.Limit)
	var pageToken string
	for range maxCatalogSearchPages {
		page, err := call.Do()
		if err != nil {
			return nil, &catalogAPIError{service: catalogDataplexAPI, err: err}
		}
		response.Incomplete = response.Incomplete || len(page.Unreachable) > 0
		for _, entry := range page.Results {
			hit, ok := catalogSearchResult(entry)
			if !ok || seen[hit.Name] || (allowlist != nil && !allowlist.Allows(hit.Project, hit.Dataset)) {
				continue
			}
			response.Results = append(response.Results, hit)
			seen[hit.Name] = true
			if len(response.Results) == args.Limit {
				break
			}
		}
		pageToken = page.NextPageToken
		if pageToken == "" || len(response.Results) == args.Limit {
			break
		}
		call.PageToken(pageToken)
	}
	if pageToken != "" && len(response.Results) < args.Limit {
		response.Incomplete = true
	}

	enrichmentTimeout := catalogEnrichmentTimeout
	if deadline, ok := ctx.Deadline(); ok {
		// Reserve part of the remaining request time for returning the search results.
		enrichmentTimeout = min(enrichmentTimeout, time.Until(deadline)/2)
	}
	enrichmentCtx, cancel := context.WithTimeout(ctx, enrichmentTimeout)
	defer cancel()
	s.enrichCatalogResults(enrichmentCtx, response.Results)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return response, nil
}

func (s *BigQueryDatasource) enrichCatalogResults(ctx context.Context, results []CatalogSearchResult) {
	datasetDescriptions := make(map[string]string)
	for _, hit := range results {
		if hit.Kind == "dataset" && hit.Description != "" {
			datasetDescriptions[hit.Name] = hit.Description
		}
	}

	schemasFetched := 0
	for i := range results {
		hit := &results[i]
		if hit.Kind == "dataset" {
			continue
		}
		hit.SchemaStatus = "not_fetched"
		if schemasFetched == maxCatalogSchemas || ctx.Err() != nil {
			continue
		}
		schemasFetched++
		hit.SchemaStatus = "unavailable"
		metadata, err := s.TableSchema(ctx, TableSchemaArgs{
			Project: hit.Project, Dataset: hit.Dataset, Table: hit.Table, Location: hit.Location,
		})
		if err != nil {
			if ctx.Err() == nil {
				s.logger.FromContext(ctx).Warn("Failed to fetch catalog result schema", "table", hit.Name, "error", err)
			}
		} else {
			hit.TableType = metadata.Type
			if hit.Description == "" {
				hit.Description = metadata.Description
			}
			if len(metadata.Schema) > 0 {
				hit.SchemaStatus = "available"
				hit.Schema = metadata.Schema
			}
		}

		datasetName := hit.Project + "." + hit.Dataset
		if _, found := datasetDescriptions[datasetName]; !found && ctx.Err() == nil {
			datasetDescriptions[datasetName] = s.catalogDatasetDescription(ctx, *hit)
		}
	}

	for i := range results {
		hit := &results[i]
		if hit.Kind == "table" {
			hit.DatasetDescription = datasetDescriptions[hit.Project+"."+hit.Dataset]
		}
	}
}

func (s *BigQueryDatasource) catalogDatasetDescription(ctx context.Context, hit CatalogSearchResult) string {
	client, err := s.getApi(ctx, hit.Project, hit.Location)
	if err != nil {
		s.logger.FromContext(ctx).Warn("Failed to create BigQuery client for catalog dataset metadata", "error", err)
		return ""
	}
	metadata, err := client.Client.Dataset(hit.Dataset).MetadataWithOptions(ctx, bq.WithDatasetView(bq.DatasetMetadataView))
	if err != nil {
		// Access to a table can be granted independently of access to its dataset.
		s.logger.FromContext(ctx).Debug("Catalog dataset metadata unavailable", "project", hit.Project, "dataset", hit.Dataset, "error", err)
		return ""
	}
	return metadata.Description
}

func (s *BigQueryDatasource) getCatalogService(ctx context.Context, config *backend.DataSourceInstanceSettings, settings types.BigQuerySettings) (*dataplex.Service, error) {
	s.catalogServiceMu.Lock()
	defer s.catalogServiceMu.Unlock()

	if s.catalogService != nil {
		return s.catalogService, nil
	}
	opts, err := config.HTTPClientOptions(ctx)
	if err != nil {
		return nil, err
	}
	client, err := newHTTPClient(settings, opts, dataplexRoute)
	if err != nil {
		return nil, err
	}
	s.catalogService, err = dataplex.NewService(ctx, option.WithHTTPClient(client))
	return s.catalogService, err
}

// Use the system entry name to identify BigQuery datasets, tables, and views. The
// outer Dataplex project can be numeric, so use the embedded BigQuery project ID.
var catalogBigQueryEntryName = regexp.MustCompile(
	`^projects/[a-z0-9.:-]+/locations/([A-Za-z0-9-]+)/entryGroups/@bigquery/entries/` +
		`bigquery\.googleapis\.com/projects/([a-z0-9.:-]+)/datasets/([A-Za-z0-9_]+)(?:/tables/([\p{L}\p{M}\p{N}\p{Pc}\p{Pd}\p{Zs}]+))?$`,
)

func catalogSearchResult(result *dataplex.GoogleCloudDataplexV1SearchEntriesResult) (CatalogSearchResult, bool) {
	if result == nil || result.DataplexEntry == nil {
		return CatalogSearchResult{}, false
	}
	entry := result.DataplexEntry
	match := catalogBigQueryEntryName.FindStringSubmatch(entry.Name)
	if match == nil {
		return CatalogSearchResult{}, false
	}

	location, project, dataset, table := match[1], match[2], match[3], match[4]
	hit := CatalogSearchResult{
		Kind:     "dataset",
		Name:     project + "." + dataset,
		Project:  project,
		Dataset:  dataset,
		Table:    table,
		Location: location,
	}
	if table != "" {
		hit.Kind = "table"
		hit.Name += "." + table
	}
	if source := entry.EntrySource; source != nil {
		hit.DisplayName = source.DisplayName
		hit.Description = source.Description
		if source.Location != "" {
			hit.Location = source.Location
		}
	}
	return hit, true
}
