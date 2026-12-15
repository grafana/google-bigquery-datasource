package driver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	bq "cloud.google.com/go/bigquery"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
)

// BigQuery reports at most 50 referenced tables in query statistics; beyond
// that the list is incomplete and dataset access cannot be verified.
const maxReportedReferencedTables = 50

// Statement types for which dry-run statistics cannot be trusted to list every
// referenced table (multi-statement scripts, dynamic SQL, procedure calls).
var allowlistDeniedStatementTypes = map[string]bool{
	"SCRIPT":            true,
	"EXECUTE_IMMEDIATE": true,
	"CALL":              true,
}

// CheckAllowedDatasets verifies that every table referenced by a query, as
// reported by a dry run, either belongs to one of the accessible projects or
// to one of the additionally allowed datasets. Dataset entries are either
// "project.dataset" or a bare "dataset", which is qualified with
// defaultProject. It fails closed when the referenced tables cannot be
// reliably determined.
func CheckAllowedDatasets(stats *bq.QueryStatistics, accessibleProjects []string, additionalDatasets []string, defaultProject string) error {
	if stats == nil {
		return fmt.Errorf("could not determine the tables referenced by the query: this data source restricts which datasets can be queried")
	}
	if allowlistDeniedStatementTypes[stats.StatementType] {
		return fmt.Errorf("multi-statement scripts, EXECUTE IMMEDIATE and procedure calls are not supported because this data source restricts which datasets can be queried; run each statement as a separate query")
	}
	if len(stats.ReferencedTables) >= maxReportedReferencedTables {
		return fmt.Errorf("the query references too many tables (%d or more) to verify dataset access for this data source; split it into smaller queries that each reference fewer tables", maxReportedReferencedTables)
	}

	allowlist := NewDatasetAllowlist(accessibleProjects, additionalDatasets, defaultProject)
	for _, table := range stats.ReferencedTables {
		if !allowlist.Allows(table.ProjectID, table.DatasetID) {
			err := fmt.Errorf("the query references table %q, which is outside the projects accessible to this data source and not in its additional allowed datasets", table.ProjectID+"."+table.DatasetID+"."+table.TableID)
			if len(allowlist.skippedBareEntries) > 0 {
				err = fmt.Errorf("%s (the allowed dataset entries %q were ignored because the data source has no default project to qualify them with; use the project.dataset form)", err, strings.Join(allowlist.skippedBareEntries, ", "))
			}
			return err
		}
	}
	return nil
}

// DatasetAllowlist matches whole accessible projects and individual allowed datasets.
type DatasetAllowlist struct {
	projects           map[string]bool
	datasets           map[string]bool
	skippedBareEntries []string
}

// NewDatasetAllowlist builds an allowlist from whole accessible projects and
// additionally allowed datasets. Dataset entries are either "project.dataset"
// or a bare "dataset", which is qualified with defaultProject. Bare entries
// are skipped when defaultProject is empty.
func NewDatasetAllowlist(accessibleProjects, additionalDatasets []string, defaultProject string) DatasetAllowlist {
	allowlist := DatasetAllowlist{
		projects: make(map[string]bool, len(accessibleProjects)),
		datasets: make(map[string]bool, len(additionalDatasets)),
	}
	for _, project := range accessibleProjects {
		allowlist.projects[project] = true
	}
	for _, entry := range additionalDatasets {
		if !strings.Contains(entry, ".") {
			if defaultProject == "" {
				allowlist.skippedBareEntries = append(allowlist.skippedBareEntries, entry)
				continue
			}
			entry = defaultProject + "." + entry
		}
		allowlist.datasets[entry] = true
	}
	return allowlist
}

// Allows reports whether the dataset is in an accessible project or is one of
// the additionally allowed datasets.
func (a DatasetAllowlist) Allows(project, dataset string) bool {
	return a.projects[project] || a.datasets[project+"."+dataset]
}

// ProjectIDs returns the projects covered by the allowlist.
func (a DatasetAllowlist) ProjectIDs() []string {
	projects := make(map[string]bool, len(a.projects)+len(a.datasets))
	maps.Copy(projects, a.projects)
	for dataset := range a.datasets {
		// Split from the end to support domain-scoped project IDs.
		if i := strings.LastIndexByte(dataset, '.'); i > 0 && i < len(dataset)-1 {
			projects[dataset[:i]] = true
		}
	}
	delete(projects, "")
	return slices.Sorted(maps.Keys(projects))
}

// enforceAllowedDatasets dry-runs the query and rejects it if it references
// tables outside the projects accessible to the data source and the
// additionally allowed datasets. It is a no-op when the restriction is not
// enabled.
func (c *Conn) enforceAllowedDatasets(ctx context.Context, query string) error {
	if !c.cfg.RestrictToAccessibleDatasets {
		return nil
	}

	q := c.client.Query(query)
	q.DryRun = true
	q.Location = c.client.Location
	q.Labels = c.headersAsLabels(ctx)

	job, err := q.Run(ctx)
	if err != nil {
		// The real run would fail with the same error; surface it directly.
		return err
	}

	var stats *bq.QueryStatistics
	if status := job.LastStatus(); status != nil && status.Statistics != nil {
		stats, _ = status.Statistics.Details.(*bq.QueryStatistics)
	}

	// Use verified projects and explicitly allowed datasets even if project
	// enumeration fails after returning some results.
	var accessibleProjects []string
	var projectsErr error
	if c.cfg.AccessibleProjects != nil {
		accessibleProjects, projectsErr = c.cfg.AccessibleProjects(ctx)
	}

	checkErr := CheckAllowedDatasets(stats, accessibleProjects, c.cfg.AdditionalAllowedDatasets, c.cfg.Project)
	if checkErr != nil && projectsErr != nil {
		checkErr = fmt.Errorf("%s (could not list accessible projects: %s)", checkErr, projectsErr)
	}
	if checkErr != nil {
		return backend.DownstreamError(checkErr)
	}
	return nil
}
