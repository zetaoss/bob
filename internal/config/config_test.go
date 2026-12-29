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
	if cfg.AIGate.Enabled() || cfg.Server.Port != 8080 || cfg.Server.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadConfig_AIGateDefaults(t *testing.T) {
	cfg, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: k}\n")
	if err != nil {
		t.Fatal(err)
	}
	if !*cfg.AIGate.ValidateModelsOnStartup || *cfg.AIGate.Fallback.MaxFallbacks != 2 || cfg.AIGate.Fallback.PerAttemptTimeout == 0 {
		t.Fatalf("unexpected aigate defaults: %+v", cfg.AIGate)
	}
}

func TestLoadConfig_Rejects(t *testing.T) {
	cases := map[string]string{
		"empty":            "server: {port: 8080}\n",
		"reserved route":   "proxies:\n  aigate: http://x\n",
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
		"no providers":     "aigate:\n  models: [gemini/x]\n",
	}
	for name, yaml := range cases {
		if _, err := load(t, yaml); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLoadConfig_RejectsUnknownKeys(t *testing.T) {
	if _, err := load(t, "proxies:\n  search: http://search\naigate:\n  fallbak: {maxFallbacks: 3}\n"); err == nil {
		t.Fatal("expected error for misspelled key")
	}
}

func TestLoadConfig_ExpandsEnv(t *testing.T) {
	t.Setenv("BOB_TEST_KEY", "from-env")
	t.Setenv("BOB_TEST_HOST", "score.internal")
	cfg, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: \"${BOB_TEST_KEY}\"}\nproxies:\n  shellbox-score: http://${BOB_TEST_HOST}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AIGate.Providers["gemini"].APIKey != "from-env" || cfg.Proxies["shellbox-score"] != "http://score.internal" {
		t.Fatalf("env not expanded: %+v %+v", cfg.AIGate.Providers, cfg.Proxies)
	}
}

func TestLoadConfig_UnsetEnvIsError(t *testing.T) {
	_, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: \"${BOB_TEST_UNSET_KEY}\"}\n")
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
	cfg, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: secret-key}\n")
	if err != nil {
		t.Fatal(err)
	}
	out, err := RedactedYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "secret-key") || cfg.AIGate.Providers["gemini"].APIKey != "secret-key" {
		t.Fatalf("redaction leaked or mutated config: %s", out)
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

func TestLoadConfig_CloudflareAccountID(t *testing.T) {
	t.Setenv("BOB_TEST_ACCOUNT", "acct-1")
	cfg, err := load(t, "aigate:\n  models: [cloudflare/@cf/x]\n  providers:\n    cloudflare: {apiKey: k, accountId: \"${BOB_TEST_ACCOUNT}\"}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AIGate.Providers["cloudflare"].AccountID != "acct-1" {
		t.Fatalf("accountId not expanded: %+v", cfg.AIGate.Providers["cloudflare"])
	}
	if _, err := load(t, "aigate:\n  models: [cloudflare/@cf/x]\n  providers:\n    cloudflare: {apiKey: k}\n"); err == nil {
		t.Fatal("expected an error without cloudflare accountId")
	}
}

func TestLoadConfig_MaxFallbacks(t *testing.T) {
	cfg, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: k}\n  fallback: {maxFallbacks: 0}\n")
	if err != nil || *cfg.AIGate.Fallback.MaxFallbacks != 0 {
		t.Fatalf("expected maxFallbacks 0 to be kept, got %v %v", cfg, err)
	}
	if _, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: k}\n  fallback: {maxFallbacks: -1}\n"); err == nil {
		t.Fatal("expected an error for negative maxFallbacks")
	}
	if _, err := load(t, "aigate:\n  models: [gemini/x]\n  providers:\n    gemini: {apiKey: k}\n  fallback: {rounds: 2}\n"); err == nil {
		t.Fatal("expected the removed rounds key to be rejected")
	}
}

func TestLoadConfig_AssumeAvailableAndUnavailable(t *testing.T) {
	validYAML := `
aigate:
  models:
    - gemini/a
    - gemini/b
    - gemini/c
  assumeAvailable:
    - gemini/a
  assumeUnavailable:
    - gemini/b
  providers:
    gemini: {apiKey: k}
`
	cfg, err := load(t, validYAML)
	if err != nil {
		t.Fatalf("unexpected error loading valid assume config: %v", err)
	}
	if len(cfg.AIGate.AssumeAvailable) != 1 || cfg.AIGate.AssumeAvailable[0] != "gemini/a" {
		t.Fatalf("unexpected assumeAvailable: %v", cfg.AIGate.AssumeAvailable)
	}
	if len(cfg.AIGate.AssumeUnavailable) != 1 || cfg.AIGate.AssumeUnavailable[0] != "gemini/b" {
		t.Fatalf("unexpected assumeUnavailable: %v", cfg.AIGate.AssumeUnavailable)
	}

	unconfiguredYAML := `
aigate:
  models: [gemini/a]
  assumeAvailable: [gemini/unknown]
  providers:
    gemini: {apiKey: k}
`
	if _, err := load(t, unconfiguredYAML); err == nil {
		t.Fatal("expected error when model in assumeAvailable is not in models")
	}

	overlapYAML := `
aigate:
  models: [gemini/a]
  assumeAvailable: [gemini/a]
  assumeUnavailable: [gemini/a]
  providers:
    gemini: {apiKey: k}
`
	if _, err := load(t, overlapYAML); err == nil {
		t.Fatal("expected error when model appears in both assumeAvailable and assumeUnavailable")
	}
}
