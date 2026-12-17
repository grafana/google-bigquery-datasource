package bigquery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	bq "cloud.google.com/go/bigquery"
	"cloud.google.com/go/compute/metadata"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/api"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/driver"
	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/sqlds/v5/catalog"
	"golang.org/x/oauth2"
	"google.golang.org/api/dataplex/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const (
	catalogSearchSource   = "google-knowledge-catalog"
	catalogSearchPageSize = 50
	maxCatalogSearchPages = 5
	maxCatalogSchemas     = catalog.DefaultLimit
	// maxCatalogProjectScopes bounds the Knowledge Catalog searches one request
	// makes, one per allowed project.
	maxCatalogProjectScopes      = 10
	catalogEnrichmentTimeout     = 5 * time.Second
	maxCatalogProjectFilterBytes = 1024
	catalogDataplexAPI           = "dataplex.googleapis.com"
	catalogResourceManagerAPI    = "cloudresourcemanager.googleapis.com"
	gceMetadataService           = "metadata.google.internal"
	catalogViewEntryType         = "/bigquery-view"
)

var _ catalog.Searcher = (*BigQueryDatasource)(nil)

var (
	catalogProjectFilterPattern = regexp.MustCompile(`^[a-z0-9-]+(\|[a-z0-9-]+)*$`)
	catalogDatasetIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	// catalogEntryTypes maps each kind to its Knowledge Catalog type predicate.
	catalogEntryTypes = []struct {
		kind      catalog.EntryKind
		predicate string
	}{
		{catalog.KindSchema, "type=dataset"},
		{catalog.KindTable, "type=table"},
		{catalog.KindView, "type=view"},
	}
)

// catalogSearchScope is one Knowledge Catalog search. An empty name searches
// the organization of the search project.
type catalogSearchScope struct {
	name   string
	filter string
}

type catalogHit struct {
	entry                             catalog.Entry
	project, dataset, table, location string
}

// SearchCatalog searches Knowledge Catalog for the BigQuery datasets, tables
// and views the data source can query.
func (s *BigQueryDatasource) SearchCatalog(ctx context.Context, req catalog.SearchRequest) (*catalog.SearchResponse, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, &catalog.SearchError{Reason: catalog.ReasonInvalidRequest, Err: errors.New("query is required")}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = catalog.DefaultLimit
	}
	limit = min(limit, catalog.MaxLimit)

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

	response := &catalog.SearchResponse{
		Results: []catalog.Entry{},
		Source:  catalogSearchSource,
		Ranking: catalog.RankingSemantic,
	}
	scopes, allowlist, incomplete, err := s.catalogSearchScopes(ctx, config, settings, project, req.Scope)
	if err != nil {
		return nil, catalogSearchError(ctx, catalogResourceManagerAPI, err)
	}
	response.Incomplete = incomplete
	if len(scopes) == 0 {
		return response, nil
	}

	service, err := s.getCatalogService(ctx, config, settings)
	if err != nil {
		return nil, err
	}
	searchCtx := ctx
	if settings.OAuthPassthroughEnabled {
		parts := strings.Fields(req.Headers.Get(backend.OAuthIdentityTokenHeaderName))
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			searchCtx = context.WithValue(ctx, dataplexAuthorizationKey{}, "Bearer "+parts[1])
		}
	}
	var schema string
	if req.Scope != nil {
		schema = req.Scope.Schema
	}
	keep := func(hit catalogHit) bool {
		return (schema == "" || hit.dataset == schema) && (allowlist == nil || allowlist.Allows(hit.project, hit.dataset))
	}

	hits, incomplete, err := s.searchCatalogScopes(searchCtx, service, "projects/"+project+"/locations/global",
		catalogSearchQuery(query, req.Kinds, schema), scopes, limit, keep)
	if err != nil {
		return nil, err
	}
	response.Incomplete = response.Incomplete || incomplete

	enrichmentTimeout := catalogEnrichmentTimeout
	if deadline, ok := ctx.Deadline(); ok {
		// Reserve part of the remaining request time for returning the search results.
		enrichmentTimeout = min(enrichmentTimeout, time.Until(deadline)/2)
	}
	enrichmentCtx, cancel := context.WithTimeout(ctx, enrichmentTimeout)
	defer cancel()
	s.enrichCatalogResults(enrichmentCtx, project, hits)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, hit := range hits {
		if len(req.Kinds) > 0 && !slices.Contains(req.Kinds, hit.entry.Kind) {
			// BigQuery metadata showed that a table entry is a view. Another
			// match might have taken its place.
			response.Incomplete = true
			continue
		}
		response.Results = append(response.Results, hit.entry)
	}
	return response, nil
}

func catalogSearchQuery(query string, kinds []catalog.EntryKind, schema string) string {
	predicates := make([]string, 0, len(catalogEntryTypes))
	for _, entryType := range catalogEntryTypes {
		if len(kinds) == 0 || slices.Contains(kinds, entryType.kind) {
			predicates = append(predicates, entryType.predicate)
		}
	}
	query += " system=bigquery (" + strings.Join(predicates, " OR ") + ")"
	if catalogDatasetIDPattern.MatchString(schema) {
		// parent matches the tables and views in the dataset, and name the
		// dataset itself, whose parent is the project. Both match substrings,
		// so the caller still checks the exact dataset.
		query += " (parent:" + schema + " OR (type=dataset name:" + schema + "))"
	}
	return query
}

// catalogSearchScopes returns the searches that cover the projects the data
// source can query. Knowledge Catalog searches the organization of the search
// project unless a search names a project, so restricted data sources search
// each allowed project, which may belong to another organization. It returns
// the allowlist that results must match, or nil when results are not
// restricted.
func (s *BigQueryDatasource) catalogSearchScopes(ctx context.Context, config *backend.DataSourceInstanceSettings, settings types.BigQuerySettings, project string, requested *catalog.Scope) ([]catalogSearchScope, *driver.DatasetAllowlist, bool, error) {
	var requestedProject string
	if requested != nil {
		requestedProject = requested.Catalog
	}
	if !settings.RestrictToAccessibleDatasets {
		if requestedProject != "" {
			return []catalogSearchScope{{name: "projects/" + requestedProject}}, nil, false, nil
		}
		return []catalogSearchScope{{}}, nil, false, nil
	}

	datasets := parseAllowedDatasets(settings.AdditionalAllowedDatasets)
	accessible, err := s.accessibleProjects(ctx, *config, settings)
	allowlist := driver.NewDatasetAllowlist(accessible, datasets, project)
	projectIDs := allowlist.ProjectIDs()
	incomplete := false
	if err != nil {
		if len(projectIDs) == 0 {
			return nil, nil, false, fmt.Errorf("could not list accessible projects for catalog search: %w", err)
		}
		s.logger.FromContext(ctx).Warn("Catalog search using a partial project list", "error", err)
		incomplete = true
	}

	if requestedProject != "" {
		if !slices.Contains(projectIDs, requestedProject) {
			return nil, &allowlist, incomplete, nil
		}
		return []catalogSearchScope{{name: "projects/" + requestedProject}}, &allowlist, incomplete, nil
	}

	if len(projectIDs) <= maxCatalogProjectScopes {
		// Search the search project first so its results lead when ranks tie.
		if i := slices.Index(projectIDs, project); i > 0 {
			projectIDs = slices.Concat([]string{project}, projectIDs[:i], projectIDs[i+1:])
		}
		scopes := make([]catalogSearchScope, len(projectIDs))
		for i, id := range projectIDs {
			scopes[i] = catalogSearchScope{name: "projects/" + id}
		}
		return scopes, &allowlist, incomplete, nil
	}

	// Too many projects to search one by one. Search the organization, and
	// each project that only has allowed datasets, as an administrator is
	// likely to have added those from another organization. Accessible
	// projects in other organizations aren't searched, and nothing says which
	// those are, so the results may be missing matches.
	incomplete = true
	organization := catalogSearchScope{}
	// Dataplex projectid predicates match substrings. This narrows the search
	// while the allowlist enforces exact project and dataset IDs.
	if filter := strings.Join(projectIDs, "|"); len(filter) <= maxCatalogProjectFilterBytes && catalogProjectFilterPattern.MatchString(filter) {
		organization.filter = "projectid:(" + filter + ")"
	}
	scopes := []catalogSearchScope{organization}
	datasetProjects := driver.NewDatasetAllowlist(nil, datasets, project).ProjectIDs()
	for _, id := range datasetProjects {
		if slices.Contains(accessible, id) {
			continue
		}
		if len(scopes) == maxCatalogProjectScopes {
			break
		}
		scopes = append(scopes, catalogSearchScope{name: "projects/" + id})
	}
	return scopes, &allowlist, incomplete, nil
}

type catalogScopeSearch struct {
	scope     catalogSearchScope
	pageToken string
	hits      []catalogHit
	seen      map[string]bool
	done      bool
	succeeded bool
	err       error
}

// searchCatalogScopes pages through each scope in rounds, in parallel, until
// each has limit results or no more pages, within a shared page budget. It
// returns the results of the scopes in turn, so each scope keeps its ranking.
func (s *BigQueryDatasource) searchCatalogScopes(ctx context.Context, service *dataplex.Service, parent, query string, scopes []catalogSearchScope, limit int, keep func(catalogHit) bool) ([]catalogHit, bool, error) {
	searches := make([]*catalogScopeSearch, len(scopes))
	for i, scope := range scopes {
		searches[i] = &catalogScopeSearch{scope: scope, seen: make(map[string]bool, limit)}
	}

	incomplete := false
	budget := maxCatalogSearchPages + len(scopes) - 1
	for budget > 0 {
		var round []*catalogScopeSearch
		for _, search := range searches {
			if !search.done && len(round) < budget {
				round = append(round, search)
			}
		}
		if len(round) == 0 {
			break
		}
		budget -= len(round)

		pages := make([]*dataplex.GoogleCloudDataplexV1SearchEntriesResponse, len(round))
		errs := make([]error, len(round))
		var wg sync.WaitGroup
		for i, search := range round {
			wg.Go(func() {
				pages[i], errs[i] = searchCatalogPage(ctx, service, parent, query, search.scope, search.pageToken)
			})
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		for i, search := range round {
			page, err := pages[i], errs[i]
			if err != nil {
				search.err, search.done = err, true
				continue
			}
			search.succeeded = true
			incomplete = incomplete || len(page.Unreachable) > 0
			for _, result := range page.Results {
				hit, ok := catalogSearchHit(result)
				if !ok || search.seen[hit.entry.Name] || !keep(hit) {
					continue
				}
				search.seen[hit.entry.Name] = true
				search.hits = append(search.hits, hit)
				if len(search.hits) == limit {
					break
				}
			}
			search.pageToken = page.NextPageToken
			search.done = search.pageToken == "" || len(search.hits) == limit
		}
	}

	var firstErr error
	succeeded, outOfBudget := false, false
	for _, search := range searches {
		succeeded = succeeded || search.succeeded
		if search.err != nil && firstErr == nil {
			firstErr = search.err
		}
		outOfBudget = outOfBudget || !search.done
	}
	if !succeeded {
		return nil, false, catalogSearchError(ctx, catalogDataplexAPI, firstErr)
	}
	if firstErr != nil {
		s.logger.FromContext(ctx).Warn("Catalog search skipped projects that failed", "error", firstErr)
		incomplete = true
	}

	hits := make([]catalogHit, 0, limit)
	seen := make(map[string]bool, limit)
	for i := 0; len(hits) < limit; i++ {
		more := false
		for _, search := range searches {
			if i >= len(search.hits) {
				continue
			}
			more = true
			if hit := search.hits[i]; !seen[hit.entry.Name] && len(hits) < limit {
				seen[hit.entry.Name] = true
				hits = append(hits, hit)
			}
		}
		if !more {
			break
		}
	}
	// With more scopes than limit, the later scopes' hits don't fit, and a
	// narrower scope could find them.
	for _, search := range searches {
		if len(search.hits) > 0 && !seen[search.hits[0].entry.Name] {
			incomplete = true
			break
		}
	}
	// Searches still running when the page budget ran out only matter when
	// they leave the results short.
	incomplete = incomplete || (outOfBudget && len(hits) < limit)
	return hits, incomplete, nil
}

func searchCatalogPage(ctx context.Context, service *dataplex.Service, parent, query string, scope catalogSearchScope, pageToken string) (*dataplex.GoogleCloudDataplexV1SearchEntriesResponse, error) {
	if scope.filter != "" {
		query += " " + scope.filter
	}
	call := service.Projects.Locations.SearchEntries(parent).
		Context(ctx).
		Query(query).
		SemanticSearch(true).
		OrderBy("relevance").
		PageSize(catalogSearchPageSize).
		Fields("results(dataplexEntry(name,entryType,entrySource(displayName,description,location)))", "nextPageToken", "unreachable")
	if scope.name != "" {
		call.Scope(scope.name)
	}
	if pageToken != "" {
		call.PageToken(pageToken)
	}
	return call.Do()
}

// catalogSearchError reports a failed Google API call, made to service, with
// the shared catalog search reasons.
func catalogSearchError(ctx context.Context, service string, err error) error {
	logger := backend.Logger.FromContext(ctx)
	if tokenErr, ok := errors.AsType[*accessTokenError](err); ok {
		status := http.StatusInternalServerError
		service := ""
		if googleErr, ok := errors.AsType[*googleapi.Error](tokenErr); ok {
			status = googleErr.Code
			_, service = catalogErrorDetails(googleErr, "")
		} else if metadataErr, ok := errors.AsType[*metadata.Error](tokenErr); ok {
			status = metadataErr.Code
			service = gceMetadataService
		} else if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](tokenErr); ok && retrieveErr.Response != nil {
			status = retrieveErr.Response.StatusCode
			if request := retrieveErr.Response.Request; request != nil && request.URL != nil {
				service = request.URL.Hostname()
			}
		}
		// catalog.Handler answers a status outside 400-599 with the reason's status.
		const message = "could not acquire a Google Cloud access token"
		logger.Warn(message, "code", status, "service", service)
		return &catalog.SearchError{
			StatusCode: status,
			Reason:     catalog.ReasonCredentialAcquisitionFailed,
			Service:    service,
			Err:        errors.New(message),
		}
	}

	googleErr, ok := errors.AsType[*googleapi.Error](err)
	if !ok {
		return err
	}
	reason, service := catalogErrorDetails(googleErr, service)
	message := googleErr.Message
	if message == "" {
		message = http.StatusText(googleErr.Code)
	}
	logger.Warn("Catalog search failed", "code", googleErr.Code, "reason", reason, "service", service, "error", message)
	return &catalog.SearchError{StatusCode: googleErr.Code, Reason: reason, Service: service, Err: errors.New(message)}
}

func catalogErrorDetails(googleErr *googleapi.Error, service string) (catalog.ErrorReason, string) {
	switch googleErr.Code {
	case http.StatusUnauthorized:
		return catalog.ReasonAuthenticationRequired, service
	case http.StatusTooManyRequests:
		return catalog.ReasonRateLimited, service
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
				return catalog.ReasonInsufficientScope, service
			case "SERVICE_DISABLED":
				return catalog.ReasonServiceDisabled, service
			}
		}
		return catalog.ReasonPermissionDenied, service
	default:
		return "", service
	}
}

// enrichCatalogResults reads BigQuery metadata for the hits with the client
// of the search project. A client can read metadata in any project, and one
// client keeps results that name many projects from each caching another.
func (s *BigQueryDatasource) enrichCatalogResults(ctx context.Context, project string, hits []catalogHit) {
	client, clientErr := s.getApi(ctx, project, "")
	datasetDescriptions := make(map[string]string)
	for _, hit := range hits {
		if hit.entry.Kind == catalog.KindSchema && hit.entry.Description != "" {
			datasetDescriptions[hit.entry.Name] = hit.entry.Description
		}
	}

	schemasFetched := 0
	for i := range hits {
		hit := &hits[i]
		if hit.entry.Kind == catalog.KindSchema {
			continue
		}
		hit.entry.ColumnsStatus = catalog.ColumnsNotFetched
		if schemasFetched == maxCatalogSchemas || ctx.Err() != nil {
			continue
		}
		schemasFetched++
		hit.entry.ColumnsStatus = catalog.ColumnsUnavailable
		var metadata *types.TableMetadataResponse
		err := clientErr
		if err == nil {
			metadata, err = client.GetTableSchemaInProject(ctx, hit.project, hit.dataset, hit.table)
		}
		if err != nil {
			if ctx.Err() == nil {
				s.logger.FromContext(ctx).Warn("Failed to fetch catalog result schema", "table", hit.entry.Name, "error", err)
			}
		} else {
			if metadata.Type != "" {
				hit.entry.Attributes = withCatalogAttribute(hit.entry.Attributes, "tableType", string(metadata.Type))
			}
			if metadata.Type == bq.ViewTable || metadata.Type == bq.MaterializedView {
				hit.entry.Kind = catalog.KindView
			}
			if hit.entry.Description == "" {
				hit.entry.Description = metadata.Description
			}
			if len(metadata.Schema) > 0 {
				hit.entry.ColumnsStatus = catalog.ColumnsAvailable
				hit.entry.Columns = catalogColumns(metadata.Schema)
			}
		}

		datasetName := hit.project + "." + hit.dataset
		if _, found := datasetDescriptions[datasetName]; !found && clientErr == nil && ctx.Err() == nil {
			datasetDescriptions[datasetName] = s.catalogDatasetDescription(ctx, client, *hit)
		}
	}

	for i := range hits {
		hit := &hits[i]
		if hit.entry.Kind != catalog.KindSchema {
			hit.entry.ParentDescription = datasetDescriptions[hit.project+"."+hit.dataset]
		}
	}
}

func catalogColumns(schema types.TableSchema) []catalog.Column {
	if len(schema) == 0 {
		return nil
	}
	columns := make([]catalog.Column, 0, len(schema))
	for _, field := range schema {
		if field == nil {
			continue
		}
		columnType := string(field.Type)
		if field.Type == bq.RecordFieldType {
			columnType = "STRUCT"
		}
		if field.Repeated {
			columnType = "ARRAY<" + columnType + ">"
		}
		columns = append(columns, catalog.Column{
			Name:        field.Name,
			Type:        columnType,
			Description: field.Description,
			Fields:      catalogColumns(field.Schema),
		})
	}
	return columns
}

func (s *BigQueryDatasource) catalogDatasetDescription(ctx context.Context, client *api.API, hit catalogHit) string {
	metadata, err := client.Client.DatasetInProject(hit.project, hit.dataset).MetadataWithOptions(ctx, bq.WithDatasetView(bq.DatasetMetadataView))
	if err != nil {
		// Access to a table can be granted independently of access to its dataset.
		s.logger.FromContext(ctx).Debug("Catalog dataset metadata unavailable", "project", hit.project, "dataset", hit.dataset, "error", err)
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

func catalogSearchHit(result *dataplex.GoogleCloudDataplexV1SearchEntriesResult) (catalogHit, bool) {
	if result == nil || result.DataplexEntry == nil {
		return catalogHit{}, false
	}
	entry := result.DataplexEntry
	match := catalogBigQueryEntryName.FindStringSubmatch(entry.Name)
	if match == nil {
		return catalogHit{}, false
	}

	hit := catalogHit{location: match[1], project: match[2], dataset: match[3], table: match[4]}
	hit.entry = catalog.Entry{
		Kind: catalog.KindSchema,
		Name: hit.project + "." + hit.dataset,
		Path: []string{hit.project, hit.dataset},
	}
	if hit.table != "" {
		hit.entry.Kind = catalog.KindTable
		if strings.HasSuffix(entry.EntryType, catalogViewEntryType) {
			hit.entry.Kind = catalog.KindView
		}
		hit.entry.Name += "." + hit.table
		hit.entry.Path = append(hit.entry.Path, hit.table)
	}
	if source := entry.EntrySource; source != nil {
		hit.entry.Description = source.Description
		if source.Location != "" {
			hit.location = source.Location
		}
		hit.entry.Attributes = withCatalogAttribute(hit.entry.Attributes, "displayName", source.DisplayName)
	}
	hit.entry.Attributes = withCatalogAttribute(hit.entry.Attributes, "location", hit.location)
	return hit, true
}

func withCatalogAttribute(attributes map[string]string, key, value string) map[string]string {
	if value == "" {
		return attributes
	}
	if attributes == nil {
		attributes = make(map[string]string)
	}
	attributes[key] = value
	return attributes
}
