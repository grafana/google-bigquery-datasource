package bigquery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-google-sdk-go/pkg/utils"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"golang.org/x/oauth2/google"
)

// Settings - data loaded from grafana settings database

type Credentials struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

// loadSettings will read and validate Settings from the DataSourceInstanceSettings
func loadSettings(config *backend.DataSourceInstanceSettings) (types.BigQuerySettings, error) {
	settings := types.BigQuerySettings{}
	err := json.Unmarshal(config.JSONData, &settings)
	if err != nil {
		return settings, fmt.Errorf("could not unmarshal DataSourceInfo json: %w", err)
	}

	settings.PrivateKey, err = utils.GetPrivateKey(config)
	if err != nil {
		return settings, err
	}

	settings.DatasourceId = config.ID
	settings.Updated = config.Updated

	if tokenprovider.IsWIFApplicationIdentity(settings.AuthenticationType, settings.WifIdentityMode) {
		// Both spellings select the same mode. The editor sets oauthPassThru for every
		// WIF data source, but an application identity does not forward the caller's token.
		settings.AuthenticationType = tokenprovider.AuthTypeWIFApp
		settings.OAuthPassthroughEnabled = false
		settings.WifIdpClientSecret = config.DecryptedSecureJSONData[tokenprovider.WIFAppClientSecretKey]
	}

	return settings, nil
}

func gceDefaultProject(ctx context.Context) (string, error) {
	// ADC discovery provides the project ID. The API client acquires its token
	// when it sends a request.
	credentials, err := google.FindDefaultCredentials(ctx)
	if err != nil {
		return "", err
	}
	return credentials.ProjectID, nil
}

func getConnectionSettings(settings types.BigQuerySettings, queryArgs *ConnectionArgs, isQueryArgsSet bool) types.ConnectionSettings {
	connectionSettings := types.ConnectionSettings{
		Project:            settings.DefaultProject,
		Location:           settings.ProcessingLocation,
		AuthenticationType: settings.AuthenticationType,
		MaxBytesBilled:     settings.MaxBytesBilled,
		JobLabelUser:       settings.JobLabelUser,

		RestrictToAccessibleDatasets: settings.RestrictToAccessibleDatasets,
		AdditionalAllowedDatasets:    parseAllowedDatasets(settings.AdditionalAllowedDatasets),
	}

	// We want to set the location to empty string only if query args are set
	if isQueryArgsSet {
		connectionSettings.Location = queryArgs.Location
	}

	if queryArgs.Dataset != "" {
		connectionSettings.Dataset = queryArgs.Dataset
	}

	if queryArgs.EnableStorageAPI {
		connectionSettings.EnableStorageAPI = queryArgs.EnableStorageAPI
	}

	return connectionSettings
}

// parseAllowedDatasets splits the comma-separated allowlist from the data source
// settings into trimmed, non-empty entries. Returns nil when the allowlist is
// not configured.
func parseAllowedDatasets(raw string) []string {
	var allowed []string
	for _, entry := range strings.Split(raw, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			allowed = append(allowed, entry)
		}
	}
	return allowed
}
