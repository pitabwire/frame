package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pitabwire/util"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	oauth2source "github.com/pitabwire/frame/v3/client/oauth2"
	"github.com/pitabwire/frame/v3/config"
)

const (
	defaultHTTPTimeoutSeconds     = 30
	defaultHTTPIdleTimeoutSeconds = 90

	defaultMaxRetryAttempts = 3
	defaultMinRetryDuration = 100 * time.Millisecond

	// http.DefaultTransport ships with MaxIdleConnsPerHost=2 which forces
	// every concurrent caller past the second to negotiate a fresh TCP
	// connection per request. At any real service-to-service load that
	// floods the upstream's accept queue and produces "connection reset
	// by peer" on most requests. These defaults are tuned for a busy
	// worker pool (the materializer / writer fan-outs in production)
	// without holding pathologically many idle sockets per host.
	defaultMaxIdleConnsPerHost = 64
	defaultMaxIdleConns        = 256
)

var (
	ErrWorkloadAPITargetPathRequiresTrustDomain = errors.New(
		"workload API target path requires a trust domain",
	)
	ErrWorkloadAPIH2CIncompatible = errors.New(
		"workload API mTLS cannot be combined with h2c",
	)
	ErrWorkloadAPITransportUnsupported = errors.New(
		"workload API mTLS requires *http.Transport",
	)
)

type RetryPolicy struct {
	MaxAttempts int
	Backoff     func(attempt int) time.Duration
}

// HTTPOption configures HTTP client behavior.
// It can be used to configure timeout, transport, and other HTTP client settings.
type HTTPOption func(*httpConfig)

// httpConfig holds HTTP client configuration.
type httpConfig struct {
	timeout       time.Duration
	transport     http.RoundTripper
	jar           http.CookieJar
	checkRedirect func(req *http.Request, via []*http.Request) error
	idleTimeout   time.Duration
	enableH2C     bool

	cliCredCfg  *clientcredentials.Config
	tokenSource oauth2.TokenSource
	noAuth      bool

	traceRequests       bool
	traceRequestHeaders bool

	retryPolicy            *RetryPolicy
	retryPolicyConfigured  bool
	workloadAPIRequested   bool
	workloadAPITrustDomain string
	workloadAPITargetID    string
	workloadAPITargetPath  string
}

func (hc *httpConfig) process(ctx context.Context, opts ...HTTPOption) {
	for _, opt := range opts {
		opt(hc)
	}

	if hc.workloadAPITrustDomain == "" {
		hc.workloadAPITrustDomain = resolveWorkloadAPITrustDomain(ctx)
	}

	// When workload API target path was requested but no trust domain is
	// configured anywhere (env, context, explicit option), silently skip
	// workload API — the SPIFFE infrastructure simply isn't deployed.
	if hc.workloadAPIRequested &&
		hc.workloadAPITargetID == "" &&
		hc.workloadAPITargetPath != "" &&
		hc.workloadAPITrustDomain == "" {
		hc.workloadAPIRequested = false
		hc.workloadAPITargetPath = ""
	}

	if hc.workloadAPITargetID == "" &&
		hc.workloadAPITargetPath != "" &&
		hc.workloadAPITrustDomain != "" {
		hc.workloadAPITargetID = buildWorkloadAPITargetID(
			hc.workloadAPITrustDomain,
			hc.workloadAPITargetPath,
		)
	}

	if hc.retryPolicy == nil {
		hc.retryPolicy = &RetryPolicy{
			MaxAttempts: defaultMaxRetryAttempts,
			Backoff: func(attempt int) time.Duration {
				return time.Duration(attempt*attempt) * defaultMinRetryDuration
			},
		}
	}
}

// WithHTTPTimeout sets the request timeout.
func WithHTTPTimeout(timeout time.Duration) HTTPOption {
	return func(c *httpConfig) {
		c.timeout = timeout
	}
}

// WithHTTPTransport sets the HTTP transport.
//
// Frame wraps the transport in otelhttp and redacts credential query
// parameters from the url.full span attribute. If transport is already an
// otelhttp transport (from otelhttp.NewTransport), Frame uses it as-is and cannot insert that
// redaction: build it as otelhttp.NewTransport(yourInner) yourself only if
// your URLs never carry secrets in the query string, or pass the inner
// transport and let Frame add otelhttp.
func WithHTTPTransport(transport http.RoundTripper) HTTPOption {
	return func(c *httpConfig) {
		c.transport = transport
	}
}

// WithHTTPCookieJar sets the cookie jar.
func WithHTTPCookieJar(jar http.CookieJar) HTTPOption {
	return func(c *httpConfig) {
		c.jar = jar
	}
}

// WithHTTPCheckRedirect sets the redirect policy.
func WithHTTPCheckRedirect(checkRedirect func(req *http.Request, via []*http.Request) error) HTTPOption {
	return func(c *httpConfig) {
		c.checkRedirect = checkRedirect
	}
}

// WithHTTPIdleTimeout sets the idle timeout.
func WithHTTPIdleTimeout(timeout time.Duration) HTTPOption {
	return func(c *httpConfig) {
		c.idleTimeout = timeout
	}
}

// WithHTTPEnableH2C sets the enable h2c option to active.
func WithHTTPEnableH2C() HTTPOption {
	return func(c *httpConfig) {
		c.enableH2C = true
	}
}

// WithHTTPClientCredentials the client credentials the client can utilize.
func WithHTTPClientCredentials(cfg *clientcredentials.Config) HTTPOption {
	return func(c *httpConfig) {
		c.cliCredCfg = cfg
	}
}

// WithHTTPNoAuth returns a client with NO outbound OAuth/bearer auth, even
// when the service is configured for client-credentials/private-key-JWT. Use
// it for calls to EXTERNAL APIs that authenticate with their own scheme (e.g.
// an API key in the Authorization header) — the service's OAuth bearer would
// otherwise be auto-attached and clobber that header. The client keeps every
// other manager benefit (OTEL tracing, retry, connection pooling).
func WithHTTPNoAuth() HTTPOption {
	return func(c *httpConfig) {
		c.noAuth = true
	}
}

// WithHTTPTraceRequests enables or disables request logging.
func WithHTTPTraceRequests() HTTPOption {
	return func(c *httpConfig) {
		c.traceRequests = true
	}
}

// WithHTTPTraceRequestHeaders enables or disables header logging.
func WithHTTPTraceRequestHeaders() HTTPOption {
	return func(c *httpConfig) {
		c.traceRequestHeaders = true
	}
}

// WithHTTPRetryPolicy setts required retry policy.
func WithHTTPRetryPolicy(retryPolicy *RetryPolicy) HTTPOption {
	return func(c *httpConfig) {
		c.retryPolicyConfigured = true
		c.retryPolicy = retryPolicy
	}
}

// WithHTTPWorkloadAPITargetID configures SPIFFE mTLS for outbound calls and
// authorizes the exact upstream SPIFFE ID.
func WithHTTPWorkloadAPITargetID(targetID string) HTTPOption {
	return func(c *httpConfig) {
		c.workloadAPIRequested = true
		c.workloadAPITargetID = strings.TrimSpace(targetID)
	}
}

// WithHTTPWorkloadAPITargetPath configures SPIFFE mTLS for an upstream path
// within the configured trust domain.
func WithHTTPWorkloadAPITargetPath(targetPath string) HTTPOption {
	return func(c *httpConfig) {
		c.workloadAPIRequested = true
		c.workloadAPITargetPath = strings.TrimSpace(targetPath)
	}
}

// WithHTTPWorkloadAPITrustDomain configures trust-domain-wide SPIFFE mTLS.
// Prefer exact target IDs or target paths for service-to-service traffic.
func WithHTTPWorkloadAPITrustDomain(trustDomain string) HTTPOption {
	return func(c *httpConfig) {
		c.workloadAPIRequested = true
		c.workloadAPITrustDomain = strings.TrimSpace(trustDomain)
	}
}

// NewHTTPClient creates a new HTTP client with the provided options.
func NewHTTPClient(ctx context.Context, opts ...HTTPOption) *http.Client {
	client, _ := newHTTPClient(ctx, opts...)
	return client
}

func newHTTPClient(ctx context.Context, opts ...HTTPOption) (*http.Client, error) {
	cfg := &httpConfig{
		timeout:     time.Duration(defaultHTTPTimeoutSeconds) * time.Second,
		idleTimeout: time.Duration(defaultHTTPIdleTimeoutSeconds) * time.Second,
		transport:   http.DefaultTransport,
	}

	// Seed defaults from the in-context configuration when it implements
	// ConfigurationHTTPClient. This is what lets services tune the
	// outbound timeout via HTTP_CLIENT_TIMEOUT without writing code —
	// critical for inference clients whose downstream latency exceeds
	// the 30s default. Explicit WithHTTPTimeout / WithHTTPIdleTimeout
	// options still win because cfg.process(...) applies them next.
	if httpCfg, ok := config.FromContext[any](ctx).(config.ConfigurationHTTPClient); ok {
		if t := httpCfg.GetHTTPClientTimeout(); t > 0 {
			cfg.timeout = t
		}
		if t := httpCfg.GetHTTPClientIdleTimeout(); t > 0 {
			cfg.idleTimeout = t
		}
	}

	cfg.process(ctx, opts...)

	base, closeIdleFn, err := prepareBaseTransport(ctx, cfg)
	if err != nil {
		return newErrorHTTPClient(cfg, err), err
	}

	if !isOTelHTTPTransport(base) {
		base = otelhttp.NewTransport(spanURLRedactingTransport{inner: base})
	}

	base = newResilientTransport(base, cfg.retryPolicy)

	if cfg.traceRequests {
		base = NewLoggingTransport(base,
			WithTransportLogRequests(true),
			WithTransportLogResponses(true),
			WithTransportLogHeaders(cfg.traceRequestHeaders),
			WithTransportLogBody(false))
	}

	if closeIdleFn != nil {
		base = closeIdleTransport{
			inner:       base,
			closeIdleFn: closeIdleFn,
		}
	}

	client := &http.Client{
		Transport:     base,
		Timeout:       cfg.timeout,
		Jar:           cfg.jar,
		CheckRedirect: cfg.checkRedirect,
	}

	tokenClient := &http.Client{
		Transport:     base,
		Timeout:       cfg.timeout,
		Jar:           cfg.jar,
		CheckRedirect: cfg.checkRedirect,
	}

	// WithHTTPNoAuth opts out of all outbound OAuth: keep the base transport
	// (OTEL/retry/logging) but attach no bearer, so an external API's own
	// Authorization header (e.g. an API key) survives.
	if !cfg.noAuth {
		client, err = applyOutboundOAuth(ctx, cfg, client, tokenClient, base)
		if err != nil {
			return newErrorHTTPClient(cfg, err), err
		}
	}

	return client, nil
}

// applyOutboundOAuth resolves the configured service token source (when no
// explicit token source / client credentials were supplied) and wraps the
// client with the appropriate OAuth transport. Split out of newHTTPClient so
// the WithHTTPNoAuth guard stays flat.
func applyOutboundOAuth(
	ctx context.Context,
	cfg *httpConfig,
	client, tokenClient *http.Client,
	base http.RoundTripper,
) (*http.Client, error) {
	if cfg.tokenSource == nil && cfg.cliCredCfg == nil {
		ts, err := resolveConfiguredTokenSource(ctx, tokenClient)
		if err != nil {
			return nil, err
		}
		cfg.tokenSource = ts
	}

	if cfg.tokenSource != nil {
		// Product OAuth in Authorization, then Cloud Run IAM via
		// X-Serverless-Authorization when a Google ID token is available
		// (GCE/Cloud Run metadata). Cluster-internal HTTP is unchanged.
		oauthTransport := &oauth2.Transport{
			Base:   base,
			Source: oauth2.ReuseTokenSource(nil, cfg.tokenSource),
		}
		client.Transport = oauth2CloseIdleTransport{
			inner: &cloudRunIAMTransport{inner: oauthTransport},
			base:  base,
		}
	}

	if cfg.cliCredCfg != nil {
		oauth2Ctx := context.WithValue(ctx, oauth2.HTTPClient, client)
		client = cfg.cliCredCfg.Client(oauth2Ctx)
		// clientcredentials.Client also needs dual-auth for Cloud Run hosts.
		if client.Transport != nil {
			client.Transport = &cloudRunIAMTransport{inner: client.Transport}
		}
	}

	return client, nil
}

//nolint:nilnil // nil TokenSource with nil error means "not configured"
func resolveConfiguredTokenSource(
	ctx context.Context,
	httpClient *http.Client,
) (oauth2.TokenSource, error) {
	oauthCfg, ok := config.FromContext[any](ctx).(config.ConfigurationOAUTH2)
	if !ok {
		return nil, nil
	}

	method := strings.TrimSpace(oauthCfg.GetOauth2TokenEndpointAuthMethod())
	if method == "" {
		return nil, nil
	}

	return oauth2source.NewTokenSource(ctx, httpClient, oauthCfg)
}

func newErrorHTTPClient(cfg *httpConfig, err error) *http.Client {
	if cfg == nil {
		cfg = &httpConfig{}
	}

	return &http.Client{
		Transport:     errorTransport{err: err},
		Timeout:       cfg.timeout,
		Jar:           cfg.jar,
		CheckRedirect: cfg.checkRedirect,
	}
}

func resolveWorkloadAPITrustDomain(ctx context.Context) string {
	cfg := config.FromContext[any](ctx)
	workloadCfg, ok := cfg.(config.ConfigurationWorkloadAPI)
	if !ok {
		return ""
	}

	return strings.TrimSpace(workloadCfg.GetTrustedDomain())
}

func prepareBaseTransport(ctx context.Context, cfg *httpConfig) (http.RoundTripper, func(), error) {
	base := cfg.transport
	transport, ok := base.(*http.Transport)
	if !ok {
		if cfg.workloadAPIRequested {
			return nil, nil, ErrWorkloadAPITransportUnsupported
		}
		if cfg.enableH2C {
			util.Log(ctx).Warn("ignoring h2c configuration for non-http transport")
		}
		return base, nil, nil
	}

	transport = transport.Clone()

	// http.DefaultTransport sets MaxIdleConnsPerHost=2 which is far too
	// low for service-to-service traffic at any meaningful concurrency:
	// past 2 in-flight requests to the same host every additional caller
	// opens (and tears down) a fresh TCP connection, eventually flooding
	// the upstream's accept queue with TIME_WAITs and producing "read:
	// connection reset by peer" on every request. Production materializer
	// → Manticore traffic hit exactly this. Bump to a value that lets a
	// busy worker keep its keep-alive pool warm without holding pathologically
	// many idle connections. Callers that hand-craft a Transport via
	// WithHTTPTransport keep their explicit settings — we only raise the
	// pool when the caller is using a near-default transport.
	if transport.MaxIdleConnsPerHost <= http.DefaultMaxIdleConnsPerHost {
		transport.MaxIdleConnsPerHost = defaultMaxIdleConnsPerHost
	}
	if transport.MaxIdleConns < defaultMaxIdleConns {
		transport.MaxIdleConns = defaultMaxIdleConns
	}

	if cfg.workloadAPIRequested {
		if cfg.enableH2C {
			return nil, nil, ErrWorkloadAPIH2CIncompatible
		}

		tlsConfig, source, err := newWorkloadAPIMTLSClientConfig(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}

		transport.TLSClientConfig = tlsConfig
		managed := newManagedTransport(transport, source)
		return managed, managed.CloseIdleConnections, nil
	}

	if cfg.enableH2C {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		transport.Protocols = protocols
	}

	if cfg.idleTimeout > 0 {
		transport.IdleConnTimeout = cfg.idleTimeout
	}

	return transport, nil, nil
}

func newWorkloadAPIMTLSClientConfig(
	ctx context.Context,
	cfg *httpConfig,
) (*tls.Config, *workloadapi.X509Source, error) {
	if cfg == nil {
		return nil, nil, errors.New("http config is required")
	}

	authorizer, err := newWorkloadAPIAuthorizer(cfg)
	if err != nil {
		return nil, nil, err
	}

	source, err := workloadapi.NewX509Source(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("create x509 source: %w", err)
	}

	tlsCfg := tlsconfig.MTLSClientConfig(source, source, authorizer)
	return tlsCfg, source, nil
}

func newWorkloadAPIAuthorizer(cfg *httpConfig) (tlsconfig.Authorizer, error) {
	if cfg == nil {
		return nil, errors.New("http config is required")
	}

	if cfg.workloadAPITargetID != "" {
		serverID, err := spiffeid.FromString(strings.TrimSpace(cfg.workloadAPITargetID))
		if err != nil {
			return nil, err
		}
		return tlsconfig.AuthorizeID(serverID), nil
	}

	if cfg.workloadAPITargetPath != "" {
		if strings.TrimSpace(cfg.workloadAPITrustDomain) == "" {
			return nil, ErrWorkloadAPITargetPathRequiresTrustDomain
		}

		td, err := spiffeid.TrustDomainFromString(strings.TrimSpace(cfg.workloadAPITrustDomain))
		if err != nil {
			return nil, err
		}

		serverID, err := spiffeid.FromPath(td, strings.TrimSpace(cfg.workloadAPITargetPath))
		if err != nil {
			return nil, err
		}

		return tlsconfig.AuthorizeID(serverID), nil
	}

	if strings.TrimSpace(cfg.workloadAPITrustDomain) == "" {
		return nil, ErrWorkloadAPITargetPathRequiresTrustDomain
	}

	td, err := spiffeid.TrustDomainFromString(strings.TrimSpace(cfg.workloadAPITrustDomain))
	if err != nil {
		return nil, err
	}

	return tlsconfig.AuthorizeMemberOf(td), nil
}

func buildWorkloadAPITargetID(trustDomain string, targetPath string) string {
	trustDomain = strings.TrimSpace(trustDomain)
	targetPath = strings.TrimSpace(targetPath)
	if trustDomain == "" || targetPath == "" {
		return ""
	}

	td, err := spiffeid.TrustDomainFromString(trustDomain)
	if err != nil {
		return ""
	}

	id, err := spiffeid.FromPath(td, targetPath)
	if err != nil {
		return ""
	}

	return id.String()
}

type errorTransport struct {
	err error
}

func (e errorTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return nil, e.err
}

func (e errorTransport) CloseIdleConnections() {}

type managedTransport struct {
	transport *http.Transport
	closer    io.Closer
	closeOnce sync.Once
}

type closeIdleTransport struct {
	inner       http.RoundTripper
	closeIdleFn func()
}

type oauth2CloseIdleTransport struct {
	inner http.RoundTripper
	base  http.RoundTripper
}

func (c closeIdleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.inner.RoundTrip(req)
}

func (c closeIdleTransport) CloseIdleConnections() {
	if closer, ok := c.inner.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
	if c.closeIdleFn != nil {
		c.closeIdleFn()
	}
}

func (t oauth2CloseIdleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.inner.RoundTrip(req)
}

func (t oauth2CloseIdleTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func newManagedTransport(transport *http.Transport, closer *workloadapi.X509Source) *managedTransport {
	mt := &managedTransport{
		transport: transport,
		closer:    closer,
	}
	runtime.SetFinalizer(mt, func(t *managedTransport) {
		t.close()
	})
	return mt
}

func (m *managedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return m.transport.RoundTrip(req)
}

func (m *managedTransport) CloseIdleConnections() {
	m.transport.CloseIdleConnections()
	m.close()
}

func (m *managedTransport) close() {
	m.closeOnce.Do(func() {
		if m.closer != nil {
			_ = m.closer.Close()
		}
	})
}
