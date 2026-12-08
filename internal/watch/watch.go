// Package watch turns lookups into a stream of changes, for the Watch RPC.
//
// Neither storage backend has a change feed, and expiry is no write at all,
// so a Hub polls: it keeps one feed per watched name, shared by every
// subscriber of that name, lists the live instances every interval and
// sends each subscriber what was added and removed. Writes through this
// node wake the feeds at once. See design record 0011.
package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/nm1996/beacon/internal/discovery"
)

// BufferSize is how many events a subscriber may fall behind before its
// subscription ends with ErrTooSlow.
const BufferSize = 64

// Reasons a Hub ends a subscription.
var (
	// ErrClosed is the Hub shutting down.
	ErrClosed = errors.New("watch: Beacon is shutting down")
	// ErrTooSlow is a subscriber that fell BufferSize events behind.
	ErrTooSlow = errors.New("watch: the subscriber did not keep up")
	// ErrUnavailable is a feed that could not list instances for longer
	// than Config.StaleAfter. The error wraps the last failure.
	ErrUnavailable = errors.New("watch: cannot read the registry")
)

// Lister lists the live instances named name, or every live instance when
// name is empty, sorted by ID. discovery.Service.List does, with a
// ListQuery of only Name.
type Lister func(ctx context.Context, name string) ([]discovery.Instance, error)

// Event is what a subscriber receives: a snapshot first, then changes.
type Event struct {
	// Snapshot is true for the first event, whose Added holds every live
	// instance and which replaces whatever the subscriber held.
	Snapshot bool
	// Added are instances that became live, sorted by ID.
	Added []discovery.Instance
	// Removed are the IDs of instances that are gone, sorted. An ID whose
	// name, address or port changed between two lists is both removed and
	// added; apply Removed first.
	Removed []string
}

// Config configures a Hub.
type Config struct {
	// Interval is how often each feed lists its instances.
	Interval time.Duration
	// StaleAfter is how long a feed may fail to list before it ends its
	// subscriptions with ErrUnavailable, so subscribers do not trust an
	// old picture. It is usually the instance TTL.
	StaleAfter time.Duration
}

// Hub serves subscriptions. It is safe for concurrent use, and every
// method of a nil *Hub does nothing.
type Hub struct {
	list   Lister
	config Config
	logger *slog.Logger

	// mu guards everything below and every feed and subscription. Feeds
	// are few and their work under the lock is small, so one lock keeps
	// the order of events simple.
	mu     sync.Mutex
	feeds  map[string]*feed
	closed bool
}

// feed follows the instances of one name for its subscribers.
type feed struct {
	name        string
	subscribers map[*Subscription]struct{}
	// current holds the instances of the last successful list by ID, and
	// is nil until the first one.
	current map[string]discovery.Instance
	// failingSince is when listing started to fail, or zero.
	failingSince time.Time
	wake         chan struct{}
	cancel       context.CancelFunc
}

// New returns a Hub that lists instances with list. Feeds start with the
// first subscriber of a name and stop with the last.
func New(list Lister, config Config, logger *slog.Logger) *Hub {
	return &Hub{list: list, config: config, logger: logger, feeds: make(map[string]*feed)}
}

// Subscription receives the events of one watch. Read Events until Done
// is closed, then Err says why; call Close when no longer interested.
type Subscription struct {
	hub    *Hub
	feed   *feed
	events chan Event
	done   chan struct{}
	// primed is whether the snapshot was sent; err is why the
	// subscription ended. Both are guarded by hub.mu.
	primed bool
	ended  bool
	err    error
}

// Events delivers the snapshot and then each change.
func (subscription *Subscription) Events() <-chan Event {
	return subscription.events
}

// Done is closed when the Hub ends the subscription or it is closed.
func (subscription *Subscription) Done() <-chan struct{} {
	return subscription.done
}

// Err returns why the subscription ended: ErrClosed, ErrTooSlow, an error
// wrapping ErrUnavailable, or nil after Close. It is nil until Done is
// closed.
func (subscription *Subscription) Err() error {
	subscription.hub.mu.Lock()
	defer subscription.hub.mu.Unlock()

	return subscription.err
}

// Close ends the subscription. It is safe to call more than once.
func (subscription *Subscription) Close() {
	subscription.hub.mu.Lock()
	defer subscription.hub.mu.Unlock()

	subscription.hub.end(subscription, nil)
}

// Subscribe starts watching the instances named name, or every instance
// when name is empty. The first event is a snapshot: at once if another
// subscriber already watches name, otherwise after the first list.
func (hub *Hub) Subscribe(name string) (*Subscription, error) {
	if hub == nil {
		return nil, ErrClosed
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()

	if hub.closed {
		return nil, ErrClosed
	}

	following, ok := hub.feeds[name]
	if !ok {
		ctx, cancel := context.WithCancel(context.Background())
		following = &feed{
			name:        name,
			subscribers: make(map[*Subscription]struct{}),
			wake:        make(chan struct{}, 1),
			cancel:      cancel,
		}
		hub.feeds[name] = following

		go hub.run(ctx, following)
	}

	subscription := &Subscription{
		hub:    hub,
		feed:   following,
		events: make(chan Event, BufferSize),
		done:   make(chan struct{}),
	}
	following.subscribers[subscription] = struct{}{}

	if following.current != nil {
		hub.deliver(subscription, snapshot(following.current))
		subscription.primed = true
	}

	return subscription, nil
}

// Wake makes every feed list again at once, as after a write through this
// node, instead of waiting for its next interval.
func (hub *Hub) Wake() {
	if hub == nil {
		return
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()

	for _, following := range hub.feeds {
		select {
		case following.wake <- struct{}{}:
		default:
		}
	}
}

// Close ends every subscription with ErrClosed and refuses new ones, so
// open streams do not hold up shutdown.
func (hub *Hub) Close() {
	if hub == nil {
		return
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()

	hub.closed = true

	for _, following := range hub.feeds {
		for subscription := range following.subscribers {
			hub.end(subscription, ErrClosed)
		}
	}
}

// Watching returns how many names have a feed, for tests and metrics.
func (hub *Hub) Watching() int {
	if hub == nil {
		return 0
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()

	return len(hub.feeds)
}

// run lists the feed's instances every interval, or when woken, until ctx
// ends.
func (hub *Hub) run(ctx context.Context, following *feed) {
	ticker := time.NewTicker(hub.config.Interval)
	defer ticker.Stop()

	for {
		hub.poll(ctx, following)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-following.wake:
		}
	}
}

// poll lists the feed's instances once and tells every subscriber what
// changed.
func (hub *Hub) poll(ctx context.Context, following *feed) {
	instances, err := hub.list(ctx, following.name)

	hub.mu.Lock()
	defer hub.mu.Unlock()

	if ctx.Err() != nil {
		return
	}

	if err != nil {
		hub.failed(ctx, following, err)
		return
	}

	if !following.failingSince.IsZero() {
		hub.logger.InfoContext(ctx, "watch: listing works again", slog.String("name", following.name))
		following.failingSince = time.Time{}
	}

	next := make(map[string]discovery.Instance, len(instances))
	for _, instance := range instances {
		next[instance.ID] = instance
	}

	change := diff(following.current, next, instances)
	following.current = next

	for subscription := range following.subscribers {
		if !subscription.primed {
			hub.deliver(subscription, snapshot(next))
			subscription.primed = true

			continue
		}

		if len(change.Added) > 0 || len(change.Removed) > 0 {
			hub.deliver(subscription, change)
		}
	}
}

// failed records a failed list, and ends the feed's subscriptions once it
// has failed for longer than StaleAfter. hub.mu must be held.
func (hub *Hub) failed(ctx context.Context, following *feed, err error) {
	now := time.Now()

	if following.failingSince.IsZero() {
		following.failingSince = now
		hub.logger.WarnContext(ctx, "watch: cannot list instances", slog.String("name", following.name), slog.Any("error", err))
	}

	if now.Sub(following.failingSince) <= hub.config.StaleAfter {
		return
	}

	for subscription := range following.subscribers {
		hub.end(subscription, fmt.Errorf("%w: %w", ErrUnavailable, err))
	}
}

// deliver queues event for subscription, or ends it with ErrTooSlow when
// its buffer is full. hub.mu must be held.
func (hub *Hub) deliver(subscription *Subscription, event Event) {
	select {
	case subscription.events <- event:
	default:
		hub.end(subscription, ErrTooSlow)
	}
}

// end ends subscription with err, and stops its feed when it was the last
// subscriber. hub.mu must be held.
func (hub *Hub) end(subscription *Subscription, err error) {
	if subscription.ended {
		return
	}

	subscription.ended = true
	subscription.err = err
	close(subscription.done)

	following := subscription.feed
	delete(following.subscribers, subscription)

	if len(following.subscribers) == 0 {
		following.cancel()

		if hub.feeds[following.name] == following {
			delete(hub.feeds, following.name)
		}
	}
}

// snapshot is the first event of a subscription to the instances in byID.
func snapshot(byID map[string]discovery.Instance) Event {
	added := make([]discovery.Instance, 0, len(byID))
	for _, instance := range byID {
		added = append(added, instance)
	}

	slices.SortFunc(added, compareIDs)

	return Event{Snapshot: true, Added: added}
}

// diff returns what changed from previous to next, whose instances, sorted
// by ID, are listed. Every instance is added when previous is nil.
func diff(previous, next map[string]discovery.Instance, listed []discovery.Instance) Event {
	var change Event

	for _, instance := range listed {
		before, known := previous[instance.ID]
		if known && same(before, instance) {
			continue
		}

		if known {
			change.Removed = append(change.Removed, instance.ID)
		}

		change.Added = append(change.Added, instance)
	}

	for id := range previous {
		if _, kept := next[id]; !kept {
			change.Removed = append(change.Removed, id)
		}
	}

	slices.Sort(change.Removed)
	slices.SortFunc(change.Added, compareIDs)

	return change
}

// same reports whether two instances with one ID are the same to a
// watcher. Heartbeats are not changes.
func same(left, right discovery.Instance) bool {
	return left.Name == right.Name && left.Address == right.Address && left.Port == right.Port
}

// compareIDs orders instances by ID.
func compareIDs(left, right discovery.Instance) int {
	switch {
	case left.ID < right.ID:
		return -1
	case left.ID > right.ID:
		return 1
	default:
		return 0
	}
}

// Notifying wraps registry so that every successful write that changes
// which instances exist calls changed: Create, Delete, and DeleteStale
// when it removed any. Touch, a heartbeat, does not.
func Notifying(registry discovery.Registry, changed func()) discovery.Registry {
	return &notifying{Registry: registry, changed: changed}
}

// notifying is the Registry Notifying returns.
type notifying struct {
	discovery.Registry

	changed func()
}

// Create stores instance and reports the change.
func (registry *notifying) Create(ctx context.Context, instance discovery.Instance, limits discovery.Limits) error {
	err := registry.Registry.Create(ctx, instance, limits)
	if err == nil {
		registry.changed()
	}

	return err
}

// Delete removes the instance and reports the change.
func (registry *notifying) Delete(ctx context.Context, id string, check discovery.OwnerCheck) error {
	err := registry.Registry.Delete(ctx, id, check)
	if err == nil {
		registry.changed()
	}

	return err
}

// DeleteStale removes expired instances and reports the change if any
// were.
func (registry *notifying) DeleteStale(ctx context.Context, cutoff time.Time) (int, error) {
	removed, err := registry.Registry.DeleteStale(ctx, cutoff)
	if err == nil && removed > 0 {
		registry.changed()
	}

	return removed, err
}
