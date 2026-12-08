package client_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nm1996/beacon/client"
)

// closedURL returns the URL of a server that has stopped, so connecting to
// it fails.
func closedURL(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	return server.URL
}

// countingServer answers every request with status and body, counting them.
func countingServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var count atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, body)
	}))
	t.Cleanup(server.Close)

	return server, &count
}

func TestFailoverToTheNextNodeWhenOneCannotBeReached(t *testing.T) {
	healthy, served := countingServer(t, http.StatusOK, `{"status":"ok","version":"v1"}`)

	beacon := mustNew(t, closedURL(t), client.WithFailoverURLs(healthy.URL))

	for range 3 {
		health, err := beacon.Health(t.Context())
		if err != nil {
			t.Fatalf("health: %v", err)
		}

		if health.Version != "v1" {
			t.Errorf("expected the healthy node's answer, got %+v", health)
		}
	}

	if got := served.Load(); got != 3 {
		t.Errorf("expected every request to reach the healthy node, got %d", got)
	}
}

func TestFailoverOnUnavailableAndStaysWithTheNodeThatAnswered(t *testing.T) {
	down, downCount := countingServer(t, http.StatusServiceUnavailable, `{"error":{"code":"storage_unavailable","message":"down"}}`)
	healthy, healthyCount := countingServer(t, http.StatusOK, `{"status":"ok","version":"v1"}`)

	beacon := mustNew(t, down.URL, client.WithFailoverURLs(healthy.URL))

	for range 3 {
		if _, err := beacon.Health(t.Context()); err != nil {
			t.Fatalf("health: %v", err)
		}
	}

	if downCount.Load() != 1 || healthyCount.Load() != 3 {
		t.Errorf("expected one request to the unavailable node and then only the healthy one, got %d and %d",
			downCount.Load(), healthyCount.Load())
	}
}

func TestDefiniteAnswersAreNotSentToAnotherNode(t *testing.T) {
	missing, missingCount := countingServer(t, http.StatusNotFound, `{"error":{"code":"service_not_found","message":"gone"}}`)
	other, otherCount := countingServer(t, http.StatusNoContent, "")

	beacon := mustNew(t, missing.URL, client.WithFailoverURLs(other.URL))

	if err := beacon.Heartbeat(t.Context(), "orders-1"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("expected ErrNotFound from the first node, got %v", err)
	}

	if missingCount.Load() != 1 || otherCount.Load() != 0 {
		t.Errorf("expected only the first node asked, got %d and %d", missingCount.Load(), otherCount.Load())
	}
}

func TestEveryNodeDownReturnsTheLastError(t *testing.T) {
	down, downCount := countingServer(t, http.StatusBadGateway, "<html>bad gateway</html>")

	beacon := mustNew(t, closedURL(t), client.WithFailoverURLs(closedURL(t), down.URL))

	_, err := beacon.Health(t.Context())

	var apiError *client.Error
	if !errors.As(err, &apiError) || apiError.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected the last node's 502, got %v", err)
	}

	if downCount.Load() != 1 {
		t.Errorf("expected each node tried once, got %d requests to the last", downCount.Load())
	}
}

func TestRegisterSendsTheSameBodyAndKeyToEveryNode(t *testing.T) {
	type seen struct{ body, key string }

	requests := make(chan seen, 2)

	record := func(status int) http.HandlerFunc {
		return func(writer http.ResponseWriter, request *http.Request) {
			body, _ := io.ReadAll(request.Body)
			requests <- seen{body: string(body), key: request.Header.Get("Idempotency-Key")}

			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(status)
			_, _ = io.WriteString(writer, `{"id":"orders-1","ttl_seconds":30}`)
		}
	}

	first := httptest.NewServer(record(http.StatusServiceUnavailable))
	t.Cleanup(first.Close)

	second := httptest.NewServer(record(http.StatusCreated))
	t.Cleanup(second.Close)

	beacon := mustNew(t, first.URL, client.WithFailoverURLs(second.URL))

	registered, err := beacon.Register(t.Context(), orders)
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	if registered.ID != "orders-1" {
		t.Errorf("expected the second node's instance, got %+v", registered)
	}

	one, two := <-requests, <-requests
	if one != two || one.key == "" || !strings.Contains(one.body, `"name":"orders"`) {
		t.Errorf("expected the same body and Idempotency-Key on both nodes, got %+v and %+v", one, two)
	}
}

func TestNewValidatesFailoverURLs(t *testing.T) {
	healthy, _ := countingServer(t, http.StatusOK, "{}")

	for _, bad := range []string{"", "beacon:8080", "ftp://beacon"} {
		if _, err := client.New(healthy.URL, client.WithFailoverURLs(bad)); err == nil {
			t.Errorf("expected failover URL %q to be rejected", bad)
		}
	}
}
