package bigquery

import (
	"context"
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
	dataplexRoute        = "dataplex"
	BigQueryScope        = "https://www.googleapis.com/auth/bigquery"
	dataplexReadScope    = "https://www.googleapis.com/auth/dataplex.readonly"
)

type routeInfo struct {
	method string
	scopes []string
}

type dataplexAuthorizationKey struct{}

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
	dataplexRoute: {
		method: http.MethodPost,
		scopes: []string{dataplexReadScope},
	},
}

func getMiddleware(settings types.BigQuerySettings, routePath string) (httpclient.Middleware, error) {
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

	if settings.OAuthPassthroughEnabled && (opts.BasicAuth != nil || len(opts.Header.Values(backend.OAuthIdentityTokenHeaderName)) > 0) {
		return nil, fmt.Errorf("remove Basic Auth and any configured Authorization header to forward OAuth tokens")
	}
	if route == dataplexRoute {
		// The configured headers can contain credentials for a private BigQuery endpoint.
		opts.Header = make(http.Header)
		opts.BasicAuth = nil
		if opts.TLS != nil {
			// Use public roots and hostname verification for Dataplex. Retain
			// the TLS version policy set by Grafana.
			opts.TLS = &httpclient.TLSOptions{MinVersion: opts.TLS.MinVersion, MaxVersion: opts.TLS.MaxVersion}
		}
	}

	if settings.OAuthPassthroughEnabled {
		// Dataplex uses only the caller's bearer token from the resource request.
		opts.ForwardHTTPHeaders = route != dataplexRoute

		// We need to set the Accept-Encoding header to identity to avoid the
		// compression of the response. This is a workaround for the issue https://github.com/googleapis/google-api-go-client/issues/219
		opts.Header.Set("Accept-Encoding", "identity")
	} else {
		middleware, err := getMiddleware(settings, route)
		if err != nil {
			return nil, err
		}
		opts.Middlewares = append(opts.Middlewares, middleware)
	}

	client, err := httpclient.New(opts)
	if err != nil || route != dataplexRoute {
		return client, err
	}
	// The transport adds credentials to each request, so keep the client on
	// the Dataplex endpoint instead of following redirects.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if settings.OAuthPassthroughEnabled {
		// The generated client logs request headers before reaching the transport.
		// Attach the bearer to a copy so it stays out of those logs.
		transport := client.Transport
		client.Transport = httpclient.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if authorization, _ := req.Context().Value(dataplexAuthorizationKey{}).(string); authorization != "" {
				req = req.Clone(req.Context())
				req.Header.Set(backend.OAuthIdentityTokenHeaderName, authorization)
			}
			return transport.RoundTrip(req)
		})
	}
	return client, nil
}

func validateDataSourceSettings(settings types.BigQuerySettings) error {
	if settings.DefaultProject == "" || settings.ClientEmail == "" || settings.PrivateKey == "" || settings.TokenUri == "" {
		return fmt.Errorf("datasource is missing authentication details")
	}
	return nil
}
