package config

import "testing"

func TestValidateRejectsInvalidPort(t *testing.T) {
	cfg := Config{Port: "abc", QueueBuffer: 1, RequestTimeoutSec: 15, QueueBackend: "log", RequireSecrets: false, Environment: "local"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid port error")
	}
}

func TestValidateRejectsWeakAdminSecret(t *testing.T) {
	cfg := Config{
		Environment:         "prod",
		Port:                "8080",
		QueueBuffer:         100,
		RequestTimeoutSec:   15,
		QueueBackend:        "log",
		RequireSecrets:      true,
		SlackSigningSecret:  "test-slack-secret-1x",
		GitHubWebhookSecret: "test-github-secret-2x",
		GitLabWebhookToken:  "test-gitlab-token-3x",
		TeamsClientState:    "test-teams-state-4x",
		AdminAuthEnabled:    true,
		AdminJWTIssuer:      "teampulse",
		AdminJWTAudience:    "ops",
		AdminJWTSecret:      "change-me",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected weak admin jwt secret error")
	}
}

func TestValidateRejectsRequireSecretsFalseInProd(t *testing.T) {
	cfg := Config{Environment: "prod", Port: "8080", QueueBuffer: 1, RequestTimeoutSec: 15, QueueBackend: "log", RequireSecrets: false}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for REQUIRE_SECRETS=false in prod")
	}
}

func TestValidateAllowsRequireSecretsFalseInTestEnv(t *testing.T) {
	cfg := Config{Environment: "test", Port: "8080", QueueBuffer: 1, RequestTimeoutSec: 15, QueueBackend: "log", RequireSecrets: false}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected test env to allow REQUIRE_SECRETS=false, got %v", err)
	}
}

func TestIsNonProdEnvironmentExactMatch(t *testing.T) {
	nonProd := []string{"dev", "development", "test", "testing", "local", "ci", "staging", "sandbox", " DEV ", "Staging"}
	for _, env := range nonProd {
		if !IsNonProdEnvironment(env) {
			t.Errorf("IsNonProdEnvironment(%q) = false, want true", env)
		}
	}
	prodLike := []string{"", "prod", "production", "integration-test", "prod-test", "dev-foo", "localdev", "mytest", "staging2"}
	for _, env := range prodLike {
		if IsNonProdEnvironment(env) {
			t.Errorf("IsNonProdEnvironment(%q) = true, want false (prod-like/fail-closed)", env)
		}
	}
}

func validProviderConfig() Config {
	return Config{
		Environment:         "local",
		Port:                "8080",
		QueueBuffer:         100,
		RequestTimeoutSec:   15,
		QueueBackend:        "log",
		RequireSecrets:      true,
		SlackSigningSecret:  "test-slack-secret-1x",
		GitHubWebhookSecret: "test-github-secret-2x",
		GitLabWebhookToken:  "test-gitlab-token-3x",
		TeamsClientState:    "test-teams-state-4x",
	}
}

func TestValidateAcceptsStrongProviderSecrets(t *testing.T) {
	cfg := validProviderConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
}

func TestValidateRejectsShortProviderSecret(t *testing.T) {
	cfg := validProviderConfig()
	cfg.SlackSigningSecret = "short"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected short SLACK_SIGNING_SECRET error")
	}
}

func TestValidateRejectsWeakProviderSecret(t *testing.T) {
	cfg := validProviderConfig()
	cfg.GitHubWebhookSecret = "aaaaaaaaaaaaaaaa"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected weak GITHUB_WEBHOOK_SECRET error")
	}
}

func TestValidateRejectsAdminAuthDisabledInProd(t *testing.T) {
	cfg := validProviderConfig()
	cfg.Environment = "prod"
	cfg.AdminAuthEnabled = false
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected ADMIN_AUTH_ENABLED prod ban error")
	}
}

func TestValidateRejectsChaosInProd(t *testing.T) {
	cfg := validProviderConfig()
	cfg.Environment = "prod"
	cfg.AdminAuthEnabled = true
	cfg.AdminJWTIssuer = "teampulse"
	cfg.AdminJWTAudience = "ops"
	cfg.AdminJWTSecret = "this-is-a-very-strong-secret-with-32+"
	cfg.AdminAllowCIDRs = []string{"10.0.0.0/8"}
	cfg.ChaosEnabled = true
	cfg.ChaosErrorRate = 0.1
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected CHAOS_ENABLED prod ban error")
	}
}

func TestValidateRejectsWildcardTrustedProxyCIDR(t *testing.T) {
	for _, cidr := range []string{"0.0.0.0/0", "::/0"} {
		cfg := validProviderConfig()
		cfg.TrustedProxyCIDRs = []string{cidr}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected wildcard TRUSTED_PROXY_CIDRS error for %q", cidr)
		}
	}
}

func TestValidateRejectsWildcardAdminCIDR(t *testing.T) {
	cfg := validProviderConfig()
	cfg.AdminAuthEnabled = true
	cfg.AdminJWTIssuer = "teampulse"
	cfg.AdminJWTAudience = "ops"
	cfg.AdminJWTSecret = "this-is-a-very-strong-secret-with-32+"
	cfg.AdminAllowCIDRs = []string{"0.0.0.0/0"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected wildcard ADMIN_ALLOW_CIDRS error")
	}
}

func TestLoadFromMapUISmokeAndNewFields(t *testing.T) {
	cfg := LoadFromMap(map[string]string{
		"UI_SMOKE_TEST_ENABLED":     "true",
		"REDIS_CLUSTER_ADDRS":       "redis-a:6379,redis-b:6379",
		"RATE_LIMIT_COMBINED":       "true",
		"HTTP_H2C_ENABLED":          "true",
		"OTEL_TRACES_SAMPLER_RATIO": "0.5",
	})
	if !cfg.UISmokeTestEnabled {
		t.Fatal("UI_SMOKE_TEST_ENABLED=true not loaded from map")
	}
	if len(cfg.RedisClusterAddrs) != 2 {
		t.Fatalf("RedisClusterAddrs = %v, want 2 entries", cfg.RedisClusterAddrs)
	}
	if !cfg.RateLimitCombined || !cfg.HTTPH2CEnabled {
		t.Fatalf("expected RateLimitCombined and HTTPH2CEnabled true, got %v/%v", cfg.RateLimitCombined, cfg.HTTPH2CEnabled)
	}
	if cfg.OTELTracesSamplerRatio != 0.5 {
		t.Fatalf("OTELTracesSamplerRatio = %f, want 0.5", cfg.OTELTracesSamplerRatio)
	}
	if LoadFromMap(map[string]string{}).UISmokeTestEnabled {
		t.Fatal("UI_SMOKE_TEST_ENABLED default must be false")
	}
}

func TestLoadFromEnvUISmoke(t *testing.T) {
	t.Setenv("UI_SMOKE_TEST_ENABLED", "true")
	if !LoadFromEnv().UISmokeTestEnabled {
		t.Fatal("expected UISmokeTestEnabled=true from env")
	}
}

func TestConfigsEqualCoversAllFields(t *testing.T) {
	base := validProviderConfig()
	if !configsEqual(base, base) {
		t.Fatal("identical configs must be equal")
	}
	mutations := []func(*Config){
		func(c *Config) { c.LogLevel = "debug" },
		func(c *Config) { c.HTTPH2CEnabled = true },
		func(c *Config) { c.OTELTracesSamplerRatio = 0.9 },
		func(c *Config) { c.RedisPoolSize = 99 },
		func(c *Config) { c.RateLimitCombined = true },
		func(c *Config) { c.RedisClusterAddrs = []string{"redis-a:6379"} },
		func(c *Config) { c.CircuitBreakerThreshold = 7 },
		func(c *Config) { c.PIIScrubAsync = true },
		func(c *Config) { c.QueueBatchSize = 5 },
		func(c *Config) { c.RetryWorkers = 3 },
		func(c *Config) { c.UISmokeTestEnabled = true },
		func(c *Config) { c.PubSubBatchDelayMs = 99 },
		func(c *Config) { c.HTTPMaxInflight = 1 },
	}
	for i, mutate := range mutations {
		altered := base
		mutate(&altered)
		if configsEqual(base, altered) {
			t.Fatalf("mutation %d not detected by configsEqual", i)
		}
	}
}

func TestValidateRejectsPubSubIDsWithWhitespace(t *testing.T) {
	cfg := Config{
		Environment:       "local",
		Port:              "8080",
		QueueBuffer:       100,
		RequestTimeoutSec: 15,
		QueueBackend:      "pubsub",
		PubSubProjectID:   "my project",
		PubSubTopicID:     "topic",
		RequireSecrets:    false,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected pubsub whitespace validation error")
	}
}

func TestValidateRequiresAdminCIDRsInProdWhenAdminAuthEnabled(t *testing.T) {
	cfg := Config{
		Environment:         "prod",
		Port:                "8080",
		QueueBuffer:         100,
		RequestTimeoutSec:   15,
		QueueBackend:        "log",
		RequireSecrets:      true,
		SlackSigningSecret:  "test-slack-secret-1x",
		GitHubWebhookSecret: "test-github-secret-2x",
		GitLabWebhookToken:  "test-gitlab-token-3x",
		TeamsClientState:    "test-teams-state-4x",
		AdminAuthEnabled:    true,
		AdminJWTIssuer:      "teampulse",
		AdminJWTAudience:    "ops",
		AdminJWTSecret:      "this-is-a-very-strong-secret-with-32+",
		AdminAllowCIDRs:     nil,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected ADMIN_ALLOW_CIDRS validation error")
	}
}

func TestValidateRejectsInvalidAdminCIDR(t *testing.T) {
	cfg := Config{
		Environment:         "staging",
		Port:                "8080",
		QueueBuffer:         100,
		RequestTimeoutSec:   15,
		QueueBackend:        "log",
		RequireSecrets:      true,
		SlackSigningSecret:  "test-slack-secret-1x",
		GitHubWebhookSecret: "test-github-secret-2x",
		GitLabWebhookToken:  "test-gitlab-token-3x",
		TeamsClientState:    "test-teams-state-4x",
		AdminAuthEnabled:    true,
		AdminJWTIssuer:      "teampulse",
		AdminJWTAudience:    "ops",
		AdminJWTSecret:      "this-is-a-very-strong-secret-with-32+",
		AdminAllowCIDRs:     []string{"invalid"},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid admin CIDR error")
	}
}

func TestValidateRejectsInvalidTrustedProxyCIDR(t *testing.T) {
	cfg := Config{
		Environment:       "local",
		Port:              "8080",
		QueueBuffer:       100,
		RequestTimeoutSec: 15,
		QueueBackend:      "log",
		RequireSecrets:    false,
		TrustedProxyCIDRs: []string{"not-a-cidr"},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid TRUSTED_PROXY_CIDRS error")
	}
}

func TestValidateRejectsInvalidDedupTTL(t *testing.T) {
	cfg := Config{
		Environment:       "local",
		Port:              "8080",
		QueueBuffer:       100,
		RequestTimeoutSec: 15,
		QueueBackend:      "log",
		RequireSecrets:    false,
		DedupTTLSeconds:   999999,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid DEDUP_TTL_SEC error")
	}
}

func TestValidateRejectsEmptyFailedStorePathWhenEnabled(t *testing.T) {
	cfg := Config{
		Environment:        "local",
		Port:               "8080",
		QueueBuffer:        100,
		RequestTimeoutSec:  15,
		QueueBackend:       "log",
		RequireSecrets:     false,
		FailedStoreEnabled: true,
		FailedStorePath:    "  ",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected FAILED_EVENT_STORE_PATH validation error")
	}
}

func TestValidateRejectsEmptyReplayAuditPathWhenEnabled(t *testing.T) {
	cfg := Config{
		Environment:        "local",
		Port:               "8080",
		QueueBuffer:        100,
		RequestTimeoutSec:  15,
		QueueBackend:       "log",
		RequireSecrets:     false,
		ReplayAuditEnabled: true,
		ReplayAuditPath:    " ",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected REPLAY_AUDIT_PATH validation error")
	}
}

func TestValidateRejectsEmptySecurityAuditPathWhenEnabled(t *testing.T) {
	cfg := Config{
		Environment:                "local",
		Port:                       "8080",
		QueueBuffer:                100,
		RequestTimeoutSec:          15,
		QueueBackend:               "log",
		RequireSecrets:             false,
		SecurityAuditEnabled:       true,
		SecurityAuditPath:          " ",
		SecurityAuditRetentionDays: 30,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected SECURITY_AUDIT_PATH validation error")
	}
}

func TestValidateRejectsInvalidSecurityAuditRetentionDays(t *testing.T) {
	cfg := Config{
		Environment:                "local",
		Port:                       "8080",
		QueueBuffer:                100,
		RequestTimeoutSec:          15,
		QueueBackend:               "log",
		RequireSecrets:             false,
		SecurityAuditEnabled:       true,
		SecurityAuditPath:          "data/security-audit.jsonl",
		SecurityAuditRetentionDays: 0,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected SECURITY_AUDIT_RETENTION_DAYS validation error")
	}
}

func TestValidateRejectsInvalidQueueWorkers(t *testing.T) {
	cfg := Config{
		Environment:       "local",
		Port:              "8080",
		QueueBuffer:       100,
		QueueWorkers:      2048,
		RequestTimeoutSec: 15,
		QueueBackend:      "log",
		RequireSecrets:    false,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected QUEUE_WORKERS validation error")
	}
}

func TestValidateRejectsInvalidQueueBulkheadBuffer(t *testing.T) {
	cfg := Config{
		Environment:                  "local",
		Port:                         "8080",
		QueueBuffer:                  100,
		QueueBulkheadBufferPerSource: -1,
		RequestTimeoutSec:            15,
		QueueBackend:                 "log",
		RequireSecrets:               false,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected QUEUE_BULKHEAD_BUFFER_PER_SOURCE validation error")
	}
}

func TestValidateRejectsInvalidPubSubPublishTimeout(t *testing.T) {
	cfg := Config{
		Environment:             "local",
		Port:                    "8080",
		QueueBuffer:             100,
		RequestTimeoutSec:       15,
		QueueBackend:            "log",
		RequireSecrets:          false,
		PubSubPublishTimeoutSec: -1,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected PUBSUB_PUBLISH_TIMEOUT_SEC validation error")
	}
}

func TestValidateRequiresRedisAddrForRedisRateLimitBackend(t *testing.T) {
	cfg := Config{
		Environment:       "local",
		Port:              "8080",
		QueueBuffer:       100,
		RequestTimeoutSec: 15,
		QueueBackend:      "log",
		RequireSecrets:    false,
		RateLimitBackend:  "redis",
		RedisAddr:         "   ",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected REDIS_ADDR validation error for redis rate limiting")
	}
}

func TestValidateRejectsInvalidPubSubFlowControlBehavior(t *testing.T) {
	cfg := Config{
		Environment:               "local",
		Port:                      "8080",
		QueueBuffer:               100,
		RequestTimeoutSec:         15,
		QueueBackend:              "log",
		RequireSecrets:            false,
		PubSubFlowControlBehavior: "drop",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected PUBSUB_FLOW_CONTROL_BEHAVIOR validation error")
	}
}

func TestValidateRejectsInvalidQueueBackpressureLimits(t *testing.T) {
	cfg := Config{
		Environment:                       "local",
		Port:                              "8080",
		QueueBuffer:                       100,
		RequestTimeoutSec:                 15,
		QueueBackend:                      "log",
		RequireSecrets:                    false,
		QueueBackpressureEnabled:          true,
		QueueBackpressureSoftLimitPercent: 90,
		QueueBackpressureHardLimitPercent: 80,
		QueueFailureBudgetPercent:         15,
		QueueFailureBudgetWindow:          100,
		QueueFailureBudgetMinSamples:      20,
		QueueThrottleRetryAfterSec:        5,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid backpressure limit error")
	}
}

func TestValidateRejectsQueueFailureBudgetMinSamplesAboveWindow(t *testing.T) {
	cfg := Config{
		Environment:                       "local",
		Port:                              "8080",
		QueueBuffer:                       100,
		RequestTimeoutSec:                 15,
		QueueBackend:                      "log",
		RequireSecrets:                    false,
		QueueBackpressureEnabled:          true,
		QueueBackpressureSoftLimitPercent: 70,
		QueueBackpressureHardLimitPercent: 90,
		QueueFailureBudgetPercent:         15,
		QueueFailureBudgetWindow:          10,
		QueueFailureBudgetMinSamples:      20,
		QueueThrottleRetryAfterSec:        5,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid failure budget sample window error")
	}
}
