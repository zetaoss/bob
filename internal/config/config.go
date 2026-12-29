package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"bob/internal/logging"
)

// Config is read from a YAML file; unknown keys are rejected. Credential values and proxies may reference
// environment variables as ${NAME}, so secrets can come from the environment.
type Config struct {
	Server ServerConfig `yaml:"server"`
	// AIGate enables /aigate when it lists models.
	AIGate AIGateConfig `yaml:"aigate"`
	// Search enables /search when at least one engine has credentials.
	Search SearchConfig `yaml:"search"`
	// Metrics enables /metrics/ when it lists queries.
	Metrics MetricsConfig `yaml:"metrics"`
	// Cloudflare enables /cloudflare/ when apiToken and zoneID are set.
	Cloudflare CloudflareConfig `yaml:"cloudflare"`
	// Google enables /ga/, /gsc/ and /gcp/ when serviceAccount and the property, site or billing table are set.
	Google GoogleConfig `yaml:"google"`
	// AdSense enables /adsense/ when all its fields are set.
	AdSense AdSenseConfig `yaml:"adsense"`
	// Runbox enables /runbox/ when dockerHost is set.
	Runbox RunboxConfig `yaml:"runbox"`
	// Proxies maps a route name to an upstream base URL: /<name>/... is forwarded to <url>/...
	Proxies map[string]string `yaml:"proxies,omitempty"`
}

type ServerConfig struct {
	Port     int    `yaml:"port"`
	LogLevel string `yaml:"logLevel"`
}

type AIGateConfig struct {
	ValidateModelsOnStartup *bool                     `yaml:"validateModelsOnStartup,omitempty"`
	Models                  []string                  `yaml:"models,omitempty"`
	AssumeAvailable         []string                  `yaml:"assumeAvailable,omitempty"`
	AssumeUnavailable       []string                  `yaml:"assumeUnavailable,omitempty"`
	Providers               map[string]ProviderConfig `yaml:"providers,omitempty"`
	Fallback                FallbackConfig            `yaml:"fallback"`
}

// Enabled reports whether /aigate should be served.
func (c AIGateConfig) Enabled() bool {
	return len(c.Models) > 0
}

// CloudflareConfig is the API token (Zone Analytics read) and zone for /cloudflare/analytics.
type CloudflareConfig struct {
	APIToken string `yaml:"apiToken"`
	ZoneID   string `yaml:"zoneID"`
}

// Enabled reports whether /cloudflare/ should be served.
func (c CloudflareConfig) Enabled() bool {
	return c.APIToken != "" && c.ZoneID != ""
}

// GoogleConfig is a service account (JSON) with read access to a GA4 property and a Search
// Console site. The GA property's time zone is read from GA's responses.
type GoogleConfig struct {
	ServiceAccount string `yaml:"serviceAccount"`
	GAPropertyID   string `yaml:"gaPropertyID"`
	GSCSiteURL     string `yaml:"gscSiteURL"`
	// BillingTable is the Cloud Billing standard usage export (project.dataset.table).
	BillingTable string `yaml:"billingTable"`
	BillingSince string `yaml:"billingSince"`
}

// Enabled reports whether /ga/, /gsc/ or /gcp/ should be served.
func (c GoogleConfig) Enabled() bool {
	return c.ServiceAccount != "" && (c.GAPropertyID != "" || c.GSCSiteURL != "" || c.BillingEnabled())
}

// BillingEnabled reports whether /gcp/ should be served.
func (c GoogleConfig) BillingEnabled() bool {
	return c.BillingTable != ""
}

// AdSenseConfig is an OAuth client and a refresh token with the adsense.readonly scope: AdSense does
// not accept service accounts.
type AdSenseConfig struct {
	ClientID     string `yaml:"clientID"`
	ClientSecret string `yaml:"clientSecret"`
	RefreshToken string `yaml:"refreshToken"`
}

// Enabled reports whether /adsense/ should be served.
func (c AdSenseConfig) Enabled() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RefreshToken != ""
}

// RunboxConfig is the Docker daemon /runbox/ runs code on: tcp://host:port with TLS client
// authentication (PEM), or unix:///path for local development.
type RunboxConfig struct {
	DockerHost string `yaml:"dockerHost"`
	CACert     string `yaml:"caCert"`
	ClientCert string `yaml:"clientCert"`
	ClientKey  string `yaml:"clientKey"`
}

// Enabled reports whether /runbox/ should be served.
func (c RunboxConfig) Enabled() bool {
	return c.DockerHost != ""
}

// MetricsConfig names PromQL instant queries that /metrics/ runs against a Prometheus-compatible API.
type MetricsConfig struct {
	Prometheus string            `yaml:"prometheus"`
	Queries    map[string]string `yaml:"queries"`
}

// Enabled reports whether /metrics/ should be served.
func (c MetricsConfig) Enabled() bool {
	return len(c.Queries) > 0
}

var metricName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// SearchConfig holds search API credentials; an engine is used only when its credentials are set.
type SearchConfig struct {
	KakaoAPIKey       string `yaml:"kakaoAPIKey"`
	NaverClientID     string `yaml:"naverClientID"`
	NaverClientSecret string `yaml:"naverClientSecret"`
	GoogleAPIKey      string `yaml:"googleAPIKey"`
	GoogleCX          string `yaml:"googleCX"`
}

// Enabled reports whether /search should be served.
func (c SearchConfig) Enabled() bool {
	return c.KakaoAPIKey != "" || (c.NaverClientID != "" && c.NaverClientSecret != "") || (c.GoogleAPIKey != "" && c.GoogleCX != "")
}

type ProviderConfig struct {
	APIKey string `yaml:"apiKey"`
	// AccountID is the Cloudflare account for the cloudflare provider (Workers AI).
	AccountID string `yaml:"accountId"`
}

type FallbackConfig struct {
	// MaxFallbacks is how many other models a request may fall back to after the first one it calls.
	// Models skipped while cooling down do not count. nil means the default (2); 0 means no fallback.
	MaxFallbacks      *int          `yaml:"maxFallbacks"`
	PerAttemptTimeout time.Duration `yaml:"perAttemptTimeout"`
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${NAME} with the environment value and fails on unset variables.
func expandEnv(field, value string) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(value, func(ref string) string {
		name := envRef.FindStringSubmatch(ref)[1]
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("config %s: environment variable %s is not set", field, strings.Join(missing, ", "))
	}
	return out, nil
}

// routeName is a single path segment. Reserved names are served by bob itself.
var routeName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

var billingTableName = regexp.MustCompile(`^[a-z0-9-]+\.[A-Za-z0-9_]+\.[A-Za-z0-9_-]+$`)

var reservedRoutes = []string{"adsense", "aigate", "cloudflare", "ga", "gcp", "gsc", "healthz", "metrics", "runbox", "search"}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %q: %w", path, err)
	}

	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config file %q: %w", path, err)
	}

	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8080
	}
	if cfg.Server.Port < 1 || cfg.Server.Port > 65535 {
		return nil, fmt.Errorf("config server.port must be between 1 and 65535")
	}
	if cfg.Server.LogLevel == "" {
		cfg.Server.LogLevel = "info"
	}
	switch normalized := logging.Normalize(cfg.Server.LogLevel); normalized {
	case "debug", "info", "error":
		cfg.Server.LogLevel = normalized
	default:
		return nil, fmt.Errorf("config server.logLevel must be one of: debug, info, error")
	}

	if err := normalizeAIGate(&cfg.AIGate); err != nil {
		return nil, err
	}

	for field, value := range map[string]*string{
		"search.kakaoAPIKey":       &cfg.Search.KakaoAPIKey,
		"search.naverClientID":     &cfg.Search.NaverClientID,
		"search.naverClientSecret": &cfg.Search.NaverClientSecret,
		"search.googleAPIKey":      &cfg.Search.GoogleAPIKey,
		"search.googleCX":          &cfg.Search.GoogleCX,
		"cloudflare.apiToken":      &cfg.Cloudflare.APIToken,
		"cloudflare.zoneID":        &cfg.Cloudflare.ZoneID,
		"google.serviceAccount":    &cfg.Google.ServiceAccount,
		"google.gaPropertyID":      &cfg.Google.GAPropertyID,
		"google.gscSiteURL":        &cfg.Google.GSCSiteURL,
		"google.billingTable":      &cfg.Google.BillingTable,
		"google.billingSince":      &cfg.Google.BillingSince,
		"adsense.clientID":         &cfg.AdSense.ClientID,
		"adsense.clientSecret":     &cfg.AdSense.ClientSecret,
		"adsense.refreshToken":     &cfg.AdSense.RefreshToken,
		"runbox.dockerHost":        &cfg.Runbox.DockerHost,
		"runbox.caCert":            &cfg.Runbox.CACert,
		"runbox.clientCert":        &cfg.Runbox.ClientCert,
		"runbox.clientKey":         &cfg.Runbox.ClientKey,
	} {
		expanded, err := expandEnv(field, *value)
		if err != nil {
			return nil, err
		}
		*value = expanded
	}

	if cfg.Metrics.Enabled() {
		u, err := url.Parse(cfg.Metrics.Prometheus)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("config metrics.prometheus must be an http(s) URL, got %q", cfg.Metrics.Prometheus)
		}
		for name, query := range cfg.Metrics.Queries {
			if !metricName.MatchString(name) {
				return nil, fmt.Errorf("config metrics.queries: invalid name %q (use lowercase letters, digits and _)", name)
			}
			if strings.TrimSpace(query) == "" {
				return nil, fmt.Errorf("config metrics.queries.%s is empty", name)
			}
		}
	}

	if cfg.Runbox.Enabled() {
		u, err := url.Parse(cfg.Runbox.DockerHost)
		switch {
		case err == nil && u.Scheme == "unix" && u.Path != "":
		case err == nil && u.Scheme == "tcp" && u.Host != "":
			if cfg.Runbox.CACert == "" || cfg.Runbox.ClientCert == "" || cfg.Runbox.ClientKey == "" {
				return nil, fmt.Errorf("config runbox: a tcp dockerHost needs caCert, clientCert and clientKey")
			}
		default:
			return nil, fmt.Errorf("config runbox.dockerHost must be tcp://host:port or unix:///path, got %q", cfg.Runbox.DockerHost)
		}
	}

	for name, target := range cfg.Proxies {
		target, err := expandEnv("proxies."+name, target)
		if err != nil {
			return nil, err
		}
		cfg.Proxies[name] = target
		if !routeName.MatchString(name) || slices.Contains(reservedRoutes, name) {
			return nil, fmt.Errorf("config proxies: invalid route name %q", name)
		}
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("config proxies.%s: upstream must be an http(s) URL, got %q", name, target)
		}
	}

	if cfg.Google.BillingTable != "" && cfg.Google.ServiceAccount == "" {
		return nil, fmt.Errorf("google.billingTable needs google.serviceAccount")
	}
	if a := cfg.AdSense; !a.Enabled() && a != (AdSenseConfig{}) {
		return nil, fmt.Errorf("adsense needs clientID, clientSecret and refreshToken")
	}
	if cfg.Google.BillingTable != "" && !billingTableName.MatchString(cfg.Google.BillingTable) {
		return nil, fmt.Errorf("google.billingTable must be project.dataset.table")
	}
	if cfg.Google.BillingSince != "" {
		if cfg.Google.BillingTable == "" {
			return nil, fmt.Errorf("google.billingSince needs google.billingTable")
		}
		if _, err := time.Parse("2006-01", cfg.Google.BillingSince); err != nil {
			return nil, fmt.Errorf("google.billingSince must be YYYY-MM")
		}
	}
	if !cfg.AIGate.Enabled() && !cfg.Search.Enabled() && !cfg.Metrics.Enabled() && !cfg.Cloudflare.Enabled() && !cfg.Google.Enabled() && !cfg.AdSense.Enabled() && !cfg.Runbox.Enabled() && len(cfg.Proxies) == 0 {
		return nil, fmt.Errorf("config must enable aigate, search, metrics, cloudflare, google, adsense or runbox, or define at least one proxy")
	}
	return &cfg, nil
}

func normalizeAIGate(c *AIGateConfig) error {
	if !c.Enabled() {
		return nil
	}
	configured := make(map[string]struct{}, len(c.Models))
	for i, model := range c.Models {
		model = strings.TrimSpace(model)
		c.Models[i] = model
		if model != "" {
			configured[model] = struct{}{}
		}
	}
	for i := range c.AssumeAvailable {
		c.AssumeAvailable[i] = strings.TrimSpace(c.AssumeAvailable[i])
	}
	for i := range c.AssumeUnavailable {
		c.AssumeUnavailable[i] = strings.TrimSpace(c.AssumeUnavailable[i])
	}
	assumed := make(map[string]string, len(c.AssumeAvailable)+len(c.AssumeUnavailable))
	for _, group := range []struct {
		name   string
		models []string
	}{
		{"assumeAvailable", c.AssumeAvailable}, {"assumeUnavailable", c.AssumeUnavailable},
	} {
		for _, model := range group.models {
			if _, ok := configured[model]; !ok {
				return fmt.Errorf("config aigate.%s model %q is not in aigate.models", group.name, model)
			}
			if previous, ok := assumed[model]; ok {
				return fmt.Errorf("config aigate model %q appears in both %s and %s", model, previous, group.name)
			}
			assumed[model] = group.name
		}
	}
	if len(c.Providers) == 0 {
		return fmt.Errorf("config aigate must define at least one provider")
	}
	if c.ValidateModelsOnStartup == nil {
		defaultValue := true
		c.ValidateModelsOnStartup = &defaultValue
	}
	if c.Fallback.MaxFallbacks == nil {
		defaultValue := 2
		c.Fallback.MaxFallbacks = &defaultValue
	}
	if *c.Fallback.MaxFallbacks < 0 {
		return fmt.Errorf("config aigate.fallback.maxFallbacks must be >= 0")
	}
	if c.Fallback.PerAttemptTimeout == 0 {
		c.Fallback.PerAttemptTimeout = 30 * time.Second
	}
	if c.Fallback.PerAttemptTimeout < 0 {
		return fmt.Errorf("config aigate.fallback.perAttemptTimeout must be >= 0")
	}
	for providerName, provider := range c.Providers {
		if providerName == "" {
			return fmt.Errorf("provider names cannot be empty")
		}
		key, err := expandEnv("aigate.providers."+providerName+".apiKey", provider.APIKey)
		if err != nil {
			return err
		}
		provider.APIKey = key
		accountID, err := expandEnv("aigate.providers."+providerName+".accountId", provider.AccountID)
		if err != nil {
			return err
		}
		provider.AccountID = accountID
		if providerName == "cloudflare" && provider.AccountID == "" {
			return fmt.Errorf("config aigate.providers.cloudflare.accountId is required")
		}
		c.Providers[providerName] = provider
	}
	return nil
}

// RedactedYAML renders the config for the startup log with API keys hidden.
func RedactedYAML(cfg *Config) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("config is nil")
	}

	redacted := *cfg
	redacted.AIGate.Providers = make(map[string]ProviderConfig, len(cfg.AIGate.Providers))
	for name, provider := range cfg.AIGate.Providers {
		copyProvider := provider
		if strings.TrimSpace(copyProvider.APIKey) != "" {
			copyProvider.APIKey = "[redacted]"
		}
		redacted.AIGate.Providers[name] = copyProvider
	}
	for _, secret := range []*string{&redacted.Search.KakaoAPIKey, &redacted.Search.NaverClientSecret, &redacted.Search.GoogleAPIKey, &redacted.Cloudflare.APIToken, &redacted.Google.ServiceAccount, &redacted.Runbox.CACert, &redacted.Runbox.ClientCert, &redacted.Runbox.ClientKey} {
		if strings.TrimSpace(*secret) != "" {
			*secret = "[redacted]"
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	err := enc.Encode(&redacted)
	_ = enc.Close()
	if err != nil {
		return "", fmt.Errorf("marshal redacted config: %w", err)
	}
	return buf.String(), nil
}
