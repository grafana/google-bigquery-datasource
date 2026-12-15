package types

import (
	"context"
	"time"

	bq "cloud.google.com/go/bigquery"
)

const PluginID = "grafana-bigquery-datasource"

type BigQuerySettings struct {
	DatasourceId                 int64  `json:"datasourceId"`
	ClientEmail                  string `json:"clientEmail"`
	DefaultProject               string `json:"defaultProject"`
	FlatRateProject              string `json:"flatRateProject"`
	TokenUri                     string `json:"tokenUri"`
	QueryPriority                string `json:"queryPriority"`
	ProcessingLocation           string `json:"processingLocation"`
	MaxBytesBilled               int64  `json:"MaxBytesBilled,omitempty"`
	RestrictToAccessibleDatasets bool   `json:"restrictToAccessibleDatasets,omitempty"`
	AdditionalAllowedDatasets    string `json:"additionalAllowedDatasets,omitempty"`
	JobLabelUser                 bool   `json:"jobLabelUser,omitempty"`
	// EnableSecureSocksProxy is written by Grafana's SecureSocksProxySettings
	// editor and consumed by core when it builds the datasource HTTP client, not
	// by this plugin. Declared so the settings model covers every jsonData key,
	// and lenient so a loosely typed provisioned value cannot fail the unmarshal
	// and take the datasource down. See lenient.go.
	EnableSecureSocksProxy      LenientBool `json:"enableSecureSocksProxy,omitempty"`
	Updated                     time.Time
	AuthenticationType          string `json:"authenticationType"`
	PrivateKeyPath              string `json:"privateKeyPath"`
	ServiceEndpoint             string `json:"serviceEndpoint"`
	UsingImpersonation          bool   `json:"usingImpersonation"`
	ServiceAccountToImpersonate string `json:"serviceAccountToImpersonate"`
	OAuthPassthroughEnabled     bool   `json:"oauthPassThru"`

	// Workload Identity Federation fields (read by Grafana Cloud's auth middleware)
	WorkloadIdentityPoolProvider string `json:"workloadIdentityPoolProvider"`
	WifServiceAccountEmail       string `json:"wifServiceAccountEmail"`

	// Workload Identity Federation with an application identity (wifIdentityMode
	// "application", or authenticationType "workloadIdentityFederationApp"): the
	// plugin gets the identity provider token with the OAuth2 client credentials
	// grant. The client secret is stored in secureJsonData.wifIdpClientSecret.
	WifIdentityMode string   `json:"wifIdentityMode"`
	WifIdpTokenURL  string   `json:"wifIdpTokenUrl"`
	WifIdpClientID  string   `json:"wifIdpClientId"`
	WifIdpScopes    []string `json:"wifIdpScopes"`

	// Saved in secure JSON
	PrivateKey         string `json:"-"`
	WifIdpClientSecret string `json:"-"`
}

type ConnectionSettings struct {
	AuthenticationType string
	Location           string
	Project            string
	Dataset            string
	MaxBytesBilled     int64
	EnableStorageAPI   bool
	JobLabelUser       bool

	RestrictToAccessibleDatasets bool
	AdditionalAllowedDatasets    []string
	// AccessibleProjects returns the GCP projects the data source credentials
	// can enumerate. Set by the datasource when RestrictToAccessibleDatasets
	// is enabled.
	AccessibleProjects func(ctx context.Context) ([]string, error)
}
type TableFieldSchema struct {
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Type        bq.FieldType `json:"type"`
	Repeated    bool         `json:"repeated"`
	Schema      TableSchema  `json:"schema,omitempty"`
}

type TableSchema []*TableFieldSchema

type TimePartitioning struct {
	// Defines the partition interval type.  Supported values are "DAY" or "HOUR".
	Type bq.TimePartitioningType `json:"type,omitempty"`

	// The amount of time to keep the storage for a partition.
	// If the duration is empty (0), the data in the partitions do not expire.
	Expiration time.Duration `json:"expiration,omitempty"`

	// If empty, the table is partitioned by pseudo column '_PARTITIONTIME'; if set, the
	// table is partitioned by this field. The field must be a top-level TIMESTAMP or
	// DATE field. Its mode must be NULLABLE or REQUIRED.
	Field string `json:"field,omitempty"`

	// If set to true, queries that reference this table must specify a
	// partition filter (e.g. a WHERE clause) that can be used to eliminate
	// partitions. Used to prevent unintentional full data scans on large
	// partitioned tables.
	// DEPRECATED: use the top-level RequirePartitionFilter in TableMetadata.
	RequirePartitionFilter bool `json:"requirePartitionFilter,omitempty"`
}

type RangePartitioning struct {
	// The field by which the table is partitioned.
	// This field must be a top-level field, and must be typed as an
	// INTEGER/INT64.
	Field string `json:"field,omitempty"`
	// The details of how partitions are mapped onto the integer range.
	Range *bq.RangePartitioningRange `json:"range,omitempty"`
}

type TableMetadataResponse struct {
	Schema                 TableSchema       `json:"schema,omitempty"`
	TimePartitioning       TimePartitioning  `json:"timePartitioning,omitempty"`
	RangePartitioning      RangePartitioning `json:"rangePartitioning,omitempty"`
	RequirePartitionFilter bool              `json:"requirePartitionFilter,omitempty"`
}
