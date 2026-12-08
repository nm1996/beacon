package watch_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nm1996/beacon/internal/discovery"
	"github.com/nm1996/beacon/internal/registry/memory"
	"github.com/nm1996/beacon/internal/watch"
)

// fakeRegistry serves lists from a map the test changes.
type fakeRegistry struct {
	mu        sync.Mutex
	instances map[string]discovery.Instance
	err       error
	lists     int
}

func newFake(instances ...discovery.Instance) *fakeRegistry {
	fake := &fakeRegistry{instances: map[string]discovery.Instance{}}
	for _, instance := range instances {
		fake.instances[instance.ID] = instance
	}

	return fake
}

func (fake *fakeRegistry) list(_ context.Context, name string) ([]discovery.Instance, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.lists++

	if fake.err != nil {
		return nil, fake.err
	}

	var result []discovery.Instance

	for _, instance := range fake.instances {
		if name == "" || instance.Name == name {
			result = append(result, instance)
		}
	}

	slices.SortFunc(result, func(left, right discovery.Instance) int {
		switch {
		case left.ID < right.ID:
			return -1
		case left.ID > right.ID:
			return 1
		default:
			return 0
		}
	})

	return result, nil
}

func (fake *fakeRegistry) set(instance discovery.Instance) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.instances[instance.ID] = instance
}

func (fake *fakeRegistry) remove(id string) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	delete(fake.instances, id)
}

func (fake *fakeRegistry) fail(err error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.err = err
}

func instance(id, name string, port int) discovery.Instance {
	return discovery.Instance{ID: id, Name: name, Address: "10.0.0.1", Port: port}
}

func newHub(t *testing.T, fake *fakeRegistry, interval, staleAfter time.Duration) *watch.Hub {
	t.Helper()

	hub := watch.New(fake.list, watch.Config{Interval: interval, StaleAfter: staleAfter}, slog.New(slog.DiscardHandler))
	t.Cleanup(hub.Close)

	return hub
}

// next waits for the subscription's next event.
func next(t *testing.T, subscription *watch.Subscription) watch.Event {
	t.Helper()

	select {
	case event := <-subscription.Events():
		return event
	case <-subscription.Done():
		t.Fatalf("subscription ended: %v", subscription.Err())
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5s")
	}

	return watch.Event{}
}

func ids(instances []discovery.Instance) []string {
	result := make([]string, 0, len(instances))
	for _, instance := range instances {
		result = append(result, instance.ID)
	}

	return result
}

func TestSnapshotThenChanges(t *testing.T) {
	fake := newFake(instance("b", "orders", 2), instance("a", "orders", 1), instance("p", "payments", 1))
	hub := newHub(t, fake, time.Hour, time.Hour)

	subscription, err := hub.Subscribe("orders")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	first := next(t, subscription)
	if !first.Snapshot || !slices.Equal(ids(first.Added), []string{"a", "b"}) || len(first.Removed) != 0 {
		t.Fatalf("expected a snapshot of a and b, got %+v", first)
	}

	fake.set(instance("c", "orders", 3))
	fake.remove("a")
	fake.set(instance("p2", "payments", 2))
	hub.Wake()

	change := next(t, subscription)
	if change.Snapshot || !slices.Equal(ids(change.Added), []string{"c"}) || !slices.Equal(change.Removed, []string{"a"}) {
		t.Fatalf("expected c added and a removed, got %+v", change)
	}
}

func TestHeartbeatsAreNotChangesButNewAddressesAre(t *testing.T) {
	fake := newFake(instance("a", "orders", 1))
	hub := newHub(t, fake, 20*time.Millisecond, time.Hour)

	subscription, err := hub.Subscribe("")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	next(t, subscription)

	beat := instance("a", "orders", 1)
	beat.LastHeartbeat = time.Now()
	fake.set(beat)

	moved := instance("a", "orders", 9)
	time.Sleep(100 * time.Millisecond)

	select {
	case event := <-subscription.Events():
		t.Fatalf("expected no event for a heartbeat, got %+v", event)
	default:
	}

	fake.set(moved)

	change := next(t, subscription)
	if !slices.Equal(change.Removed, []string{"a"}) || len(change.Added) != 1 || change.Added[0].Port != 9 {
		t.Fatalf("expected a removed and added again on its new port, got %+v", change)
	}
}

func TestSubscribersShareOneFeed(t *testing.T) {
	fake := newFake(instance("a", "orders", 1))
	hub := newHub(t, fake, time.Hour, time.Hour)

	first, err := hub.Subscribe("orders")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	next(t, first)

	second, err := hub.Subscribe("orders")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if event := next(t, second); !event.Snapshot || len(event.Added) != 1 {
		t.Fatalf("expected the second subscriber to get the snapshot at once, got %+v", event)
	}

	if hub.Watching() != 1 {
		t.Errorf("expected one feed for one name, got %d", hub.Watching())
	}

	fake.mu.Lock()
	lists := fake.lists
	fake.mu.Unlock()

	if lists != 1 {
		t.Errorf("expected one list for both subscribers, got %d", lists)
	}

	first.Close()
	second.Close()

	if hub.Watching() != 0 {
		t.Errorf("expected the feed to stop with its last subscriber, got %d", hub.Watching())
	}
}

func TestSlowSubscribersAreEnded(t *testing.T) {
	fake := newFake()
	hub := newHub(t, fake, time.Hour, time.Hour)

	subscription, err := hub.Subscribe("orders")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// The snapshot and then one change per poll, never read, until the
	// buffer overflows.
	deadline := time.After(10 * time.Second)

	for port := 1; ; port++ {
		fake.set(instance("i", "orders", port))
		hub.Wake()

		select {
		case <-subscription.Done():
		case <-deadline:
			t.Fatal("expected the subscription to end")
		case <-time.After(2 * time.Millisecond):
			continue
		}

		break
	}

	if !errors.Is(subscription.Err(), watch.ErrTooSlow) {
		t.Errorf("expected ErrTooSlow, got %v", subscription.Err())
	}
}

func TestFailuresEndSubscriptionsOnlyOnceStale(t *testing.T) {
	fake := newFake(instance("a", "orders", 1))
	hub := newHub(t, fake, 10*time.Millisecond, 200*time.Millisecond)

	subscription, err := hub.Subscribe("orders")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	next(t, subscription)

	fake.fail(errors.New("connection refused"))

	select {
	case <-subscription.Done():
		t.Fatalf("expected a short failure to keep the subscription, got %v", subscription.Err())
	case <-time.After(80 * time.Millisecond):
	}

	select {
	case <-subscription.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("expected the subscription to end once stale")
	}

	if !errors.Is(subscription.Err(), watch.ErrUnavailable) {
		t.Errorf("expected ErrUnavailable, got %v", subscription.Err())
	}
}

func TestCloseEndsEverySubscriptionAndRefusesNewOnes(t *testing.T) {
	fake := newFake()
	hub := watch.New(fake.list, watch.Config{Interval: time.Hour, StaleAfter: time.Hour}, slog.New(slog.DiscardHandler))

	subscription, err := hub.Subscribe("orders")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	hub.Close()

	select {
	case <-subscription.Done():
	case <-time.After(time.Second):
		t.Fatal("expected Close to end the subscription")
	}

	if !errors.Is(subscription.Err(), watch.ErrClosed) {
		t.Errorf("expected ErrClosed, got %v", subscription.Err())
	}

	if _, err := hub.Subscribe("orders"); !errors.Is(err, watch.ErrClosed) {
		t.Errorf("expected new subscriptions refused, got %v", err)
	}

	subscription.Close()
}

func TestNilHubDoesNothing(t *testing.T) {
	var hub *watch.Hub

	hub.Wake()
	hub.Close()

	if _, err := hub.Subscribe(""); !errors.Is(err, watch.ErrClosed) {
		t.Errorf("expected ErrClosed, got %v", err)
	}
}

func TestNotifyingReportsWritesThatChangeInstances(t *testing.T) {
	changes := 0
	registry := watch.Notifying(memory.New(), func() { changes++ })
	ctx := t.Context()
	limits := discovery.Limits{Total: 10}

	if err := registry.Create(ctx, instance("a", "orders", 1), limits); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := registry.Touch(ctx, "a", time.Now(), discovery.OwnerCheck{Any: true}); err != nil {
		t.Fatalf("touch: %v", err)
	}

	if _, err := registry.DeleteStale(ctx, time.Time{}); err != nil {
		t.Fatalf("delete stale: %v", err)
	}

	if err := registry.Delete(ctx, "a", discovery.OwnerCheck{Any: true}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if err := registry.Delete(ctx, "a", discovery.OwnerCheck{Any: true}); err == nil {
		t.Fatal("expected deleting twice to fail")
	}

	if changes != 2 {
		t.Errorf("expected a create and a delete reported, got %d", changes)
	}
}
