package grpcapi

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	beaconv1 "github.com/nm1996/beacon/api/beacon/v1"
	"github.com/nm1996/beacon/internal/discovery"
	"github.com/nm1996/beacon/internal/registry/memory"
	"github.com/nm1996/beacon/internal/watch"
)

// dialWatching starts a server with Watch over an in-memory connection, as
// bootstrap builds it: writes through the server wake the feeds. It
// returns a client and the hub.
func dialWatching(t *testing.T, config Config) (beaconv1.RegistryServiceClient, *watch.Hub) {
	t.Helper()

	var hub *watch.Hub

	registry := watch.Notifying(memory.New(), func() { hub.Wake() })

	service, err := discovery.New(registry, discovery.Config{TTL: 30 * time.Second, CleanupInterval: time.Second, MaxInstances: 1000}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	hub = watch.New(func(ctx context.Context, name string) ([]discovery.Instance, error) {
		return service.List(ctx, discovery.ListQuery{Name: name})
	}, watch.Config{Interval: time.Hour, StaleAfter: time.Hour}, slog.New(slog.DiscardHandler))

	config.Watches = hub

	listener := bufconn.Listen(1 << 20)
	server := NewServer(service, slog.New(slog.DiscardHandler), config)

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(server.Stop)
	t.Cleanup(hub.Close)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return beaconv1.NewRegistryServiceClient(conn), hub
}

// receive reads the next message of stream within 5 seconds.
func receive(t *testing.T, stream grpc.ServerStreamingClient[beaconv1.WatchResponse]) *beaconv1.WatchResponse {
	t.Helper()

	type result struct {
		response *beaconv1.WatchResponse
		err      error
	}

	received := make(chan result, 1)

	go func() {
		response, err := stream.Recv()
		received <- result{response, err}
	}()

	select {
	case got := <-received:
		if got.err != nil {
			t.Fatalf("receive: %v", got.err)
		}

		return got.response
	case <-time.After(5 * time.Second):
		t.Fatal("no message within 5s")
	}

	return nil
}

func addedIDs(response *beaconv1.WatchResponse) []string {
	ids := make([]string, 0, len(response.GetAdded()))
	for _, instance := range response.GetAdded() {
		ids = append(ids, instance.GetId())
	}

	return ids
}

func TestWatchSendsASnapshotAndThenChanges(t *testing.T) {
	client, _ := dialWatching(t, Config{})
	ctx := t.Context()

	if _, err := client.Register(ctx, &beaconv1.RegisterRequest{Id: "orders-1", Name: "orders", Address: "10.0.0.1", Port: 8081}); err != nil {
		t.Fatalf("register: %v", err)
	}

	stream, err := client.Watch(ctx, &beaconv1.WatchRequest{Name: "orders"})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}

	first := receive(t, stream)
	if !first.GetSnapshot() || !slices.Equal(addedIDs(first), []string{"orders-1"}) {
		t.Fatalf("expected a snapshot with orders-1, got %v", first)
	}

	// Another name is not this watch's business; the registration of
	// orders-2 is, and arrives without waiting for the hour-long interval.
	if _, err := client.Register(ctx, &beaconv1.RegisterRequest{Id: "payments-1", Name: "payments", Address: "10.0.0.2", Port: 8082}); err != nil {
		t.Fatalf("register: %v", err)
	}

	if _, err := client.Register(ctx, &beaconv1.RegisterRequest{Id: "orders-2", Name: "orders", Address: "10.0.0.3", Port: 8081}); err != nil {
		t.Fatalf("register: %v", err)
	}

	added := receive(t, stream)
	if added.GetSnapshot() || !slices.Equal(addedIDs(added), []string{"orders-2"}) {
		t.Fatalf("expected orders-2 added, got %v", added)
	}

	if _, err := client.Unregister(ctx, &beaconv1.UnregisterRequest{Id: "orders-1"}); err != nil {
		t.Fatalf("unregister: %v", err)
	}

	removed := receive(t, stream)
	if !slices.Equal(removed.GetRemoved(), []string{"orders-1"}) || len(removed.GetAdded()) != 0 {
		t.Fatalf("expected orders-1 removed, got %v", removed)
	}
}

func TestWatchNeedsDiscover(t *testing.T) {
	client, _ := dialWatching(t, Config{Authenticator: testTokens})

	for name, tt := range map[string]struct {
		ctx  context.Context
		code codes.Code
	}{
		"no token": {ctx: t.Context(), code: codes.Unauthenticated},
		"reader":   {ctx: as(t.Context(), "reader-token"), code: codes.OK},
	} {
		ctx, cancel := context.WithCancel(tt.ctx)

		stream, err := client.Watch(ctx, &beaconv1.WatchRequest{})
		if err == nil {
			_, err = stream.Recv()
		}

		if code, _ := reasonOf(err); code != tt.code {
			t.Errorf("%s: expected %v, got %v", name, tt.code, err)
		}

		cancel()
	}
}

func TestWatchEndsWithUnavailableOnShutdown(t *testing.T) {
	client, hub := dialWatching(t, Config{})

	stream, err := client.Watch(t.Context(), &beaconv1.WatchRequest{})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}

	receive(t, stream)
	hub.Close()

	_, err = stream.Recv()
	if code, reason := reasonOf(err); code != codes.Unavailable || reason != "shutting_down" {
		t.Errorf("expected UNAVAILABLE shutting_down, got %v %q", code, reason)
	}
}

func TestWatchWithoutAHubIsUnimplemented(t *testing.T) {
	client := beaconv1.NewRegistryServiceClient(dial(t, Config{}))

	stream, err := client.Watch(t.Context(), &beaconv1.WatchRequest{})
	if err == nil {
		_, err = stream.Recv()
	}

	if code, _ := reasonOf(err); code != codes.Unimplemented {
		t.Errorf("expected UNIMPLEMENTED, got %v", err)
	}
}
