package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"bob/internal/logging"
)

// Config is read from a YAML file; unknown keys are rejected. Credential values, queries and proxies may reference
// environment variables as ${NAME}, so secrets can come from the environment.
type Config struct {
	Server ServerConfig `yaml:"server"`
	// Search enables /search when at least one engine has credentials.
	Search SearchConfig `yaml:"search"`
	// Metrics enables /metrics/ when it lists queries.
	Metrics MetricsConfig `yaml:"metrics"`
	// Stats enables /stats/ when mysql.addr is set; bob worker collects what it serves.
	Stats StatsConfig `yaml:"stats"`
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

// StatsConfig stores metrics over time in MariaDB: which of the metrics.queries bob worker collects every
// 10 minutes and every hour, and how a day is computed from its hours.
type StatsConfig struct {
	MySQL MySQLConfig `yaml:"mysql"`
	// BobURL is the bob that serves /runbox/docker, for metrics with source docker.
	BobURL  string                 `yaml:"bobURL,omitempty"`
	Metrics map[string]StatsMetric `yaml:"metrics"`
	// Breakdowns store one series per label value (<metric>_<value>).
	Breakdowns []StatsBreakdown `yaml:"breakdowns,omitempty"`
}

// Enabled reports whether /stats/ should be served.
func (c StatsConfig) Enabled() bool {
	return c.MySQL.Addr != ""
}

type MySQLConfig struct {
	Addr     string `yaml:"addr"`
	Database string `yaml:"database"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
}

const (
	// AtSnapshot values hold at their slot; AtInterval values cover the hour before it.
	AtSnapshot = "snapshot"
	AtInterval = "interval"

	DailySum       = "sum"
	DailyMean      = "mean"
	DailyMax       = "max"
	DailyMedian    = "median"
	DailyMedianInt = "medianInt"

	// SourceDocker is the disk usage of the runbox Docker daemon, which can only be read as it is now and comes from bobURL.
	SourceDocker = "docker"
)

// StatsMetric is a name of metrics.queries, or any name with a source.
type StatsMetric struct {
	At    string `yaml:"at"`
	Daily string `yaml:"daily"`
	// Group names metrics whose days only count the hours in which the whole group was measured.
	Group string `yaml:"group,omitempty"`
	// TenMin is the query for the 10-minute slots when it is not the same one.
	TenMin string `yaml:"tenMin,omitempty"`
	Source string `yaml:"source,omitempty"`
	// Since (RFC3339) is the first slot to ask for.
	Since string `yaml:"since,omitempty"`
}

// StatsBreakdown splits metrics by a label. Base counts what the others measure: without it, or when a
// counted value has no series in another metric, the slot is not measured.
type StatsBreakdown struct {
	Label   string   `yaml:"label"`
	Values  []string `yaml:"values"`
	Base    string   `yaml:"base"`
	Metrics []string `yaml:"metrics"`
}

func (c *Config) validateStats() error {
	s := c.Stats
	if !s.Enabled() {
		if len(s.Metrics) > 0 || s.MySQL != (MySQLConfig{}) {
			return fmt.Errorf("config stats needs mysql.addr")
		}
		return nil
	}
	if s.MySQL.Database == "" || s.MySQL.User == "" || s.MySQL.Password == "" {
		return fmt.Errorf("config stats.mysql needs database, user and password")
	}
	if len(s.Metrics) == 0 {
		return fmt.Errorf("config stats.metrics is empty")
	}
	hasQuery := func(name string) bool { return c.Metrics.Queries[name] != "" }
	for name, m := range s.Metrics {
		if !metricName.MatchString(name) || len(name) > 48 {
			return fmt.Errorf("config stats.metrics: invalid name %q", name)
		}
		if m.At != AtSnapshot && m.At != AtInterval {
			return fmt.Errorf("config stats.metrics.%s.at must be %s or %s", name, AtSnapshot, AtInterval)
		}
		if !slices.Contains([]string{DailySum, DailyMean, DailyMax, DailyMedian, DailyMedianInt}, m.Daily) {
			return fmt.Errorf("config stats.metrics.%s.daily: unknown rule %q", name, m.Daily)
		}
		switch m.Source {
		case "":
			if !hasQuery(name) {
				return fmt.Errorf("config stats.metrics.%s is not in metrics.queries", name)
			}
		case SourceDocker:
			if u, err := url.Parse(s.BobURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("config stats.metrics.%s: source docker needs stats.bobURL (http)", name)
			}
		default:
			return fmt.Errorf("config stats.metrics.%s: unknown source %q", name, m.Source)
		}
		if m.TenMin != "" && !hasQuery(m.TenMin) {
			return fmt.Errorf("config stats.metrics.%s.tenMin: %q is not in metrics.queries", name, m.TenMin)
		}
		if m.Since != "" {
			if _, err := time.Parse(time.RFC3339, m.Since); err != nil {
				return fmt.Errorf("config stats.metrics.%s.since must be RFC3339", name)
			}
		}
	}
	used := map[string]bool{}
	for i, b := range s.Breakdowns {
		if b.Label == "" || b.Base == "" || len(b.Values) == 0 {
			return fmt.Errorf("config stats.breakdowns[%d] needs label, values and base", i)
		}
		for _, name := range append([]string{b.Base}, b.Metrics...) {
			if m, ok := s.Metrics[name]; !ok || m.Source != "" || used[name] {
				return fmt.Errorf("config stats.breakdowns[%d]: %q must be one of stats.metrics, in one breakdown", i, name)
			}
			used[name] = true
		}
		for _, v := range b.Values {
			if !metricName.MatchString(v) || len(v) > 15 {
				return fmt.Errorf("config stats.breakdowns[%d]: invalid value %q", i, v)
			}
		}
	}
	return nil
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

var reservedRoutes = []string{"adsense", "cloudflare", "ga", "gcp", "gsc", "healthz", "metrics", "runbox", "search", "stats"}

// configFiles is path itself, or the *.yaml files of the directory in name order.
func configFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if !info.IsDir() {
		return []string{path}, nil
	}
	files, err := filepath.Glob(filepath.Join(path, "*.yaml"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("config directory %q has no *.yaml file", path)
	}
	return files, nil
}

// readFile adds a file to cfg. Maps are merged; any other key that an earlier file set is replaced.
func readFile(path string, cfg *Config) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file %q: %w", path, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse config file %q: %w", path, err)
	}
	return nil
}

// LoadConfig reads a file, or every *.yaml file of a directory as one config.
func LoadConfig(path string) (*Config, error) {
	files, err := configFiles(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	for _, file := range files {
		if err := readFile(file, &cfg); err != nil {
			return nil, err
		}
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
		"stats.mysql.addr":         &cfg.Stats.MySQL.Addr,
		"stats.mysql.database":     &cfg.Stats.MySQL.Database,
		"stats.mysql.user":         &cfg.Stats.MySQL.User,
		"stats.mysql.password":     &cfg.Stats.MySQL.Password,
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
			query, err := expandEnv("metrics.queries."+name, query)
			if err != nil {
				return nil, err
			}
			cfg.Metrics.Queries[name] = query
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

	if err := cfg.validateStats(); err != nil {
		return nil, err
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
	if !cfg.Search.Enabled() && !cfg.Metrics.Enabled() && !cfg.Cloudflare.Enabled() && !cfg.Google.Enabled() && !cfg.AdSense.Enabled() && !cfg.Runbox.Enabled() && len(cfg.Proxies) == 0 {
		return nil, fmt.Errorf("config must enable search, metrics, cloudflare, google, adsense or runbox, or define at least one proxy")
	}
	return &cfg, nil
}

// RedactedYAML renders the config for the startup log with API keys hidden.
func RedactedYAML(cfg *Config) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("config is nil")
	}

	redacted := *cfg
	for _, secret := range []*string{&redacted.Search.KakaoAPIKey, &redacted.Search.NaverClientSecret, &redacted.Search.GoogleAPIKey, &redacted.Cloudflare.APIToken, &redacted.Google.ServiceAccount, &redacted.AdSense.ClientSecret, &redacted.AdSense.RefreshToken, &redacted.Stats.MySQL.Password, &redacted.Runbox.CACert, &redacted.Runbox.ClientCert, &redacted.Runbox.ClientKey} {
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
