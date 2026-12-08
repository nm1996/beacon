package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// writeConfig writes content to a TOML file in a temporary directory and
// returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "beacon.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return path
}

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("expected default config to be valid, got %v", err)
	}
}

func TestLoadWithoutPathReturnsDefaults(t *testing.T) {
	config, err := Load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if !reflect.DeepEqual(config, Default()) {
		t.Errorf("expected defaults, got %+v", config)
	}
}

func TestExampleConfigMatchesDefaults(t *testing.T) {
	config, err := Load(filepath.Join("..", "..", "configs", "beacon.example.toml"))
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}

	if !reflect.DeepEqual(config, Default()) {
		t.Errorf("example config and Default() have drifted apart:\nexample: %+v\ndefault: %+v", config, Default())
	}
}

func TestLoadOverridesOnlyGivenKeys(t *testing.T) {
	path := writeConfig(t, `
[server]
port = 9090
read_timeout = "1m30s"

[registry]
service_ttl = "2m"
max_name_length = 100
max_address_length = 120

[logging]
format = "text"
`)

	config, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	want := Default()
	want.Server.Port = 9090
	want.Server.ReadTimeout = 90 * time.Second
	want.Registry.ServiceTTL = 2 * time.Minute
	want.Registry.MaxNameLength = 100
	want.Registry.MaxAddressLength = 120
	want.Logging.Format = "text"

	if !reflect.DeepEqual(config, want) {
		t.Errorf("expected %+v, got %+v", want, config)
	}
}

func TestLoadEmptyFileReturnsDefaults(t *testing.T) {
	config, err := Load(writeConfig(t, ""))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if !reflect.DeepEqual(config, Default()) {
		t.Errorf("expected defaults, got %+v", config)
	}
}

func TestLoadFailures(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr []string
	}{
		{name: "invalid TOML", content: `[server`, wantErr: []string{"read config"}},
		{name: "wrong value type", content: "[server]\nport = \"8080\"", wantErr: []string{"read config"}},
		{name: "unparsable duration", content: "[registry]\nservice_ttl = \"soon\"", wantErr: []string{"read config"}},
		{name: "unknown key", content: "[server]\nprot = 8080", wantErr: []string{"unknown keys", "server.prot"}},
		{name: "unknown section", content: "[tracing]\nenabled = true", wantErr: []string{"unknown keys", "tracing"}},
		{name: "port out of range", content: "[server]\nport = 70000", wantErr: []string{"server.port"}},
		{name: "zero timeout", content: "[server]\nwrite_timeout = \"0s\"", wantErr: []string{"server.write_timeout"}},
		{name: "fractional TTL", content: "[registry]\nservice_ttl = \"1.5s\"\ncleanup_interval = \"1s\"", wantErr: []string{"registry.service_ttl must be a whole number of seconds"}},
		{name: "negative per-owner limit", content: "[registry]\nmax_instances_per_owner = -1", wantErr: []string{"registry.max_instances_per_owner must be between 0 (no limit) and registry.max_instances (10000), got -1"}},
		{name: "per-owner limit above the total", content: "[registry]\nmax_instances = 10\nmax_instances_per_owner = 11", wantErr: []string{"registry.max_instances_per_owner must be between 0 (no limit) and registry.max_instances (10), got 11"}},
		{name: "negative registration rate", content: "[rate_limit]\nregistrations_per_second = -1", wantErr: []string{"rate_limit.registrations_per_second must be 0 (off) or a positive number, got -1"}},
		{name: "infinite auth failure rate", content: "[rate_limit]\nauth_failures_per_second = inf", wantErr: []string{"rate_limit.auth_failures_per_second must be 0 (off) or a positive number"}},
		{name: "zero burst while on", content: "[rate_limit]\nregistration_burst = 0", wantErr: []string{"rate_limit.registration_burst must be at least 1 while rate_limit.registrations_per_second is on, got 0"}},
		{name: "zero auth burst while on", content: "[rate_limit]\nauth_failure_burst = 0", wantErr: []string{"rate_limit.auth_failure_burst must be at least 1"}},
		{name: "zero max instances", content: "[registry]\nmax_instances = 0", wantErr: []string{"registry.max_instances must be positive"}},
		{name: "negative TTL", content: "[registry]\nservice_ttl = \"-5s\"", wantErr: []string{"registry.service_ttl"}},
		{name: "sub-second TTL", content: "[registry]\nservice_ttl = \"500ms\"\ncleanup_interval = \"100ms\"", wantErr: []string{"registry.service_ttl must be at least 1s"}},
		{name: "zero name length", content: "[registry]\nmax_name_length = 0", wantErr: []string{"registry.max_name_length must be between 1 and 253, got 0"}},
		{name: "name length over 253", content: "[registry]\nmax_name_length = 254", wantErr: []string{"registry.max_name_length must be between 1 and 253, got 254"}},
		{name: "negative address length", content: "[registry]\nmax_address_length = -1", wantErr: []string{"registry.max_address_length must be between 1 and 253, got -1"}},
		{name: "address length over 253", content: "[registry]\nmax_address_length = 254", wantErr: []string{"registry.max_address_length must be between 1 and 253, got 254"}},
		{name: "zero body limit", content: "[server]\nmax_request_body_bytes = 0", wantErr: []string{"server.max_request_body_bytes"}},
		{name: "sub-second reload interval", content: "[server]\nreload_interval = \"500ms\"", wantErr: []string{"server.reload_interval must be 0s (off) or at least 1s"}},
		{name: "advertise address without port", content: "[server]\nadvertise_address = \"beacon-0\"", wantErr: []string{"server.advertise_address must be host:port"}},
		{name: "advertise address without host", content: "[server]\nadvertise_address = \":8080\"", wantErr: []string{"server.advertise_address must name a host"}},
		{name: "advertise address with a URL", content: "[server]\nadvertise_address = \"http://beacon:8080\"", wantErr: []string{"server.advertise_address"}},
		{name: "advertise address port out of range", content: "[server]\nadvertise_address = \"beacon:0\"", wantErr: []string{"server.advertise_address must end in a port between 1 and 65535"}},

		{name: "watch interval too short", content: "[grpc]\nwatch_interval = \"10ms\"", wantErr: []string{"grpc.watch_interval must be between 100ms and registry.service_ttl"}},
		{name: "watch interval over the TTL", content: "[grpc]\nwatch_interval = \"1m\"", wantErr: []string{"grpc.watch_interval"}},
		{name: "negative reload interval", content: "[server]\nreload_interval = \"-1s\"", wantErr: []string{"server.reload_interval"}},
		{name: "unknown log level", content: "[logging]\nlevel = \"verbose\"", wantErr: []string{"logging.level"}},
		{name: "unknown log format", content: "[logging]\nformat = \"xml\"", wantErr: []string{"logging.format"}},
		{name: "metrics flag is not a boolean", content: "[metrics]\nenabled = \"yes\"", wantErr: []string{"read config"}},
		{name: "unknown storage backend", content: "[storage]\nbackend = \"redis\"", wantErr: []string{`storage.backend must be one of memory, postgres, got "redis"`}},
		{name: "empty storage backend", content: "[storage]\nbackend = \"\"", wantErr: []string{"storage.backend"}},
		{
			name:    "cleanup interval longer than TTL",
			content: "[registry]\nservice_ttl = \"10s\"\ncleanup_interval = \"20s\"",
			wantErr: []string{"registry.cleanup_interval (20s) must not be longer than registry.service_ttl (10s)"},
		},
		{
			name:    "TLS certificate without key",
			content: "[tls]\ncert_file = \"cert.pem\"",
			wantErr: []string{"tls.cert_file and tls.key_file must be set together"},
		},
		{
			name:    "TLS key without certificate",
			content: "[tls]\nkey_file = \"key.pem\"",
			wantErr: []string{"tls.cert_file and tls.key_file must be set together"},
		},
		{
			name:    "client CA without TLS",
			content: "[tls]\nclient_ca_file = \"clients.pem\"\n[auth]\nenabled = true\ntokens_file = \"tokens.toml\"",
			wantErr: []string{"tls.client_ca_file needs tls.cert_file and tls.key_file"},
		},
		{
			name:    "client CA without auth",
			content: "[tls]\ncert_file = \"cert.pem\"\nkey_file = \"key.pem\"\nclient_ca_file = \"clients.pem\"",
			wantErr: []string{"tls.client_ca_file needs auth.enabled = true"},
		},
		{name: "auth without tokens file", content: "[auth]\nenabled = true", wantErr: []string{"auth.tokens_file must be set when auth.enabled is true"}},
		{name: "auth flag is not a boolean", content: "[auth]\nenabled = \"yes\"", wantErr: []string{"read config"}},
		{name: "unknown TLS key", content: "[tls]\nca_file = \"ca.pem\"", wantErr: []string{"unknown keys", "tls.ca_file"}},
		{
			name:    "several problems at once",
			content: "[server]\nport = 0\n[registry]\ncleanup_interval = \"0s\"",
			wantErr: []string{"server.port", "registry.cleanup_interval"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.content))
			if err == nil {
				t.Fatal("expected an error")
			}

			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("expected error to mention %q, got %v", want, err)
				}
			}
		})
	}
}

func TestCleanupIntervalMayEqualTTL(t *testing.T) {
	path := writeConfig(t, "[registry]\nservice_ttl = \"10s\"\ncleanup_interval = \"10s\"")

	if _, err := Load(path); err != nil {
		t.Errorf("expected an interval equal to the TTL to be accepted, got %v", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.toml"))

	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected a file-not-found error, got %v", err)
	}
}

func TestClientCAWithTLSAndAuthIsAccepted(test *testing.T) {
	path := writeConfig(test, "[tls]\ncert_file = \"cert.pem\"\nkey_file = \"key.pem\"\nclient_ca_file = \"clients.pem\"\n"+
		"[auth]\nenabled = true\ntokens_file = \"tokens.toml\"")

	config, err := Load(path)
	if err != nil {
		test.Fatalf("load: %v", err)
	}

	if config.TLS.ClientCAFile != "clients.pem" {
		test.Errorf("expected client_ca_file to be read, got %q", config.TLS.ClientCAFile)
	}
}

func TestTLSEnabled(test *testing.T) {
	path := writeConfig(test, "[tls]\ncert_file = \"cert.pem\"\nkey_file = \"key.pem\"")

	config, err := Load(path)
	if err != nil {
		test.Fatalf("load: %v", err)
	}

	if !config.TLS.Enabled() {
		test.Error("expected TLS to be enabled when both files are set")
	}

	if Default().TLS.Enabled() {
		test.Error("expected TLS to be disabled by default")
	}
}

func TestServerAddr(t *testing.T) {
	tests := []struct {
		host string
		want string
	}{
		{host: "0.0.0.0", want: "0.0.0.0:8080"},
		{host: "", want: ":8080"},
		{host: "::1", want: "[::1]:8080"},
	}

	for _, tt := range tests {
		server := ServerConfig{Host: tt.host, Port: 8080}

		if got := server.Addr(); got != tt.want {
			t.Errorf("host %q: expected %q, got %q", tt.host, tt.want, got)
		}
	}
}

func TestRateLimitsAcceptWholeAndFractionalNumbers(t *testing.T) {
	path := writeConfig(t, "[rate_limit]\nregistrations_per_second = 5\nauth_failures_per_second = 0.25\n")

	config, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if config.RateLimit.RegistrationsPerSecond != 5 || config.RateLimit.AuthFailuresPerSecond != 0.25 {
		t.Errorf("expected rates 5 and 0.25, got %+v", config.RateLimit)
	}
}

func TestZeroRateWithZeroBurstIsOff(t *testing.T) {
	path := writeConfig(t, "[rate_limit]\nregistrations_per_second = 0\nregistration_burst = 0\n")

	if _, err := Load(path); err != nil {
		t.Errorf("expected a limit that is off not to need a burst, got %v", err)
	}
}

func TestTrustedProxyRanges(t *testing.T) {
	server := Default().Server
	server.TrustedProxies = []string{"10.0.0.0/8", " 192.0.2.7 ", "2001:db8::/32", "fd00::1", "10.1.2.3/8"}

	ranges, err := server.TrustedProxyRanges()
	if err != nil {
		t.Fatal(err)
	}

	got := fmt.Sprint(ranges)
	if want := "[10.0.0.0/8 192.0.2.7/32 2001:db8::/32 fd00::1/128 10.0.0.0/8]"; got != want {
		t.Errorf("expected %s, got %s", want, got)
	}
}

func TestInvalidTrustedProxiesAreRefused(t *testing.T) {
	settings := Default()
	settings.Server.TrustedProxies = []string{"10.0.0.0/8", "proxy.internal"}

	err := settings.Validate()
	if err == nil || !strings.Contains(err.Error(), "server.trusted_proxies") {
		t.Errorf("expected a trusted_proxies error, got %v", err)
	}
}

func TestPostgresNeedsAURL(t *testing.T) {
	settings := Default()
	settings.Storage.Backend = StoragePostgres

	if err := settings.Validate(); err == nil || !strings.Contains(err.Error(), "storage.postgres.url is required") {
		t.Errorf("expected the missing URL to be reported, got %v", err)
	}

	settings.Storage.Postgres.URL = "postgres://beacon@db/beacon"
	if err := settings.Validate(); err != nil {
		t.Errorf("expected a URL to be enough, got %v", err)
	}
}

func TestCacheTTLIsAtMostAThirdOfTheServiceTTL(t *testing.T) {
	settings := Default()

	for _, tt := range []struct {
		ttl time.Duration
		ok  bool
	}{
		{ttl: 0, ok: true},
		{ttl: 10 * time.Second, ok: true},
		{ttl: 11 * time.Second, ok: false},
		{ttl: -time.Second, ok: false},
	} {
		settings.Registry.CacheTTL = tt.ttl

		if err := settings.Validate(); (err == nil) != tt.ok {
			t.Errorf("cache_ttl %s with a 30s service TTL: expected ok=%v, got %v", tt.ttl, tt.ok, err)
		}
	}
}

func TestHeartbeatFlushIntervalIsAtMostAThirdOfTheServiceTTL(t *testing.T) {
	settings := Default()
	settings.Storage = StorageConfig{Backend: StoragePostgres, Postgres: PostgresConfig{URL: "postgres://beacon@db/beacon"}}

	for _, tt := range []struct {
		interval time.Duration
		ok       bool
	}{
		{interval: 0, ok: true},
		{interval: 10 * time.Second, ok: true},
		{interval: 11 * time.Second, ok: false},
		{interval: -time.Second, ok: false},
	} {
		settings.Storage.Postgres.HeartbeatFlushInterval = tt.interval

		if err := settings.Validate(); (err == nil) != tt.ok {
			t.Errorf("flush interval %s with a 30s service TTL: expected ok=%v, got %v", tt.interval, tt.ok, err)
		}
	}
}

func TestHeartbeatFlushIntervalOnlyMattersForPostgres(t *testing.T) {
	settings := Default()
	settings.Registry.ServiceTTL = time.Second
	settings.Registry.CleanupInterval = time.Second

	if err := settings.Validate(); err != nil {
		t.Errorf("expected a short TTL to be fine with the memory backend, got %v", err)
	}
}

func TestCacheAndFlushDelaysTogetherFitTheTTL(t *testing.T) {
	settings := Default()
	settings.Storage = StorageConfig{Backend: StoragePostgres, Postgres: PostgresConfig{URL: "postgres://beacon@db/beacon", HeartbeatFlushInterval: 5 * time.Second}}

	settings.Registry.CacheTTL = 5 * time.Second
	if err := settings.Validate(); err != nil {
		t.Errorf("expected 5s + 5s within a 30s TTL to be fine, got %v", err)
	}

	settings.Registry.CacheTTL = 6 * time.Second
	if err := settings.Validate(); err == nil || !strings.Contains(err.Error(), "together must be at most") {
		t.Errorf("expected 6s + 5s to be refused, got %v", err)
	}
}

func TestAdvertisedAddr(t *testing.T) {
	tests := map[string]struct {
		advertise string
		want      string
	}{
		"listen address when unset": {want: "0.0.0.0:8080"},
		"host name":                 {advertise: "beacon-0.beacon:8080", want: "beacon-0.beacon:8080"},
		"IPv6":                      {advertise: "[2001:db8::5]:9090", want: "[2001:db8::5]:9090"},
	}

	for name, tt := range tests {
		settings := Default()
		settings.Server.Host = "0.0.0.0"
		settings.Server.AdvertiseAddress = tt.advertise

		if err := settings.Validate(); err != nil {
			t.Errorf("%s: expected valid settings, got %v", name, err)
		}

		if got := settings.Server.AdvertisedAddr(); got != tt.want {
			t.Errorf("%s: expected %q, got %q", name, tt.want, got)
		}
	}
}
