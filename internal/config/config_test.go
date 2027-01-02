package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestLoadConfig_ProxiesOnly(t *testing.T) {
	cfg, err := load(t, "proxies:\n  shellbox-score: http://shellbox-score.shellbox\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 8080 || cfg.Server.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadConfig_Rejects(t *testing.T) {
	cases := map[string]string{
		"empty":            "server: {port: 8080}\n",
		"reserved route":   "proxies:\n  healthz: http://x\n",
		"reserved search":  "proxies:\n  search: http://x\n",
		"reserved metrics": "proxies:\n  metrics: http://x\n",
		"reserved cf":      "proxies:\n  cloudflare: http://x\n",
		"metrics no url":   "metrics:\n  queries: {up: up}\n",
		"metrics bad name": "metrics:\n  prometheus: http://p:9090\n  queries: {Node-CPU: up}\n",
		"metrics empty":    "metrics:\n  prometheus: http://p:9090\n  queries: {up: \"\"}\n",
		"route with slash": "proxies:\n  a/b: http://x\n",
		"bad upstream":     "proxies:\n  shellbox-score: shellbox-score.shellbox\n",
		"reserved runbox":  "proxies:\n  runbox: http://x\n",
		"reserved adsense": "proxies:\n  adsense: http://x\n",
		"reserved gcp":     "proxies:\n  gcp: http://x\n",
		"adsense partial":  "adsense:\n  clientID: id\n  clientSecret: s\nproxies:\n  a: http://x\n",
		"billing no key":   "google:\n  billingTable: p.d.t\nproxies:\n  a: http://x\n",
		"billing since":    "google:\n  serviceAccount: '{}'\n  billingTable: p.d.t\n  billingSince: 2026-13\nproxies:\n  a: http://x\n",
		"since no table":   "google:\n  serviceAccount: '{}'\n  gaPropertyID: \"1\"\n  billingSince: 2026-12\nproxies:\n  a: http://x\n",
		"billing table":    "google:\n  serviceAccount: '{}'\n  billingTable: \"p.d.t` x\"\nproxies:\n  a: http://x\n",
		"runbox no certs":  "runbox:\n  dockerHost: tcp://docker:2376\n",
		"runbox bad host":  "runbox:\n  dockerHost: https://docker:2376\n",
	}
	for name, yaml := range cases {
		if _, err := load(t, yaml); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLoadConfig_RejectsUnknownKeys(t *testing.T) {
	if _, err := load(t, "proxies:\n  shellbox-score: http://x\nsearch:\n  kakaoApiKey: k\n"); err == nil {
		t.Fatal("expected error for misspelled key")
	}
}

func TestLoadConfig_ExpandsEnv(t *testing.T) {
	t.Setenv("BOB_TEST_KEY", "from-env")
	t.Setenv("BOB_TEST_HOST", "score.internal")
	cfg, err := load(t, "search:\n  kakaoAPIKey: \"${BOB_TEST_KEY}\"\nproxies:\n  shellbox-score: http://${BOB_TEST_HOST}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Search.KakaoAPIKey != "from-env" || cfg.Proxies["shellbox-score"] != "http://score.internal" {
		t.Fatalf("env not expanded: %+v %+v", cfg.Search, cfg.Proxies)
	}
}

func TestLoadConfig_UnsetEnvIsError(t *testing.T) {
	_, err := load(t, "search:\n  kakaoAPIKey: \"${BOB_TEST_UNSET_KEY}\"\n")
	if err == nil || !strings.Contains(err.Error(), "BOB_TEST_UNSET_KEY") {
		t.Fatalf("expected unset variable error, got %v", err)
	}
}

func TestLoadConfig_SearchEnabledByCredentials(t *testing.T) {
	t.Setenv("BOB_TEST_KAKAO", "kakao-key")
	cfg, err := load(t, "search:\n  kakaoAPIKey: \"${BOB_TEST_KAKAO}\"\n  googleAPIKey: only-key-no-cx\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Search.Enabled() || cfg.Search.KakaoAPIKey != "kakao-key" {
		t.Fatalf("search not enabled: %+v", cfg.Search)
	}
	out, err := RedactedYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "kakao-key") || strings.Contains(out, "only-key-no-cx") {
		t.Fatalf("search keys leaked: %s", out)
	}
}

func TestRedactedYAML_HidesKeys(t *testing.T) {
	cfg, err := load(t, "search:\n  kakaoAPIKey: secret-key\nadsense:\n  clientID: id\n  clientSecret: secret-client\n  refreshToken: secret-token\n")
	if err != nil {
		t.Fatal(err)
	}
	out, err := RedactedYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-key", "secret-client", "secret-token"} {
		if strings.Contains(out, secret) {
			t.Errorf("%s leaked: %s", secret, out)
		}
	}
	if cfg.Search.KakaoAPIKey != "secret-key" || cfg.AdSense.RefreshToken != "secret-token" {
		t.Fatalf("redaction mutated config: %+v %+v", cfg.Search, cfg.AdSense)
	}
}

func TestLoadConfig_Runbox(t *testing.T) {
	t.Setenv("BOB_TEST_DOCKER_KEY", "-----BEGIN PRIVATE KEY-----")
	cfg, err := load(t, "runbox:\n  dockerHost: tcp://docker:2376\n  caCert: ca\n  clientCert: cert\n  clientKey: \"${BOB_TEST_DOCKER_KEY}\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Runbox.Enabled() || cfg.Runbox.ClientKey != "-----BEGIN PRIVATE KEY-----" {
		t.Fatalf("runbox not loaded: %+v", cfg.Runbox)
	}
	out, err := RedactedYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "PRIVATE KEY") {
		t.Fatalf("runbox client key leaked: %s", out)
	}

	if _, err := load(t, "runbox:\n  dockerHost: unix:///var/run/docker.sock\n"); err != nil {
		t.Fatalf("unix dockerHost without certs: %v", err)
	}
}

func TestLoadConfig_Directory(t *testing.T) {
	t.Setenv("BOB_TEST_NS", "blue")
	dir := t.TempDir()
	if _, err := LoadConfig(dir); err == nil {
		t.Error("an empty directory must be an error")
	}
	write := func(name, yaml string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("10-metrics.yaml", "server: {logLevel: debug}\nmetrics:\n  prometheus: http://p:9090\n  queries:\n    pods: count(up{namespace=\"${BOB_TEST_NS}\"})\n")
	write("20-more.yaml", "metrics:\n  queries: {up: up}\nsearch: {kakaoAPIKey: k}\n")
	write("notes.txt", "not: [yaml")
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if q := cfg.Metrics.Queries; len(q) != 2 || q["pods"] != `count(up{namespace="blue"})` || cfg.Metrics.Prometheus != "http://p:9090" {
		t.Errorf("metrics = %+v", cfg.Metrics)
	}
	if !cfg.Search.Enabled() || cfg.Server.LogLevel != "debug" || cfg.Cloudflare.Enabled() {
		t.Errorf("config = %+v", cfg)
	}
	write("30-typo.yaml", "serch: {}\n")
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "30-typo.yaml") {
		t.Errorf("unknown key in a directory file: %v", err)
	}
}

func TestLoadConfig_Stats(t *testing.T) {
	t.Setenv("BOB_TEST_DB_PASSWORD", "db-secret")
	const ok = `
metrics:
  prometheus: http://p:9090
  queries: {up: up, reqs: reqs, reqs_10m: reqs, cpu: cpu}
stats:
  mysql: {addr: "db:3306", database: bob, user: bob, password: "${BOB_TEST_DB_PASSWORD}"}
  bobURL: http://bob
  metrics:
    up: {at: snapshot, daily: median}
    reqs: {at: interval, daily: mean, tenMin: reqs_10m, group: g}
    cpu: {at: interval, daily: mean, group: g}
    disk: {at: snapshot, daily: median, source: docker}
  breakdowns:
    - {label: kind, values: [a, b], base: reqs, metrics: [cpu]}
`
	cfg, err := load(t, ok)
	if err != nil {
		t.Fatal(err)
	}
	out, err := RedactedYAML(cfg)
	if err != nil || strings.Contains(out, "db-secret") || cfg.Stats.MySQL.Password != "db-secret" {
		t.Errorf("password leaked or not read: %v %s", err, out)
	}
	for name, edit := range map[string][2]string{
		"unknown query":     {"    up: {at", "    nope: {at"},
		"unknown at":        {"at: snapshot, daily: median}\n    reqs", "at: later, daily: median}\n    reqs"},
		"unknown rule":      {"up: {at: snapshot, daily: median", "up: {at: snapshot, daily: mode"},
		"unknown 10m query": {"tenMin: reqs_10m", "tenMin: reqs_5m"},
		"docker, no bob":    {"  bobURL: http://bob\n", ""},
		"unknown base":      {"base: reqs", "base: nope"},
		"used twice":        {"metrics: [cpu]", "metrics: [reqs]"},
		"no password":       {`password: "${BOB_TEST_DB_PASSWORD}"`, `password: ""`},
		"no addr":           {`addr: "db:3306"`, `addr: ""`},
	} {
		if !strings.Contains(ok, edit[0]) {
			t.Fatalf("%s: %q is not in the config", name, edit[0])
		}
		if _, err := load(t, strings.Replace(ok, edit[0], edit[1], 1)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
