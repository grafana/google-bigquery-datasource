package bigquery

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/grafana/google-bigquery-datasource/pkg/bigquery/types"
	"github.com/grafana/grafana-google-sdk-go/pkg/tokenprovider"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/httpclient"
	"golang.org/x/oauth2"
)

const (
	bigQueryRoute        = "bigQuery"
	resourceManagerRoute = "cloudresourcemanager"
	BigQueryScope        = "https://www.googleapis.com/auth/bigquery"
)

type routeInfo struct {
	method string
	scopes []string
}

type accessTokenError struct {
	err error
}

func (e *accessTokenError) Error() string { return e.err.Error() }

func (e *accessTokenError) Unwrap() error { return e.err }

type accessTokenProvider struct {
	tokenprovider.TokenProvider
	acquiring chan struct{}
}

func newAccessTokenProvider(provider tokenprovider.TokenProvider) *accessTokenProvider {
	return &accessTokenProvider{TokenProvider: provider, acquiring: make(chan struct{}, 1)}
}

func (p *accessTokenProvider) GetAccessToken(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case p.acquiring <- struct{}{}:
	}

	// Some SDK token sources do not honor cancellation. Let the caller stop
	// waiting while keeping at most one acquisition in progress per client.
	type tokenResult struct {
		token string
		err   error
	}
	result := make(chan tokenResult, 1)
	go func() {
		defer func() { <-p.acquiring }()
		if err := ctx.Err(); err != nil {
			result <- tokenResult{err: err}
			return
		}
		token, err := p.TokenProvider.GetAccessToken(withTokenRequestContext(ctx))
		result <- tokenResult{token: token, err: err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case acquired := <-result:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if acquired.err != nil {
			return "", &accessTokenError{err: acquired.err}
		}
		return acquired.token, nil
	}
}

// The JWT token source uses PostForm, which creates its own request context.
// Bind OAuth token requests to the caller's context at the transport instead.
func withTokenRequestContext(ctx context.Context) context.Context {
	client := *oauth2.NewClient(ctx, nil)
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = httpclient.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return transport.RoundTrip(req.WithContext(ctx))
	})
	return context.WithValue(ctx, oauth2.HTTPClient, &client)
}

var routes = map[string]routeInfo{
	bigQueryRoute: {
		method: "GET",
		scopes: []string{BigQueryScope,
			"https://www.googleapis.com/auth/drive",
			"https://www.googleapis.com/auth/bigquery.insertdata",
			"https://www.googleapis.com/auth/cloud-platform",
			"https://www.googleapis.com/auth/cloud-platform.read-only",
			"https://www.googleapis.com/auth/devstorage.full_control",
			"https://www.googleapis.com/auth/devstorage.read_only",
			"https://www.googleapis.com/auth/devstorage.read_write"},
	},
	resourceManagerRoute: {
		method: "GET",
		scopes: []string{"https://www.googleapis.com/auth/cloudplatformprojects"},
	},
}

func getMiddleware(settings types.BigQuerySettings, routePath string, opts httpclient.Options) (httpclient.Middleware, error) {
	providerConfig := tokenprovider.Config{
		RoutePath:         routePath,
		RouteMethod:       routes[routePath].method,
		DataSourceID:      settings.DatasourceId,
		DataSourceUpdated: settings.Updated,
		Scopes:            routes[routePath].scopes,
	}

	var provider tokenprovider.TokenProvider
	switch settings.AuthenticationType {
	case "gce":
		if settings.UsingImpersonation {
			providerConfig.TargetPrincipal = settings.ServiceAccountToImpersonate
			provider = tokenprovider.NewImpersonatedGceAccessTokenProvider(providerConfig)
		} else {
			provider = tokenprovider.NewGceAccessTokenProvider(providerConfig)
		}

	case tokenprovider.AuthTypeWIFApp:
		tokenClient, err := newWIFAppTokenHTTPClient(opts)
		if err != nil {
			return nil, err
		}
		providerConfig.WIFAppConfig = &tokenprovider.WIFAppConfig{
			PoolProvider:        settings.WorkloadIdentityPoolProvider,
			ServiceAccountEmail: settings.WifServiceAccountEmail,
			IdpTokenURL:         settings.WifIdpTokenURL,
			IdpClientID:         settings.WifIdpClientID,
			IdpClientSecret:     settings.WifIdpClientSecret,
			IdpScopes:           settings.WifIdpScopes,
			HTTPClient:          tokenClient,
		}
		wifProvider, err := tokenprovider.NewWIFAppAccessTokenProvider(providerConfig)
		if err != nil {
			// A settings problem the user has to fix. The message names the settings
			// involved and reads the same as in the other Google data sources.
			return nil, backend.DownstreamError(errors.New(tokenprovider.WIFAppConfigErrorMessage(err)))
		}
		provider = wifProvider

	case "forwardOAuthIdentity", "workloadIdentityFederation":
		// Token forwarding is handled by newHTTPClient; getMiddleware should not be
		// reached for these auth types.
		return nil, fmt.Errorf("auth type %q does not use a token provider middleware", settings.AuthenticationType)

	case "jwt":
		fallthrough
	default:
		err := validateDataSourceSettings(settings)

		if err != nil {
			return nil, err
		}
		if settings.UsingImpersonation {
			providerConfig.TargetPrincipal = settings.ServiceAccountToImpersonate
			providerConfig.JwtTokenConfig = &tokenprovider.JwtTokenConfig{
				Email:      settings.ClientEmail,
				URI:        settings.TokenUri,
				PrivateKey: []byte(settings.PrivateKey),
			}
			provider = tokenprovider.NewImpersonatedJwtAccessTokenProvider(providerConfig)
		} else {
			providerConfig.JwtTokenConfig = &tokenprovider.JwtTokenConfig{
				Email:      settings.ClientEmail,
				URI:        settings.TokenUri,
				PrivateKey: []byte(settings.PrivateKey),
			}
			provider = tokenprovider.NewJwtAccessTokenProvider(providerConfig)
		}
	}

	return tokenprovider.AuthMiddleware(newAccessTokenProvider(provider)), nil
}

func newHTTPClient(settings types.BigQuerySettings, opts httpclient.Options, route string) (*http.Client, error) {
	if settings.AuthenticationType == "workloadIdentityFederation" && settings.WorkloadIdentityPoolProvider == "" {
		return nil, fmt.Errorf("workloadIdentityFederation requires workloadIdentityPoolProvider to be configured")
	}

	if settings.OAuthPassthroughEnabled {
		opts.ForwardHTTPHeaders = true

		// We need to set the Accept-Encoding header to identity to avoid the
		// compression of the response. This is a workaround for the issue https://github.com/googleapis/google-api-go-client/issues/219
		opts.Header.Set("Accept-Encoding", "identity")

		return httpclient.New(opts)
	}
	m, err := getMiddleware(settings, route, opts)
	if err != nil {
		return nil, err
	}

	opts.Middlewares = append(opts.Middlewares, m)
	return httpclient.New(opts)
}

// newWIFAppTokenHTTPClient returns the client for the Workload Identity
// Federation token calls (identity provider, STS, IAM Credentials). It keeps the
// data source's TLS, timeout and proxy settings, but none of its middlewares, so
// custom headers and other request changes meant for the Google APIs are not
// sent to the identity provider.
func newWIFAppTokenHTTPClient(opts httpclient.Options) (*http.Client, error) {
	opts.Middlewares = []httpclient.Middleware{}
	opts.ConfigureMiddleware = nil
	opts.ForwardHTTPHeaders = false
	transport, err := httpclient.GetTransport(opts)
	if err != nil {
		return nil, fmt.Errorf("creating the workload identity federation token client: %w", err)
	}
	return &http.Client{Transport: transport}, nil
}

func validateDataSourceSettings(settings types.BigQuerySettings) error {
	if settings.DefaultProject == "" || settings.ClientEmail == "" || settings.PrivateKey == "" || settings.TokenUri == "" {
		return fmt.Errorf("datasource is missing authentication details")
	}
	return nil
}
