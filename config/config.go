package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/pitabwire/util"
)

type contextKey string

func (c contextKey) String() string {
	return "frame/config/" + string(c)
}

const (
	ctxKeyConfiguration  = contextKey("configurationKey")
	httpStatusOKClass    = 2
	bytesPerKiB          = 1024
	oidcDiscoveryTimeout = 10 * time.Second
	// DefaultSlowQueryThresholdMilliseconds is defined in datastore_logger.go.

	DefaultSlowQueryThreshold     = 200 * time.Millisecond
	defaultHTTPReadTimeout        = 30 * time.Second
	defaultHTTPReadHeaderTimeout  = 5 * time.Second
	defaultHTTPWriteTimeout       = 30 * time.Second
	defaultHTTPIdleTimeout        = 90 * time.Second
	defaultHTTPShutdownTimeout    = 15 * time.Second
	defaultHTTPMaxHeaderKilobytes = 1024
	defaultHTTPMaxHeaderBytes     = defaultHTTPMaxHeaderKilobytes * bytesPerKiB
	defaultHTTPClientTimeout      = 30 * time.Second
	defaultHTTPClientIdleTimeout  = 90 * time.Second

	//nolint:gosec // configuration key, not a credential
	TokenEndpointAuthMethodPrivateKeyJWT = "private_key_jwt"
	PrivateKeyJWTSourceWorkloadAPI       = "workload_api"
	PrivateKeyJWTSourceURL               = "url"
)

// ToContext adds service configuration to the current supplied context.
func ToContext(ctx context.Context, config any) context.Context {
	return context.WithValue(ctx, ctxKeyConfiguration, config)
}

// FromContext extracts service configuration from the supplied context if any exist.
func FromContext[T any](ctx context.Context) T {
	if cfg, ok := ctx.Value(ctxKeyConfiguration).(T); ok {
		return cfg
	}
	var zero T
	return zero
}

// LoadWithOIDC convenience method to process configs.
func LoadWithOIDC[T any](ctx context.Context) (T, error) {
	var cfg T
	cfg, err := FromEnv[T]()
	if err != nil {
		return cfg, err
	}

	oauth2Cfg, ok := any(&cfg).(ConfigurationOAUTH2)
	if !ok {
		return cfg, nil
	}
	if validator, validatable := any(&cfg).(interface{ ValidateOAuth2Configuration() error }); validatable {
		if err = validator.ValidateOAuth2Configuration(); err != nil {
			return cfg, err
		}
	}
	if oauth2Cfg.GetOauth2ServiceURI() == "" {
		return cfg, nil
	}

	err = oauth2Cfg.LoadOauth2Config(ctx)
	if err != nil {
		return cfg, err
	}

	return cfg, nil
}

// FromEnv convenience method to process configs.
func FromEnv[T any]() (T, error) {
	return env.ParseAs[T]()
}

// FillEnv convenience method to fill a config object with environment data.
func FillEnv(v any) error {
	return env.Parse(v)
}

func parseDurationOrDefault(value string, fallback time.Duration) time.Duration {
	if value != "" {
		duration, err := time.ParseDuration(value)
		if err == nil {
			return duration
		}
	}

	return fallback
}

//nolint:golines // struct tags define external config keys and are clearer kept inline
type OAuth2PrivateJWTKeyConfig struct {
	PrivateKeyPEM  string `json:"private_key_pem" yaml:"private_key_pem"`
	PrivateKeyPath string `json:"private_key_path" yaml:"private_key_path"`
	Source         string `json:"source" yaml:"source"`
	SignerURL      string `json:"signer_url" yaml:"signer_url"`
	SignerAPIKey   string `json:"signer_api_key" yaml:"signer_api_key"`
	SPIFFEID       string `json:"spiffe_id" yaml:"spiffe_id"`
	Hint           string `json:"hint" yaml:"hint"`
	KeyID          string `json:"key_id" yaml:"key_id"`
	Issuer         string `json:"issuer" yaml:"issuer"`
	Subject        string `json:"subject" yaml:"subject"`
}

type PrivateKeyJWTConfig struct {
	PrivateKeyPEM           []byte
	PrivateKeyPath          string
	Source                  string
	SignerURL               string
	SignerAPIKey            string
	SPIFFEID                string
	Hint                    string
	KeyID                   string
	ClientAssertionAudience string
	Issuer                  string
	Subject                 string
}

func (c *OAuth2PrivateJWTKeyConfig) UnmarshalText(text []byte) error {
	if len(strings.TrimSpace(string(text))) == 0 {
		*c = OAuth2PrivateJWTKeyConfig{}
		return nil
	}

	return c.UnmarshalJSON(text)
}

func (c *OAuth2PrivateJWTKeyConfig) UnmarshalJSON(text []byte) error {
	if len(strings.TrimSpace(string(text))) == 0 || string(text) == "null" {
		*c = OAuth2PrivateJWTKeyConfig{}
		return nil
	}

	type alias OAuth2PrivateJWTKeyConfig

	var payload alias
	if err := json.Unmarshal(text, &payload); err != nil {
		return err
	}

	*c = OAuth2PrivateJWTKeyConfig(payload)
	return nil
}

func (c *OAuth2PrivateJWTKeyConfig) IsZero() bool {
	if c == nil {
		return true
	}

	return strings.TrimSpace(c.PrivateKeyPEM) == "" &&
		strings.TrimSpace(c.PrivateKeyPath) == "" &&
		strings.TrimSpace(c.Source) == "" &&
		strings.TrimSpace(c.SignerURL) == "" &&
		strings.TrimSpace(c.SPIFFEID) == "" &&
		strings.TrimSpace(c.Hint) == "" &&
		strings.TrimSpace(c.KeyID) == "" &&
		strings.TrimSpace(c.Issuer) == "" &&
		strings.TrimSpace(c.Subject) == ""
}

func (c PrivateKeyJWTConfig) IsZero() bool {
	return len(c.PrivateKeyPEM) == 0 &&
		strings.TrimSpace(c.PrivateKeyPath) == "" &&
		strings.TrimSpace(c.Source) == "" &&
		strings.TrimSpace(c.SignerURL) == "" &&
		strings.TrimSpace(c.SPIFFEID) == "" &&
		strings.TrimSpace(c.Hint) == "" &&
		strings.TrimSpace(c.KeyID) == "" &&
		strings.TrimSpace(c.Issuer) == "" &&
		strings.TrimSpace(c.Subject) == ""
}

func (c *OAuth2PrivateJWTKeyConfig) ToPrivateKeyJWTConfig() *PrivateKeyJWTConfig {
	if c == nil {
		return nil
	}

	cfg := &PrivateKeyJWTConfig{
		PrivateKeyPath: strings.TrimSpace(c.PrivateKeyPath),
		Source:         strings.TrimSpace(c.Source),
		SignerURL:      strings.TrimSpace(c.SignerURL),
		SignerAPIKey:   strings.TrimSpace(c.SignerAPIKey),
		SPIFFEID:       strings.TrimSpace(c.SPIFFEID),
		Hint:           strings.TrimSpace(c.Hint),
		KeyID:          strings.TrimSpace(c.KeyID),
		Issuer:         strings.TrimSpace(c.Issuer),
		Subject:        strings.TrimSpace(c.Subject),
	}

	if pem := strings.TrimSpace(c.PrivateKeyPEM); pem != "" {
		cfg.PrivateKeyPEM = []byte(pem)
	}

	if cfg.IsZero() {
		return nil
	}

	return cfg
}

//nolint:golines // config tags intentionally stay inline for readability and env/yaml parity
type ConfigurationDefault struct {
	LogLevel      string `envDefault:"info"                      env:"LOG_LEVEL"       yaml:"log_level"`
	LogFormat     string `envDefault:"text"                      env:"LOG_FORMAT"      yaml:"log_format"`
	LogTimeFormat string `envDefault:"2006-01-02T15:04:05Z07:00" env:"LOG_TIME_FORMAT" yaml:"log_time_format"`
	LogColored    bool   `envDefault:"true"                      env:"LOG_COLORED"     yaml:"log_colored"`

	LogShowStackTrace bool `envDefault:"false" env:"LOG_SHOW_STACK_TRACE" yaml:"log_show_stack_trace"`

	TraceRequests        bool `envDefault:"false" env:"TRACE_REQUESTS"          yaml:"trace_requests"`
	TraceRequestsLogBody bool `envDefault:"false" env:"TRACE_REQUESTS_LOG_BODY" yaml:"trace_requests_log_body"`

	ProfilerEnable   bool   `envDefault:"false" env:"PROFILER_ENABLE" yaml:"profiler_enable"`
	ProfilerPortAddr string `envDefault:":6060" env:"PROFILER_PORT"   yaml:"profiler_port"`

	OpenTelemetryDisable    bool    `envDefault:"false" env:"OPENTELEMETRY_DISABLE"        yaml:"opentelemetry_disable"`
	OpenTelemetryTraceRatio float64 `envDefault:"0.1"   env:"OPENTELEMETRY_TRACE_ID_RATIO" yaml:"opentelemetry_trace_id_ratio"`

	ServiceName        string `envDefault:""     env:"SERVICE_NAME"         yaml:"service_name"`
	ServiceEnvironment string `envDefault:""     env:"SERVICE_ENVIRONMENT"  yaml:"service_environment"`
	ServiceVersion     string `envDefault:""     env:"SERVICE_VERSION"      yaml:"service_version"`
	RunServiceSecurely bool   `envDefault:"true" env:"RUN_SERVICE_SECURELY" yaml:"run_service_securely"`

	RuntimeModeValue  string `envDefault:"polylith" env:"FRAME_RUNTIME_MODE"  yaml:"runtime_mode"`
	ServiceIDValue    string `envDefault:""         env:"FRAME_SERVICE_ID"    yaml:"service_id"`
	ServiceGroupValue string `envDefault:""         env:"FRAME_SERVICE_GROUP" yaml:"service_group"`

	DebugEndpointsEnabledValue  bool   `envDefault:"false"        env:"FRAME_DEBUG_ENDPOINTS"          yaml:"frame_debug_endpoints"`
	DebugEndpointsBasePathValue string `envDefault:"/debug/frame" env:"FRAME_DEBUG_ENDPOINTS_BASEPATH" yaml:"frame_debug_endpoints_basepath"`

	ServerPort     string `envDefault:":7000" env:"PORT"      yaml:"server_port"`
	HTTPServerPort string `envDefault:":8080" env:"HTTP_PORT" yaml:"http_server_port"`

	HTTPServerReadTimeout       string `envDefault:"30s"  env:"HTTP_SERVER_READ_TIMEOUT"        yaml:"http_server_read_timeout"`
	HTTPServerReadHeaderTimeout string `envDefault:"5s"   env:"HTTP_SERVER_READ_HEADER_TIMEOUT" yaml:"http_server_read_header_timeout"`
	HTTPServerWriteTimeout      string `envDefault:"30s"  env:"HTTP_SERVER_WRITE_TIMEOUT"       yaml:"http_server_write_timeout"`
	HTTPServerIdleTimeout       string `envDefault:"90s"  env:"HTTP_SERVER_IDLE_TIMEOUT"        yaml:"http_server_idle_timeout"`
	HTTPServerShutdownTimeout   string `envDefault:"15s"  env:"HTTP_SERVER_SHUTDOWN_TIMEOUT"    yaml:"http_server_shutdown_timeout"`
	HTTPServerMaxHeaderBytes    int    `envDefault:"1024" env:"HTTP_SERVER_MAX_HEADER_KB"       yaml:"http_server_max_header_kb"`

	// HTTPClientTimeout is the per-request timeout applied to outbound
	// http.Client.Do calls performed by the Frame-instrumented HTTP client.
	// Doubles as a downstream backpressure valve: setting it longer than
	// a slow upstream's worst-case response time lets clients wait
	// rather than retry-storm; setting it shorter sheds load when a
	// downstream is unhealthy. Default 30s.
	HTTPClientTimeout string `envDefault:"30s" env:"HTTP_CLIENT_TIMEOUT"      yaml:"http_client_timeout"`
	// HTTPClientIdleTimeout is the connection idle timeout for outbound
	// http.Transport keep-alive pools. Default 90s.
	HTTPClientIdleTimeout string `envDefault:"90s" env:"HTTP_CLIENT_IDLE_TIMEOUT" yaml:"http_client_idle_timeout"`

	// Worker pool settings
	WorkerPoolCPUFactorForWorkerCount int    `envDefault:"10"  env:"WORKER_POOL_CPU_FACTOR_FOR_WORKER_COUNT" yaml:"worker_pool_cpu_factor_for_worker_count"`
	WorkerPoolCapacity                int    `envDefault:"100" env:"WORKER_POOL_CAPACITY"                    yaml:"worker_pool_capacity"`
	WorkerPoolCount                   int    `envDefault:"100" env:"WORKER_POOL_COUNT"                       yaml:"worker_pool_count"`
	WorkerPoolExpiryDuration          string `envDefault:"1s"  env:"WORKER_POOL_EXPIRY_DURATION"             yaml:"worker_pool_expiry_duration"`

	TLSCertificatePath    string `env:"TLS_CERTIFICATE_PATH"     yaml:"tls_certificate_path"`
	TLSCertificateKeyPath string `env:"TLS_CERTIFICATE_KEY_PATH" yaml:"tls_certificate_key_path"`

	WorkloadAPITrustedDomain string `env:"WORKLOAD_API_TRUSTED_DOMAIN" yaml:"workload_api_trusted_domain"`

	Oauth2ServiceURI              string                    `env:"OAUTH2_SERVICE_URI"           yaml:"oauth2_service_uri"`
	Oauth2ServiceAdminURI         string                    `env:"OAUTH2_SERVICE_ADMIN_URI"     yaml:"oauth2_service_admin_uri"`
	Oauth2WellKnownOIDCPath       string                    `env:"OAUTH2_WELL_KNOWN_OIDC_PATH"  yaml:"oauth2_well_known_oidc_path"  envDefault:".well-known/openid-configuration"`
	Oauth2RequestedAudiences      []string                  `env:"OAUTH2_REQUESTED_AUDIENCES"  yaml:"oauth2_requested_audiences"`
	Oauth2AudienceBaseURL         string                    `env:"OAUTH2_AUDIENCE_BASE_URL"    yaml:"oauth2_audience_base_url"`
	Oauth2ClientAssertionAudience string                    `env:"OAUTH2_CLIENT_ASSERTION_AUDIENCE" yaml:"oauth2_client_assertion_audience"`
	Oauth2ServiceClientID         string                    `env:"OAUTH2_SERVICE_CLIENT_ID"     yaml:"oauth2_service_client_id"`
	Oauth2ServiceClientSecret     string                    `env:"OAUTH2_SERVICE_CLIENT_SECRET" yaml:"oauth2_service_client_secret"`
	Oauth2TokenEndpointAuthMethod string                    `env:"OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD" yaml:"oauth2_token_endpoint_auth_method"`
	Oauth2PrivateJwtKey           OAuth2PrivateJWTKeyConfig `env:"OAUTH2_PRIVATE_JWT_KEY" yaml:"oauth2_private_jwt_key"`
	Oauth2SignerAPIKey            string                    `env:"OAUTH2_SIGNER_API_KEY" yaml:"oauth2_signer_api_key"`

	Oauth2WellKnownJwkData string `env:"OAUTH2_WELL_KNOWN_JWK_DATA" yaml:"oauth2_well_known_jwk_data"`
	Oauth2ResourceAudience string `env:"OAUTH2_RESOURCE_AUDIENCE" yaml:"oauth2_resource_audience"`
	Oauth2JwtVerifyIssuer  string `env:"OAUTH2_JWT_VERIFY_ISSUER" yaml:"oauth2_jwt_verify_issuer"`

	AuthorizationServiceReadURI  string `env:"AUTHORIZATION_SERVICE_READ_URI"  yaml:"authorization_service_read_uri"`
	AuthorizationServiceWriteURI string `env:"AUTHORIZATION_SERVICE_WRITE_URI" yaml:"authorization_service_write_uri"`
	AuthorizationMode            string `env:"AUTHORIZATION_MODE" yaml:"authorization_mode" envDefault:"enforced"`

	DatabasePrimaryURL             []string `env:"DATABASE_URL"             yaml:"database_url"`
	DatabaseReplicaURL             []string `env:"REPLICA_DATABASE_URL"     yaml:"replica_database_url"`
	DatabaseMigrate                bool     `env:"DO_MIGRATION"             yaml:"do_migration"             envDefault:"false"`
	DatabaseMigrationPath          string   `env:"MIGRATION_PATH"           yaml:"migration_path"           envDefault:"./migrations/0001"`
	DatabaseSkipDefaultTransaction bool     `env:"SKIP_DEFAULT_TRANSACTION" yaml:"skip_default_transaction" envDefault:"true"`
	DatabasePreferSimpleProtocol   bool     `env:"PREFER_SIMPLE_PROTOCOL"   yaml:"prefer_simple_protocol"   envDefault:"true"`

	// Setup job (Cloud Run Job / Helm pre-upgrade): multi-step one-shot work.
	// Prefer argv `setup` (all registered steps) or DO_SETUP=true over legacy
	// DO_MIGRATION / argv `migrate`. See frame.RunSetup / WithSetupTask /
	// WithPermissionRegistration.
	DoSetup    bool   `env:"DO_SETUP"          yaml:"do_setup"          envDefault:"false"`
	SetupTasks string `env:"FRAME_SETUP_TASKS" yaml:"setup_tasks"       envDefault:""` // CSV when not using argv

	// PermissionsRegisterOnStart is deprecated and ignored. Permission
	// manifests are published only via the setup plan (setup.NamePermissions).
	// Kept so existing env/config files do not fail to parse.
	PermissionsRegisterOnStart bool `env:"PERMISSIONS_REGISTER_ON_START" yaml:"permissions_register_on_start" envDefault:"false"`

	DatabaseMaxIdleConnections           int `envDefault:"2"   env:"DATABASE_MAX_IDLE_CONNECTIONS"                yaml:"database_max_idle_connections"`
	DatabaseMaxOpenConnections           int `envDefault:"5"   env:"DATABASE_MAX_OPEN_CONNECTIONS"                yaml:"database_max_open_connections"`
	DatabaseMaxConnectionLifeTimeSeconds int `envDefault:"300" env:"DATABASE_MAX_CONNECTION_LIFE_TIME_IN_SECONDS" yaml:"database_max_connection_life_time_seconds"`

	DatabaseTraceQueries          bool   `envDefault:"false" env:"DATABASE_LOG_QUERIES"          yaml:"database_log_queries"`
	DatabaseSlowQueryLogThreshold string `envDefault:"200ms" env:"DATABASE_SLOW_QUERY_THRESHOLD" yaml:"database_slow_query_threshold"`

	EventsQueueName string `envDefault:"frame.events.internal_._queue"       env:"EVENTS_QUEUE_NAME" yaml:"events_queue_name"`
	EventsQueueURL  string `envDefault:"mem://frame.events.internal_._queue" env:"EVENTS_QUEUE_URL"  yaml:"events_queue_url"`
	// EventsQueuePublishURL overrides the publisher URL when set (e.g. gcppubsub://project/topic).
	// Empty falls back to EventsQueueURL so local mem:// setups stay single-URL.
	EventsQueuePublishURL string `envDefault:"" env:"EVENTS_QUEUE_PUBLISH_URL" yaml:"events_queue_publish_url"`
	// EventsQueueSubscribeURL overrides the subscriber URL when set (e.g. push://ref for
	// GCP Pub/Sub push → POST /_frame/queue/{ref}). Empty falls back to EventsQueueURL.
	EventsQueueSubscribeURL string `envDefault:"" env:"EVENTS_QUEUE_SUBSCRIBE_URL" yaml:"events_queue_subscribe_url"`

	// Queue push (HTTP multiplexing) settings
	QueuePushBasePath       string `envDefault:"/_frame/queue" env:"FRAME_QUEUE_PUSH_BASE_PATH" yaml:"queue_push_base_path"`
	QueuePushAuth           string `envDefault:"none"          env:"FRAME_QUEUE_PUSH_AUTH"      yaml:"queue_push_auth"`
	QueuePushRequireAuthRaw *bool  `                           env:"FRAME_QUEUE_PUSH_REQUIRE_AUTH" yaml:"queue_push_require_auth"`
	QueuePushBearerToken    string `envDefault:""              env:"FRAME_QUEUE_PUSH_BEARER_TOKEN" yaml:"queue_push_bearer_token"`
	QueuePushOIDCAudience   string `envDefault:""              env:"FRAME_QUEUE_PUSH_OIDC_AUDIENCE" yaml:"queue_push_oidc_audience"`
	QueuePushOIDCIssuers    string `envDefault:""              env:"FRAME_QUEUE_PUSH_OIDC_ISSUERS" yaml:"queue_push_oidc_issuers"`
	QueuePushOIDCJWKSURL    string `envDefault:"https://www.googleapis.com/oauth2/v3/certs" env:"FRAME_QUEUE_PUSH_OIDC_JWKS_URL" yaml:"queue_push_oidc_jwks_url"`
	// QueuePushOIDCAllowedEmails is a comma-separated allowlist of service-account
	// emails (or sub claims) accepted for push OIDC. Empty means no principal
	// restriction (signature + issuer + audience only).
	QueuePushOIDCAllowedEmails string `envDefault:"" env:"FRAME_QUEUE_PUSH_OIDC_ALLOWED_EMAILS" yaml:"queue_push_oidc_allowed_emails"`
	QueuePushTrustMetadata     bool   `envDefault:"false" env:"FRAME_QUEUE_PUSH_TRUST_METADATA" yaml:"queue_push_trust_metadata"`
	QueuePushAckPoison         bool   `envDefault:"false"         env:"FRAME_QUEUE_PUSH_ACK_POISON" yaml:"queue_push_ack_poison"`
	QueuePushMaxBodyBytes      int64  `envDefault:"1048576"       env:"FRAME_QUEUE_PUSH_MAX_BODY_BYTES" yaml:"queue_push_max_body_bytes"`
	// QueuePushHandlerTimeout bounds the push delivery context. Default "0s"
	// means no timeout: queue work runs until the handler returns. Outbound
	// peer I/O is still bounded by HTTP/Connect client timeouts. Set a positive
	// duration only when a hard push SLA is required.
	QueuePushHandlerTimeout string `envDefault:"0s"            env:"FRAME_QUEUE_PUSH_HANDLER_TIMEOUT" yaml:"queue_push_handler_timeout"`

	oidcMap OIDCMap `env:"-" yaml:"-"`
}

// ConfigurationQueuePush exposes queue push HTTP settings.
type ConfigurationQueuePush interface {
	GetQueuePushBasePath() string
	GetQueuePushAuth() string
	QueuePushRequireAuth() bool
	GetQueuePushBearerToken() string
	GetQueuePushOIDCAudience() string
	GetQueuePushOIDCIssuers() string
	GetQueuePushOIDCJWKSURL() string
	GetQueuePushOIDCAllowedEmails() string
	GetQueuePushTrustMetadata() bool
	GetQueuePushAckPoison() bool
	GetQueuePushMaxBodyBytes() int64
	GetQueuePushHandlerTimeout() time.Duration
}

var _ ConfigurationQueuePush = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetQueuePushBasePath() string {
	if strings.TrimSpace(c.QueuePushBasePath) == "" {
		return "/_frame/queue"
	}
	return c.QueuePushBasePath
}

func (c *ConfigurationDefault) GetQueuePushAuth() string {
	if strings.TrimSpace(c.QueuePushAuth) == "" {
		return "none"
	}
	return c.QueuePushAuth
}

// QueuePushRequireAuth returns effective require-auth policy.
// Unset env inherits RUN_SERVICE_SECURELY (IsRunSecurely).
func (c *ConfigurationDefault) QueuePushRequireAuth() bool {
	if c.QueuePushRequireAuthRaw != nil {
		return *c.QueuePushRequireAuthRaw
	}
	return c.IsRunSecurely()
}

func (c *ConfigurationDefault) GetQueuePushBearerToken() string {
	return c.QueuePushBearerToken
}

func (c *ConfigurationDefault) GetQueuePushOIDCAudience() string {
	return c.QueuePushOIDCAudience
}

func (c *ConfigurationDefault) GetQueuePushOIDCIssuers() string {
	return c.QueuePushOIDCIssuers
}

func (c *ConfigurationDefault) GetQueuePushOIDCJWKSURL() string {
	if strings.TrimSpace(c.QueuePushOIDCJWKSURL) == "" {
		return "https://www.googleapis.com/oauth2/v3/certs"
	}
	return c.QueuePushOIDCJWKSURL
}

func (c *ConfigurationDefault) GetQueuePushOIDCAllowedEmails() string {
	return c.QueuePushOIDCAllowedEmails
}

func (c *ConfigurationDefault) GetQueuePushTrustMetadata() bool {
	return c.QueuePushTrustMetadata
}

func (c *ConfigurationDefault) GetQueuePushAckPoison() bool {
	return c.QueuePushAckPoison
}

const (
	defaultQueuePushMaxBodyBytes = 1 << 20 // 1 MiB
	// defaultQueuePushHandlerTO is zero: queue consumers must not invent
	// artificial per-message deadlines. Long-running event handlers complete
	// under their own client timeouts (Keto, Hydra, DB), not a 25s push cap.
	defaultQueuePushHandlerTO = time.Duration(0)
)

// DefaultQueuePushMaxBodyBytes is the default max request body for push handlers.
func DefaultQueuePushMaxBodyBytes() int64 { return defaultQueuePushMaxBodyBytes }

// DefaultQueuePushHandlerTimeout is the default per-request handler timeout for
// push. Zero means no timeout (queue work runs to completion).
func DefaultQueuePushHandlerTimeout() time.Duration { return defaultQueuePushHandlerTO }

func (c *ConfigurationDefault) GetQueuePushMaxBodyBytes() int64 {
	if c.QueuePushMaxBodyBytes <= 0 {
		return defaultQueuePushMaxBodyBytes
	}
	return c.QueuePushMaxBodyBytes
}

// GetQueuePushHandlerTimeout returns the push handler deadline.
// "0", "0s", empty, or invalid values mean no timeout (duration 0).
// Positive durations are honored as-is.
func (c *ConfigurationDefault) GetQueuePushHandlerTimeout() time.Duration {
	raw := strings.TrimSpace(c.QueuePushHandlerTimeout)
	if raw == "" {
		return defaultQueuePushHandlerTO
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultQueuePushHandlerTO
	}
	if d < 0 {
		return defaultQueuePushHandlerTO
	}
	return d
}

type ConfigurationService interface {
	Name() string
	Environment() string
	Version() string
}

var _ ConfigurationService = new(ConfigurationDefault)

func (c *ConfigurationDefault) Name() string {
	return c.ServiceName
}
func (c *ConfigurationDefault) Environment() string {
	return c.ServiceEnvironment
}
func (c *ConfigurationDefault) Version() string {
	return c.ServiceVersion
}

type ConfigurationSecurity interface {
	IsRunSecurely() bool
}

var _ ConfigurationSecurity = new(ConfigurationDefault)

func (c *ConfigurationDefault) IsRunSecurely() bool {
	return c.RunServiceSecurely
}

type ConfigurationRuntime interface {
	RuntimeMode() string
	ServiceID() string
	ServiceGroup() string
}

var _ ConfigurationRuntime = new(ConfigurationDefault)

func (c *ConfigurationDefault) RuntimeMode() string {
	return c.RuntimeModeValue
}

func (c *ConfigurationDefault) ServiceID() string {
	return c.ServiceIDValue
}

func (c *ConfigurationDefault) ServiceGroup() string {
	return c.ServiceGroupValue
}

type ConfigurationDebug interface {
	DebugEndpointsEnabled() bool
	DebugEndpointsBasePath() string
}

var _ ConfigurationDebug = new(ConfigurationDefault)

func (c *ConfigurationDefault) DebugEndpointsEnabled() bool {
	return c.DebugEndpointsEnabledValue
}

func (c *ConfigurationDefault) DebugEndpointsBasePath() string {
	if strings.TrimSpace(c.DebugEndpointsBasePathValue) == "" {
		return "/debug/frame"
	}
	return c.DebugEndpointsBasePathValue
}

type ConfigurationLogLevel interface {
	LoggingLevel() string
	LoggingFormat() string
	LoggingTimeFormat() string
	LoggingShowStackTrace() bool
	LoggingColored() bool
	LoggingLevelIsDebug() bool
}

var _ ConfigurationLogLevel = new(ConfigurationDefault)

func (c *ConfigurationDefault) LoggingLevel() string {
	return c.LogLevel
}

func (c *ConfigurationDefault) LoggingTimeFormat() string {
	return c.LogTimeFormat
}

func (c *ConfigurationDefault) LoggingFormat() string {
	return c.LogFormat
}

func (c *ConfigurationDefault) LoggingColored() bool {
	return c.LogColored
}

func (c *ConfigurationDefault) LoggingShowStackTrace() bool {
	return c.LogShowStackTrace
}

func (c *ConfigurationDefault) LoggingLevelIsDebug() bool {
	return c.LoggingLevel() == "debug" || c.LoggingLevel() == "trace"
}

type ConfigurationTraceRequests interface {
	TraceReq() bool
	TraceReqLogBody() bool
}

var _ ConfigurationTraceRequests = new(ConfigurationDefault)

func (c *ConfigurationDefault) TraceReq() bool {
	return c.TraceRequests
}

func (c *ConfigurationDefault) TraceReqLogBody() bool {
	return c.TraceRequestsLogBody
}

type ConfigurationProfiler interface {
	ProfilerEnabled() bool
	ProfilerPort() string
}

var _ ConfigurationProfiler = new(ConfigurationDefault)

func (c *ConfigurationDefault) ProfilerEnabled() bool {
	return c.ProfilerEnable
}

// defaultProfilerPort is the fallback profiler bind address when none is set.
const defaultProfilerPort = ":6060"

// defaultHTTPPort is the fallback HTTP server bind address when none is set.
const defaultHTTPPort = ":8080"

func (c *ConfigurationDefault) ProfilerPort() string {
	if c.ProfilerPortAddr != "" {
		return c.ProfilerPortAddr
	}
	return defaultProfilerPort
}

type ConfigurationPorts interface {
	Port() string
	HTTPPort() string
}

var _ ConfigurationPorts = new(ConfigurationDefault)

func (c *ConfigurationDefault) Port() string {
	if i, err := strconv.Atoi(c.ServerPort); err == nil && i > 0 {
		return fmt.Sprintf(":%s", strings.TrimSpace(c.ServerPort))
	}

	if strings.HasPrefix(c.ServerPort, ":") || strings.Contains(c.ServerPort, ":") {
		return c.ServerPort
	}

	return ":80"
}

func (c *ConfigurationDefault) HTTPPort() string {
	if i, err := strconv.Atoi(c.HTTPServerPort); err == nil && i > 0 {
		return fmt.Sprintf(":%s", strings.TrimSpace(c.HTTPServerPort))
	}

	if strings.HasPrefix(c.HTTPServerPort, ":") || strings.Contains(c.HTTPServerPort, ":") {
		return c.HTTPServerPort
	}

	return defaultHTTPPort
}

type ConfigurationTelemetry interface {
	DisableOpenTelemetry() bool
	SamplingRatio() float64
}

var _ ConfigurationTelemetry = new(ConfigurationDefault)

func (c *ConfigurationDefault) DisableOpenTelemetry() bool {
	return c.OpenTelemetryDisable
}

func (c *ConfigurationDefault) SamplingRatio() float64 {
	return c.OpenTelemetryTraceRatio
}

type ConfigurationWorkerPool interface {
	GetCPUFactor() int
	GetCapacity() int
	GetCount() int
	GetExpiryDuration() time.Duration
}

var _ ConfigurationWorkerPool = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetCPUFactor() int {
	return c.WorkerPoolCPUFactorForWorkerCount
}

func (c *ConfigurationDefault) GetCapacity() int {
	return c.WorkerPoolCapacity
}

func (c *ConfigurationDefault) GetCount() int {
	return c.WorkerPoolCount
}

func (c *ConfigurationDefault) GetExpiryDuration() time.Duration {
	if c.WorkerPoolExpiryDuration != "" {
		duration, err := time.ParseDuration(c.WorkerPoolExpiryDuration)
		if err == nil {
			return duration
		}
	}

	return time.Second
}

type ConfigurationHTTPServer interface {
	HTTPReadTimeout() time.Duration
	HTTPReadHeaderTimeout() time.Duration
	HTTPWriteTimeout() time.Duration
	HTTPIdleTimeout() time.Duration
	HTTPShutdownTimeout() time.Duration
	HTTPMaxHeaderBytes() int
}

var _ ConfigurationHTTPServer = new(ConfigurationDefault)

func (c *ConfigurationDefault) HTTPReadTimeout() time.Duration {
	return parseDurationOrDefault(c.HTTPServerReadTimeout, defaultHTTPReadTimeout)
}

func (c *ConfigurationDefault) HTTPReadHeaderTimeout() time.Duration {
	return parseDurationOrDefault(c.HTTPServerReadHeaderTimeout, defaultHTTPReadHeaderTimeout)
}

func (c *ConfigurationDefault) HTTPWriteTimeout() time.Duration {
	// Queue push with no handler timeout must not race http.Server.WriteTimeout
	// (default 30s). Unbounded push work completes under peer client timeouts.
	// Explicit HTTP_SERVER_WRITE_TIMEOUT still wins when set to a non-default value.
	if c.GetQueuePushHandlerTimeout() <= 0 {
		raw := strings.TrimSpace(c.HTTPServerWriteTimeout)
		if raw == "" || raw == "30s" {
			return 0
		}
	}
	return parseDurationOrDefault(c.HTTPServerWriteTimeout, defaultHTTPWriteTimeout)
}

func (c *ConfigurationDefault) HTTPIdleTimeout() time.Duration {
	return parseDurationOrDefault(c.HTTPServerIdleTimeout, defaultHTTPIdleTimeout)
}

func (c *ConfigurationDefault) HTTPShutdownTimeout() time.Duration {
	return parseDurationOrDefault(c.HTTPServerShutdownTimeout, defaultHTTPShutdownTimeout)
}

func (c *ConfigurationDefault) HTTPMaxHeaderBytes() int {
	if c.HTTPServerMaxHeaderBytes > 0 {
		return c.HTTPServerMaxHeaderBytes * bytesPerKiB
	}

	return defaultHTTPMaxHeaderBytes
}

// ConfigurationHTTPClient surfaces outbound HTTP-client tunables to the
// `frame/client` package, which consults the in-context configuration to
// derive sensible defaults before user-supplied options are applied.
//
// Both methods must return strictly positive durations; non-positive or
// unparseable values fall back to the package defaults.
type ConfigurationHTTPClient interface {
	GetHTTPClientTimeout() time.Duration
	GetHTTPClientIdleTimeout() time.Duration
}

var _ ConfigurationHTTPClient = new(ConfigurationDefault)

// GetHTTPClientTimeout returns the configured outbound HTTP request timeout
// (env HTTP_CLIENT_TIMEOUT), falling back to defaultHTTPClientTimeout when
// unset or unparseable.
func (c *ConfigurationDefault) GetHTTPClientTimeout() time.Duration {
	return parseDurationOrDefault(c.HTTPClientTimeout, defaultHTTPClientTimeout)
}

// GetHTTPClientIdleTimeout returns the configured outbound HTTP idle-conn
// timeout (env HTTP_CLIENT_IDLE_TIMEOUT), falling back to the default.
func (c *ConfigurationDefault) GetHTTPClientIdleTimeout() time.Duration {
	return parseDurationOrDefault(c.HTTPClientIdleTimeout, defaultHTTPClientIdleTimeout)
}

type ConfigurationOAUTH2 interface {
	LoadOauth2Config(ctx context.Context) error
	GetOauth2WellKnownOIDC() string
	GetOauth2WellKnownJwk() string
	GetOauth2WellKnownJwkData() string
	GetOauth2Issuer() string
	GetOauth2AuthorizationEndpoint() string
	GetOauth2RegistrationEndpoint() string
	GetOauth2TokenEndpoint() string
	GetOauth2UserInfoEndpoint() string
	GetOauth2RevocationEndpoint() string
	GetOauth2EndSessionEndpoint() string
	GetOauth2ServiceURI() string
	GetOauth2ServiceClientID() string
	GetOauth2ServiceClientSecret() string
	GetOauth2TokenEndpointAuthMethod() string
	GetOauth2PrivateKeyJWTConfig() *PrivateKeyJWTConfig
	GetOauth2RequestedAudiences() []string
	GetOauth2ClientAssertionAudience() string
	GetOauth2ServiceAdminURI() string
}

var _ ConfigurationOAUTH2 = new(ConfigurationDefault)

func (c *ConfigurationDefault) LoadOauth2Config(ctx context.Context) error {
	if len(c.oidcMap) == 0 {
		c.oidcMap = make(map[string]any)
	}

	err := c.oidcMap.loadOIDC(ctx, c.GetOauth2WellKnownOIDC())
	if err != nil {
		return err
	}

	if c.Oauth2WellKnownJwkData == "" {
		c.Oauth2WellKnownJwkData, err = c.oidcMap.loadJWKData(ctx, c.GetOauth2WellKnownJwk())
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(c.Oauth2JwtVerifyIssuer) == "" {
		c.Oauth2JwtVerifyIssuer = strings.TrimSpace(c.GetOauth2Issuer())
	}
	return c.ValidateOAuth2Configuration()
}

func (c *ConfigurationDefault) ValidateOAuth2Configuration() error {
	if strings.TrimSpace(c.Oauth2AudienceBaseURL) != "" {
		baseURL, err := ParseAudienceBaseURL(c.Oauth2AudienceBaseURL)
		if err != nil {
			return err
		}
		c.Oauth2AudienceBaseURL = string(baseURL)
	}

	if strings.TrimSpace(c.Oauth2ResourceAudience) != "" {
		audience, err := ParseResourceAudience(c.Oauth2ResourceAudience)
		if err != nil {
			return err
		}
		c.Oauth2ResourceAudience = string(audience)
	}

	requested, err := ParseResourceAudiences(c.Oauth2RequestedAudiences)
	if err != nil {
		return fmt.Errorf("requested audiences: %w", err)
	}
	c.Oauth2RequestedAudiences = ResourceAudienceStrings(requested)

	if strings.TrimSpace(c.Oauth2ClientAssertionAudience) != "" {
		audience, assertionErr := ParseClientAssertionAudience(c.Oauth2ClientAssertionAudience)
		if assertionErr != nil {
			return assertionErr
		}
		c.Oauth2ClientAssertionAudience = string(audience)
	}

	if strings.TrimSpace(c.Oauth2JwtVerifyIssuer) != "" && strings.TrimSpace(c.Oauth2ResourceAudience) == "" {
		return errors.New("oauth2 resource audience is required when JWT issuer verification is configured")
	}

	return nil
}
func (c *ConfigurationDefault) GetOauth2WellKnownOIDC() string {
	// The well-known path is operator configuration (a multi-segment path such as
	// /.well-known/openid-configuration), not request input, so it is joined unescaped.
	//nolint:gosec // G125: operator-configured path, not user input
	res, _ := url.JoinPath(c.GetOauth2ServiceURI(), c.Oauth2WellKnownOIDCPath)
	return res
}

// SetOIDCValue sets a value in the OIDC discovery map. This is useful
// for tests that need to manually configure OIDC endpoints without
// performing actual OIDC discovery.
func (c *ConfigurationDefault) SetOIDCValue(key string, value any) {
	if c.oidcMap == nil {
		c.oidcMap = make(OIDCMap)
	}
	c.oidcMap[key] = value
}

func (c *ConfigurationDefault) GetOauth2WellKnownJwk() string {
	val, ok := c.oidcMap["jwks_uri"]
	if !ok {
		return ""
	}
	sVal, typeOk := val.(string)
	if !typeOk {
		// Optionally log an error here if the type is unexpectedly different
		// c.Log(ctx).Warnf("OIDC map value for 'jwks_uri' is not a string: %T", val)
		return ""
	}
	return sVal
}

func (c *ConfigurationDefault) GetOauth2WellKnownJwkData() string {
	return c.Oauth2WellKnownJwkData
}
func (c *ConfigurationDefault) GetOauth2Issuer() string {
	val, ok := c.oidcMap["issuer"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}
func (c *ConfigurationDefault) GetOauth2AuthorizationEndpoint() string {
	val, ok := c.oidcMap["authorization_endpoint"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}
func (c *ConfigurationDefault) GetOauth2RegistrationEndpoint() string {
	val, ok := c.oidcMap["registration_endpoint"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}
func (c *ConfigurationDefault) GetOauth2TokenEndpoint() string {
	val, ok := c.oidcMap["token_endpoint"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}
func (c *ConfigurationDefault) GetOauth2UserInfoEndpoint() string {
	val, ok := c.oidcMap["userinfo_endpoint"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}
func (c *ConfigurationDefault) GetOauth2RevocationEndpoint() string {
	val, ok := c.oidcMap["revocation_endpoint"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}
func (c *ConfigurationDefault) GetOauth2EndSessionEndpoint() string {
	val, ok := c.oidcMap["end_session_endpoint"]
	if !ok {
		return ""
	}
	sVal, ok := val.(string)
	if !ok {
		return ""
	}
	return sVal
}

func (c *ConfigurationDefault) GetOauth2ServiceURI() string {
	return c.Oauth2ServiceURI
}

func (c *ConfigurationDefault) GetOauth2ServiceClientID() string {
	return c.Oauth2ServiceClientID
}
func (c *ConfigurationDefault) GetOauth2ServiceClientSecret() string {
	return c.Oauth2ServiceClientSecret
}
func (c *ConfigurationDefault) GetOauth2TokenEndpointAuthMethod() string {
	return strings.TrimSpace(c.Oauth2TokenEndpointAuthMethod)
}
func (c *ConfigurationDefault) GetOauth2PrivateKeyJWTConfig() *PrivateKeyJWTConfig {
	cfg := c.Oauth2PrivateJwtKey.ToPrivateKeyJWTConfig()
	if cfg != nil && cfg.SignerAPIKey == "" {
		cfg.SignerAPIKey = strings.TrimSpace(c.Oauth2SignerAPIKey)
	}
	if cfg != nil {
		cfg.ClientAssertionAudience = strings.TrimSpace(c.Oauth2ClientAssertionAudience)
	}

	return cfg
}
func (c *ConfigurationDefault) GetOauth2RequestedAudiences() []string {
	return c.Oauth2RequestedAudiences
}
func (c *ConfigurationDefault) GetOauth2AudienceBaseURL() string {
	return strings.TrimSuffix(strings.TrimSpace(c.Oauth2AudienceBaseURL), "/")
}
func (c *ConfigurationDefault) GetOauth2ClientAssertionAudience() string {
	return c.Oauth2ClientAssertionAudience
}
func (c *ConfigurationDefault) GetOauth2ServiceAdminURI() string {
	return c.Oauth2ServiceAdminURI
}

type ConfigurationJWTVerification interface {
	GetOauth2WellKnownJwk() string
	GetOauth2WellKnownJwkData() string
	GetResourceAudience() string
	GetVerificationIssuer() string
}

var _ ConfigurationJWTVerification = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetResourceAudience() string {
	return c.Oauth2ResourceAudience
}
func (c *ConfigurationDefault) GetVerificationIssuer() string {
	return c.Oauth2JwtVerifyIssuer
}

type ConfigurationWorkloadAPI interface {
	GetTrustedDomain() string
}

var _ ConfigurationWorkloadAPI = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetTrustedDomain() string {
	return c.WorkloadAPITrustedDomain
}

type ConfigurationAuthorization interface {
	GetAuthorizationServiceReadURI() string
	GetAuthorizationServiceWriteURI() string
	GetAuthorizationMode() string
	AuthorizationServiceCanRead() bool
	AuthorizationServiceCanWrite() bool
}

var _ ConfigurationAuthorization = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetAuthorizationServiceReadURI() string {
	return c.AuthorizationServiceReadURI
}

func (c *ConfigurationDefault) GetAuthorizationServiceWriteURI() string {
	return c.AuthorizationServiceWriteURI
}

func (c *ConfigurationDefault) GetAuthorizationMode() string {
	if c.AuthorizationMode == AuthorizationModeDisabled {
		return AuthorizationModeDisabled
	}
	return AuthorizationModeEnforced
}

const (
	AuthorizationModeEnforced = "enforced"
	AuthorizationModeDisabled = "disabled"
)

func (c *ConfigurationDefault) AuthorizationServiceCanRead() bool {
	return c.AuthorizationServiceReadURI != ""
}

func (c *ConfigurationDefault) AuthorizationServiceCanWrite() bool {
	return c.AuthorizationServiceWriteURI != ""
}

type ConfigurationDatabase interface {
	GetDatabasePrimaryHostURL() []string
	GetDatabaseReplicaHostURL() []string
	DoDatabaseMigrate() bool
	SkipDefaultTransaction() bool
	PreferSimpleProtocol() bool
	GetMaxIdleConnections() int
	GetMaxOpenConnections() int
	GetMaxConnectionLifeTimeInSeconds() time.Duration

	GetDatabaseMigrationPath() string
}

type ConfigurationDatabaseTracing interface {
	CanDatabaseTraceQueries() bool
	GetDatabaseSlowQueryLogThreshold() time.Duration
}

var _ ConfigurationDatabase = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetDatabasePrimaryHostURL() []string {
	return c.DatabasePrimaryURL
}

func (c *ConfigurationDefault) GetDatabaseReplicaHostURL() []string {
	return c.DatabaseReplicaURL
}

func (c *ConfigurationDefault) DoDatabaseMigrate() bool {
	stdArgs := os.Args[1:]
	return c.DatabaseMigrate || (len(stdArgs) > 0 && stdArgs[0] == "migrate")
}

// ConfigurationSetup is the contract for multi-step setup jobs (migrate,
// permissions, bootstrap, …). Implemented by ConfigurationDefault.
type ConfigurationSetup interface {
	IsSetupMode() bool
	GetSetupTasks() []string
	GetPermissionsRegisterOnStart() bool
}

var _ ConfigurationSetup = new(ConfigurationDefault)

// IsSetupMode reports setup-job intent (not the legacy bare `migrate` argv).
func (c *ConfigurationDefault) IsSetupMode() bool {
	if c.DoSetup {
		return true
	}
	if strings.TrimSpace(c.SetupTasks) != "" {
		return true
	}
	args := os.Args[1:]
	return len(args) > 0 && args[0] == "setup"
}

// GetSetupTasks returns ordered task names from argv after `setup`, else
// FRAME_SETUP_TASKS CSV. Empty means “all registered tasks”.
func (c *ConfigurationDefault) GetSetupTasks() []string {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "setup" {
		if len(args) == 1 {
			return nil
		}
		out := make([]string, 0, len(args)-1)
		for _, a := range args[1:] {
			a = strings.TrimSpace(a)
			if a != "" {
				out = append(out, a)
			}
		}
		return out
	}
	raw := strings.TrimSpace(c.SetupTasks)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// GetPermissionsRegisterOnStart always returns false. Runtime PreStart
// permission publishing was removed — use setup.NamePermissions in a setup job.
func (c *ConfigurationDefault) GetPermissionsRegisterOnStart() bool {
	return false
}

func (c *ConfigurationDefault) PreferSimpleProtocol() bool {
	return c.DatabasePreferSimpleProtocol
}

func (c *ConfigurationDefault) SkipDefaultTransaction() bool {
	return c.DatabaseSkipDefaultTransaction
}

func (c *ConfigurationDefault) GetMaxIdleConnections() int {
	return c.DatabaseMaxIdleConnections
}

func (c *ConfigurationDefault) GetMaxOpenConnections() int {
	return c.DatabaseMaxOpenConnections
}

func (c *ConfigurationDefault) GetMaxConnectionLifeTimeInSeconds() time.Duration {
	return time.Duration(c.DatabaseMaxConnectionLifeTimeSeconds) * time.Second
}

func (c *ConfigurationDefault) GetDatabaseMigrationPath() string {
	return c.DatabaseMigrationPath
}

var _ ConfigurationDatabaseTracing = new(ConfigurationDefault)

func (c *ConfigurationDefault) CanDatabaseTraceQueries() bool {
	return c.DatabaseTraceQueries
}
func (c *ConfigurationDefault) GetDatabaseSlowQueryLogThreshold() time.Duration {
	threshold, err := time.ParseDuration(c.DatabaseSlowQueryLogThreshold)
	if err != nil {
		threshold = DefaultSlowQueryThreshold
	}
	return threshold
}

type ConfigurationEvents interface {
	GetEventsQueueName() string
	GetEventsQueueURL() string
	// GetEventsQueuePublishURL is the publisher URL (may differ from subscribe for GCP push).
	GetEventsQueuePublishURL() string
	// GetEventsQueueSubscribeURL is the subscriber URL (push:// for HTTP demux, gcppubsub for pull).
	GetEventsQueueSubscribeURL() string
}

var _ ConfigurationEvents = new(ConfigurationDefault)

func (c *ConfigurationDefault) GetEventsQueueName() string {
	if strings.TrimSpace(c.EventsQueueName) == "" {
		return "frame.events.internal_._queue"
	}

	return c.EventsQueueName
}

func (c *ConfigurationDefault) GetEventsQueueURL() string {
	if strings.TrimSpace(c.EventsQueueURL) == "" {
		return "mem://frame.events.internal_._queue"
	}

	return c.EventsQueueURL
}

func (c *ConfigurationDefault) GetEventsQueuePublishURL() string {
	if strings.TrimSpace(c.EventsQueuePublishURL) != "" {
		return c.EventsQueuePublishURL
	}
	return c.GetEventsQueueURL()
}

func (c *ConfigurationDefault) GetEventsQueueSubscribeURL() string {
	if strings.TrimSpace(c.EventsQueueSubscribeURL) != "" {
		return c.EventsQueueSubscribeURL
	}
	return c.GetEventsQueueURL()
}

type ConfigurationTLS interface {
	TLSCertPath() string
	TLSCertKeyPath() string
	SetTLSCertAndKeyPath(certificatePath, certificateKeyPath string)
}

var _ ConfigurationTLS = new(ConfigurationDefault)

func (c *ConfigurationDefault) TLSCertKeyPath() string {
	return c.TLSCertificateKeyPath
}
func (c *ConfigurationDefault) TLSCertPath() string {
	return c.TLSCertificatePath
}

func (c *ConfigurationDefault) SetTLSCertAndKeyPath(certificatePath, certificateKeyPath string) {
	c.TLSCertificatePath = certificatePath
	c.TLSCertificateKeyPath = certificateKeyPath
}

type OIDCMap map[string]any

func (oid *OIDCMap) loadOIDC(ctx context.Context, url string) error {
	u, err := util.ValidateHTTPURL(url)
	if err != nil {
		return err
	}

	httpClient := &http.Client{Timeout: oidcDiscoveryTimeout}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	hreq.Header.Set("Accept", "application/jrd+json,application/json;q=0.9")

	//nolint:bodyclose // closed by util.CloseAndLogOnError below
	hresp, err := httpClient.Do(hreq)
	if err != nil {
		return err
	}
	defer util.CloseAndLogOnError(ctx, hresp.Body)

	if hresp.StatusCode/100 != httpStatusOKClass {
		return fmt.Errorf("OIDC discovery request %q failed: %d %s", url, hresp.StatusCode, hresp.Status)
	}

	err = json.NewDecoder(hresp.Body).Decode(oid)
	if err != nil {
		return fmt.Errorf("decoding OIDC discovery response from %q: %w", url, err)
	}

	return nil
}

type Jwks struct {
	Keys []JSONWebKeys `json:"keys"`
}

type JSONWebKeys struct {
	Kty string   `json:"kty"`
	Kid string   `json:"kid"`
	Use string   `json:"use"`
	N   string   `json:"n"`
	E   string   `json:"e"`
	X5c []string `json:"x5c"`
}

func (oid *OIDCMap) loadJWKData(ctx context.Context, url string) (string, error) {
	u, err := util.ValidateHTTPURL(url)
	if err != nil {
		return "", err
	}

	httpClient := &http.Client{Timeout: oidcDiscoveryTimeout}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	hreq.Header.Set("Accept", "application/jrd+json,application/json;q=0.9")

	//nolint:bodyclose // closed by util.CloseAndLogOnError below
	hresp, err := httpClient.Do(hreq)
	if err != nil {
		return "", err
	}
	defer util.CloseAndLogOnError(ctx, hresp.Body)

	if hresp.StatusCode/100 != httpStatusOKClass {
		return "", fmt.Errorf("JWKs data request %q failed: %d %s", url, hresp.StatusCode, hresp.Status)
	}

	var jwkData []byte
	jwkData, err = io.ReadAll(hresp.Body)
	jwkString := string(jwkData)

	return jwkString, err
}
