package bootstrap

import (
	"crypto/tls"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nm1996/beacon/internal/config"
	"github.com/nm1996/beacon/internal/discovery"
	"github.com/nm1996/beacon/internal/registry/postgres/postgrestest"
	"github.com/nm1996/beacon/internal/tlstest"
)

// discard is a logger that drops everything.
var discard = slog.New(slog.DiscardHandler)

// mustNew builds the components and fails the test if that is rejected.
func mustNew(t *testing.T, settings config.Config, version string) *Components {
	t.Helper()

	components, err := New(settings, discard, version)
	if err != nil {
		t.Fatalf("new components: %v", err)
	}

	return components
}

func TestNewUsesConfiguredAddress(t *testing.T) {
	settings := config.Default()
	settings.Server.Host = "127.0.0.1"
	settings.Server.Port = 9090

	components := mustNew(t, settings, "v0.0.0-test")

	if components.Server.Addr != "127.0.0.1:9090" {
		t.Fatalf("expected server address %q, got %q", "127.0.0.1:9090", components.Server.Addr)
	}
}

func TestNewAppliesServerTimeouts(t *testing.T) {
	settings := config.Default()
	settings.Server.ReadTimeout = time.Second
	settings.Server.WriteTimeout = 2 * time.Second
	settings.Server.IdleTimeout = 3 * time.Second

	server := mustNew(t, settings, "v0.0.0-test").Server

	if server.ReadHeaderTimeout != time.Second || server.ReadTimeout != time.Second {
		t.Errorf("expected read timeouts of 1s, got header %v, read %v", server.ReadHeaderTimeout, server.ReadTimeout)
	}

	if server.WriteTimeout != 2*time.Second {
		t.Errorf("expected write timeout 2s, got %v", server.WriteTimeout)
	}

	if server.IdleTimeout != 3*time.Second {
		t.Errorf("expected idle timeout 3s, got %v", server.IdleTimeout)
	}
}

func TestNewAppliesRequestBodyLimit(t *testing.T) {
	settings := config.Default()
	settings.Server.MaxRequestBodyBytes = 40

	handler := mustNew(t, settings, "v0.0.0-test").Server.Handler

	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "within limit", body: `{"name":"a","address":"b","port":1}`, wantStatus: http.StatusCreated},
		{name: "over limit", body: `{"name":"orders","address":"10.0.0.1","port":8081}`, wantStatus: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/services", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("expected status %d, got %d", tt.wantStatus, rec.Code)
			}
		})
	}
}

func TestNewConnectsServerToDiscovery(t *testing.T) {
	components := mustNew(t, config.Default(), "v0.0.0-test")

	_, _, err := components.Discovery.Register(t.Context(), discovery.Registration{
		Name:    "orders",
		Address: "10.0.0.1",
		Port:    8081,
	}, discovery.Caller{AnyInstance: true})
	if err != nil {
		t.Fatalf("register service: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/services?name=orders", nil)
	rec := httptest.NewRecorder()

	components.Server.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rec.Code)
	}

	var services []map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&services); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(services) != 1 {
		t.Fatalf("expected 1 service from the wired registry, got %d", len(services))
	}
}

func TestNewReportsConfiguredTTLToClients(t *testing.T) {
	settings := config.Default()
	settings.Registry.ServiceTTL = 45 * time.Second

	handler := mustNew(t, settings, "v0.0.0-test").Server.Handler

	req := httptest.NewRequest(http.MethodPost, "/api/v1/services", strings.NewReader(`{"name":"orders","address":"10.0.0.1","port":8081}`))
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	var response struct {
		TTLSeconds int64 `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if response.TTLSeconds != 45 {
		t.Errorf("expected ttl_seconds 45, got %d", response.TTLSeconds)
	}
}

func TestNewAppliesRegistrationLengthLimits(t *testing.T) {
	settings := config.Default()
	settings.Registry.MaxNameLength = 6
	settings.Registry.MaxAddressLength = 9

	handler := mustNew(t, settings, "v0.0.0-test").Server.Handler

	for _, tt := range []struct {
		body string
		want int
	}{
		{body: `{"name":"orders","address":"localhost","port":8081}`, want: http.StatusCreated},
		{body: `{"name":"orders1","address":"localhost","port":8081}`, want: http.StatusBadRequest},
		{body: `{"name":"orders","address":"localhost1","port":8081}`, want: http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/services", strings.NewReader(tt.body)))

		if rec.Code != tt.want {
			t.Errorf("%s: expected status %d, got %d: %s", tt.body, tt.want, rec.Code, rec.Body)
		}
	}
}

func TestNewReportsVersionOnHealth(t *testing.T) {
	handler := mustNew(t, config.Default(), "v1.2.3").Server.Handler

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	var response struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if response.Version != "v1.2.3" {
		t.Errorf("expected version %q, got %q", "v1.2.3", response.Version)
	}
}

func TestNewRejectsInvalidDiscoverySettings(t *testing.T) {
	settings := config.Default()
	settings.Registry.ServiceTTL = 0

	if _, err := New(settings, discard, "v0.0.0-test"); err == nil {
		t.Error("expected an error for a zero TTL")
	}
}

func TestNewRejectsUnknownStorageBackend(t *testing.T) {
	// Config validation normally stops this; bootstrap must still refuse
	// rather than fall back to some default.
	settings := config.Default()
	settings.Storage.Backend = "redis"

	_, err := New(settings, discard, "v0.0.0-test")

	if err == nil || !strings.Contains(err.Error(), `unknown storage backend "redis"`) {
		t.Errorf("expected an unknown backend error, got %v", err)
	}
}

// get sends a GET for path to handler and returns the response.
func get(handler http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

	return rec
}

func TestNewServesMetricsWhenEnabled(t *testing.T) {
	handler := mustNew(t, config.Default(), "v1.2.3").Server.Handler

	if rec := get(handler, "/api/v1/services"); rec.Code != http.StatusOK {
		t.Fatalf("expected the API to keep working, got %d", rec.Code)
	}

	get(handler, "/metrics")

	rec := get(handler, "/metrics")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /metrics to answer 200, got %d", rec.Code)
	}

	body := rec.Body.String()

	for _, want := range []string{
		`beacon_http_requests_total{code="200",method="GET",route="GET /api/v1/services"} 1`,
		`beacon_registry_operations_total{operation="list",result="ok"} 1`,
		`beacon_build_info{goversion=`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected /metrics to contain %q", want)
		}
	}

	if strings.Contains(body, `route="GET /metrics"`) || strings.Contains(body, `route="/"`) {
		t.Error("expected scrapes and the outer mux to stay out of the HTTP metrics")
	}
}

func TestNewOmitsMetricsWhenDisabled(t *testing.T) {
	settings := config.Default()
	settings.Metrics.Enabled = false

	rec := get(mustNew(t, settings, "v1.2.3").Server.Handler, "/metrics")

	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
		t.Errorf("expected the API's JSON 404 for /metrics, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestNewServesPlainHTTPWithoutTLSSettings(test *testing.T) {
	if tlsConfig := mustNew(test, config.Default(), "v0.0.0-test").Server.TLSConfig; tlsConfig != nil {
		test.Errorf("expected no TLS config by default, got %+v", tlsConfig)
	}
}

func TestNewLoadsTLSCertificate(test *testing.T) {
	certificate := tlstest.WriteCertificate(test)

	settings := config.Default()
	settings.TLS = config.TLSConfig{CertFile: certificate.CertFile, KeyFile: certificate.KeyFile}

	server := mustNew(test, settings, "v0.0.0-test").Server
	tlsConfig := handshakeConfig(test, server)

	if len(tlsConfig.Certificates) != 1 {
		test.Fatalf("expected one loaded certificate, got %d", len(tlsConfig.Certificates))
	}

	for name, minimum := range map[string]uint16{"server": server.TLSConfig.MinVersion, "handshake": tlsConfig.MinVersion} {
		if minimum != tls.VersionTLS12 {
			test.Errorf("expected TLS 1.2 as the %s minimum version, got %#x", name, minimum)
		}
	}

	if !slices.Equal(tlsConfig.NextProtos, []string{"h2", "http/1.1"}) {
		test.Errorf("expected the handshake to offer HTTP/2 and HTTP/1.1, got %v", tlsConfig.NextProtos)
	}
}

// handshakeConfig returns the TLS configuration server uses for a new
// handshake, failing the test if server does not serve TLS.
func handshakeConfig(test *testing.T, server *http.Server) *tls.Config {
	test.Helper()

	if server.TLSConfig == nil || server.TLSConfig.GetConfigForClient == nil {
		test.Fatalf("expected a TLS config that picks its certificate per handshake, got %+v", server.TLSConfig)
	}

	tlsConfig, err := server.TLSConfig.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil || tlsConfig == nil {
		test.Fatalf("expected a handshake config, got %v, %v", tlsConfig, err)
	}

	return tlsConfig
}

func TestNewRejectsUnusableTLSFiles(test *testing.T) {
	first := tlstest.WriteCertificate(test)
	second := tlstest.WriteCertificate(test)
	missing := filepath.Join(test.TempDir(), "missing.pem")

	cases := []struct {
		name     string
		settings config.TLSConfig
	}{
		{name: "missing certificate", settings: config.TLSConfig{CertFile: missing, KeyFile: first.KeyFile}},
		{name: "missing key", settings: config.TLSConfig{CertFile: first.CertFile, KeyFile: missing}},
		{name: "key from another certificate", settings: config.TLSConfig{CertFile: first.CertFile, KeyFile: second.KeyFile}},
		{name: "key file holds a certificate", settings: config.TLSConfig{CertFile: first.CertFile, KeyFile: first.CertFile}},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			settings := config.Default()
			settings.TLS = testCase.settings

			_, err := New(settings, discard, "v0.0.0-test")

			if err == nil || !strings.Contains(err.Error(), "load TLS certificate") {
				test.Errorf("expected a TLS load error, got %v", err)
			}
		})
	}
}

func TestNewWithPostgresKeepsInstancesAcrossServers(t *testing.T) {
	url := postgrestest.URL(t)

	settings := config.Default()
	settings.Storage.Backend = config.StoragePostgres
	settings.Storage.Postgres.URL = url

	first, err := New(settings, slog.New(slog.DiscardHandler), "test")
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	registration := discovery.Registration{ID: "bootstrap-postgres-test", Name: "orders", Address: "10.0.0.1", Port: 8081}

	if _, _, err := first.Discovery.Register(t.Context(), registration, discovery.Caller{AnyInstance: true}); err != nil {
		t.Fatalf("register: %v", err)
	}

	first.Close()

	// A second server, as after a restart or on another node, sees it.
	second, err := New(settings, slog.New(slog.DiscardHandler), "test")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer second.Close()

	if _, created, err := second.Discovery.Register(t.Context(), registration, discovery.Caller{AnyInstance: true}); err != nil || created {
		t.Errorf("expected the instance to survive, got created=%v, %v", created, err)
	}

	if err := second.Discovery.Unregister(t.Context(), registration.ID, discovery.Caller{AnyInstance: true}); err != nil {
		t.Errorf("clean up: %v", err)
	}
}

func TestTwoNodesOverPostgresShareTheRateLimits(t *testing.T) {
	url := postgrestest.URL(t)

	settings := config.Default()
	settings.Storage.Backend = config.StoragePostgres
	settings.Storage.Postgres.URL = url
	settings.RateLimit.RegistrationsPerSecond = 0.001
	settings.RateLimit.RegistrationBurst = 4

	nodes := make([]*Components, 0, 2)

	for _, id := range []string{"node-a", "node-b"} {
		settings.Server.NodeID = id

		components, err := New(settings, slog.New(slog.DiscardHandler), "test")
		if err != nil {
			t.Fatalf("new %s: %v", id, err)
		}
		defer components.Close()

		if err := components.Membership.Join(t.Context()); err != nil {
			t.Fatalf("join %s: %v", id, err)
		}

		nodes = append(nodes, components)
	}

	listed, err := nodes[1].Membership.Nodes(t.Context())
	if err != nil || len(listed) != 2 {
		t.Fatalf("expected both nodes listed, got %+v, %v", listed, err)
	}

	// The second node joined last, so it already divides by two: half of
	// the burst of 4 per client network.
	handler := nodes[1].Server.Handler
	codes := make([]int, 0, 3)

	for port := range 3 {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/services",
			strings.NewReader(`{"name":"orders","address":"10.0.0.1","port":`+strconv.Itoa(8081+port)+`}`))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		codes = append(codes, recorder.Code)
	}

	if codes[0] != http.StatusCreated || codes[1] != http.StatusCreated || codes[2] != http.StatusTooManyRequests {
		t.Errorf("expected two registrations and then 429 at half the burst, got %v", codes)
	}
}

func TestASingleNodeKeepsTheWholeLimit(t *testing.T) {
	settings := config.Default()
	settings.RateLimit.RegistrationsPerSecond = 0.001
	settings.RateLimit.RegistrationBurst = 4

	components, err := New(settings, slog.New(slog.DiscardHandler), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer components.Close()

	if err := components.Membership.Join(t.Context()); err != nil {
		t.Fatal(err)
	}

	for port := range 4 {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/services",
			strings.NewReader(`{"name":"orders","address":"10.0.0.1","port":`+strconv.Itoa(8081+port)+`}`))
		recorder := httptest.NewRecorder()
		components.Server.Handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusCreated {
			t.Fatalf("registration %d: expected the whole burst on one node, got %d", port+1, recorder.Code)
		}
	}
}

func TestHeartbeatsAreBatchedOnlyWithPostgres(t *testing.T) {
	if components := mustNew(t, config.Default(), "test"); components.Heartbeats != nil {
		t.Error("expected no batching with the memory backend")
	}

	settings := config.Default()
	settings.Storage.Backend = config.StoragePostgres
	settings.Storage.Postgres.URL = postgrestest.URL(t)

	batched, err := New(settings, slog.New(slog.DiscardHandler), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer batched.Close()

	if batched.Heartbeats == nil {
		t.Error("expected heartbeats batched with PostgreSQL by default")
	}

	settings.Storage.Postgres.HeartbeatFlushInterval = 0

	direct, err := New(settings, slog.New(slog.DiscardHandler), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()

	if direct.Heartbeats != nil {
		t.Error("expected a zero interval to write each heartbeat at once")
	}
}

func TestNodesShowTheAdvertisedAddress(t *testing.T) {
	for name, tt := range map[string]struct {
		advertise string
		want      string
	}{
		"advertised":     {advertise: "beacon-0.beacon:8080", want: "beacon-0.beacon:8080"},
		"listen address": {want: "0.0.0.0:8080"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := config.Default()
			settings.Server.Host = "0.0.0.0"
			settings.Server.AdvertiseAddress = tt.advertise

			components := mustNew(t, settings, "test")
			defer components.Close()

			if err := components.Membership.Join(t.Context()); err != nil {
				t.Fatalf("join: %v", err)
			}

			recorder := httptest.NewRecorder()
			components.Server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))

			var nodes []struct {
				Address string `json:"address"`
			}
			if err := json.NewDecoder(recorder.Body).Decode(&nodes); err != nil {
				t.Fatalf("decode %d: %v", recorder.Code, err)
			}

			if len(nodes) != 1 || nodes[0].Address != tt.want {
				t.Errorf("expected one node at %q, got %+v", tt.want, nodes)
			}
		})
	}
}
