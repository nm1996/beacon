package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/nm1996/beacon/internal/access"
	"github.com/nm1996/beacon/internal/discovery"
	"github.com/nm1996/beacon/internal/ratelimit"
)

// Discovery is the business layer the API needs. It is declared here, where
// it is used, so handlers depend only on these methods and tests can swap
// in a fake. *discovery.Service satisfies it.
type Discovery interface {
	Register(ctx context.Context, registration discovery.Registration, caller discovery.Caller) (discovery.Instance, bool, error)
	Heartbeat(ctx context.Context, id string, caller discovery.Caller) error
	List(ctx context.Context, query discovery.ListQuery) ([]discovery.Instance, error)
	Unregister(ctx context.Context, id string, caller discovery.Caller) error
	TTL() time.Duration
}

// Config holds the settings the API needs from Beacon's configuration.
type Config struct {
	// MaxRequestBodyBytes is the largest request body accepted.
	MaxRequestBodyBytes int64
	// Version is the running build's version, reported by GET /health.
	Version string
	// Guard protects every route except GET /health. Nil turns
	// authentication off.
	Guard *Guard
	// RegistrationLimit limits how often each caller may register, keyed
	// by the authenticated name, or by client network without
	// authentication. Nil turns the limit off.
	RegistrationLimit *ratelimit.Limiter
	// RateLimited, if not nil, is called with LimitRegistrations for every
	// registration RegistrationLimit refuses.
	RateLimited func(limit string)
	// Nodes, if not nil, lists the live Beacon nodes for GET /api/v1/nodes.
	Nodes func(ctx context.Context) ([]Node, error)
	// Ready, if not nil, reports whether the storage backend can be
	// reached, for GET /ready. Nil means there is nothing to reach, as with
	// the memory backend, and the node is always ready.
	Ready func(ctx context.Context) error
	// TrustedProxies are the proxies whose X-Forwarded-For header gives the
	// client address that registration limits are keyed by. Empty trusts
	// none.
	TrustedProxies TrustedProxies
}

// rateLimited reports a refusal by limit to RateLimited, if set.
func (config Config) rateLimited(limit string) {
	if config.RateLimited != nil {
		config.RateLimited(limit)
	}
}

// Handler serves the registry API endpoints. Every method is an
// http.HandlerFunc; NewRouter decides which path and method reach each one.
// Handlers only translate between HTTP and the Discovery calls; the rules
// live in the discovery package.
type Handler struct {
	discovery Discovery
	logger    *slog.Logger
	config    Config
}

// NewHandler returns a handler backed by discovery that reports unexpected
// failures to logger and follows config.
func NewHandler(discovery Discovery, logger *slog.Logger, config Config) *Handler {
	return &Handler{
		discovery: discovery,
		logger:    logger,
		config:    config,
	}
}

// Register adds a new service instance and responds 201 with its ID and the
// TTL within which it must send heartbeats. The Location header points at
// the new instance. Malformed bodies or invalid fields get 400.
//
// A registration that repeats an earlier one, by naming the same id or
// sending the same Idempotency-Key header, refreshes that instance and
// responds 200 with the same body instead.
func (handler *Handler) Register(writer http.ResponseWriter, request *http.Request) {
	var input RegisterRequest

	if err := mapRequest(writer, request, &input, handler.config.MaxRequestBodyBytes); err != nil {
		handler.writeInvalidBody(writer)
		return
	}

	registration := mapRegisterRequest(input)
	registration.IdempotencyKey = request.Header.Get("Idempotency-Key")

	instance, created, err := handler.discovery.Register(request.Context(), registration, handler.caller(request))
	if err != nil {
		handler.writeDiscoveryError(writer, request, err)
		return
	}

	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}

	writer.Header().Set("Location", servicesPath+"/"+url.PathEscape(instance.ID))
	handler.writeJSON(writer, status, RegisterResponse{
		ID:         instance.ID,
		TTLSeconds: int64(handler.discovery.TTL() / time.Second),
	})
}

// Heartbeat marks the instance named in the path as still alive and
// responds 204. An unknown ID, including one that already expired, gets 404.
func (handler *Handler) Heartbeat(writer http.ResponseWriter, request *http.Request) {
	if err := handler.discovery.Heartbeat(request.Context(), request.PathValue("id"), handler.caller(request)); err != nil {
		handler.writeDiscoveryError(writer, request, err)
		return
	}

	writeStatus(writer, http.StatusNoContent)
}

// GetServices lists registered instances as a JSON array sorted by ID,
// filtered by the optional "name" query parameter. An empty registry gives
// an empty array.
//
// With "limit" it returns at most that many and, when more follow, a
// Link header with rel="next" whose URL fetches the next page through an
// opaque "cursor" parameter. Without "limit" it returns every instance, as
// it always has.
//
// Every response carries a weak ETag over the instances' IDs, names,
// addresses and ports. A request whose If-None-Match lists it gets 304
// Not Modified without a body, so a client polling for changes pays for
// a body only when the set of instances changed.
func (handler *Handler) GetServices(writer http.ResponseWriter, request *http.Request) {
	params := request.URL.Query()

	query, err := parseListQuery(params)
	if err != nil {
		handler.writeError(writer, http.StatusBadRequest, codeInvalidQuery, err.Error())
		return
	}

	// Ask for one more than the page holds to learn whether another follows.
	fetch := query
	if fetch.Limit > 0 {
		fetch.Limit++
	}

	instances, err := handler.discovery.List(request.Context(), fetch)
	if err != nil {
		handler.writeDiscoveryError(writer, request, err)
		return
	}

	if query.Limit > 0 && len(instances) > query.Limit {
		instances = instances[:query.Limit]
		writer.Header().Set("Link", nextPageLink(query, instances[len(instances)-1].ID))
	}

	etag := listETag(instances, writer.Header().Get("Link"))
	writer.Header().Set("ETag", etag)

	if notModified(request, etag) {
		writer.WriteHeader(http.StatusNotModified)
		return
	}

	result := make([]Service, 0, len(instances))
	for _, instance := range instances {
		result = append(result, mapInstanceResponse(instance))
	}

	handler.writeJSON(writer, http.StatusOK, result)
}

// Unregister removes the instance named in the path and responds 204. An
// unknown ID gets 404.
func (handler *Handler) Unregister(writer http.ResponseWriter, request *http.Request) {
	if err := handler.discovery.Unregister(request.Context(), request.PathValue("id"), handler.caller(request)); err != nil {
		handler.writeDiscoveryError(writer, request, err)
		return
	}

	writeStatus(writer, http.StatusNoContent)
}

// caller describes who sent request to the discovery layer. Without
// authentication everyone may change every instance, as before ownership
// existed. With it, the caller is the identity the guard found, and may
// change instances other callers registered only with the manage
// permission. A request that somehow reached a handler without passing the
// guard gets a nameless caller, which may only change unowned instances.
func (handler *Handler) caller(request *http.Request) discovery.Caller {
	if handler.config.Guard == nil {
		return discovery.Caller{AnyInstance: true}
	}

	identity, ok := identityFrom(request.Context())
	if !ok {
		return discovery.Caller{}
	}

	return access.DiscoveryCaller(identity)
}

// GetNodes lists the live Beacon nodes sharing this node's storage, sorted
// by ID.
func (handler *Handler) GetNodes(writer http.ResponseWriter, request *http.Request) {
	nodes, err := handler.config.Nodes(request.Context())
	if err != nil {
		handler.writeDiscoveryError(writer, request, err)
		return
	}

	if nodes == nil {
		nodes = []Node{}
	}

	handler.writeJSON(writer, http.StatusOK, nodes)
}

// Health reports that the process is up and serving requests. It always
// responds 200 with {"status":"ok","version":"..."} and does not touch the
// registry.
func (handler *Handler) Health(writer http.ResponseWriter, _ *http.Request) {
	handler.writeJSON(writer, http.StatusOK, HealthResponse{Status: "ok", Version: handler.config.Version})
}

// readyTimeout bounds how long GET /ready waits for the storage backend,
// so a hung database answers 503 before the probe's own timeout.
const readyTimeout = 2 * time.Second

// Ready reports whether this node can serve requests that need its storage
// backend. It responds 200 with {"status":"ready","version":"..."} when the
// backend answers, and 503 storage_unavailable when it does not, so an
// orchestrator or load balancer can stop sending this node traffic until
// the backend is back. Unlike Health, it is not meant for deciding to
// restart the process: a node recovers on its own once its storage does.
func (handler *Handler) Ready(writer http.ResponseWriter, request *http.Request) {
	if handler.config.Ready != nil {
		ctx, cancel := context.WithTimeout(request.Context(), readyTimeout)
		defer cancel()

		if err := handler.config.Ready(ctx); err != nil {
			handler.logger.WarnContext(request.Context(), "not ready", slog.Any("error", err))
			handler.writeError(writer, http.StatusServiceUnavailable, codeStorageUnavailable, "Beacon cannot reach its storage backend")

			return
		}
	}

	handler.writeJSON(writer, http.StatusOK, HealthResponse{Status: "ready", Version: handler.config.Version})
}

// writeJSON sends data as a JSON body with the given status code.
func (handler *Handler) writeJSON(writer http.ResponseWriter, status int, data any) {
	writeJSON(handler.logger, writer, status, data)
}

// writeJSON sends data as a JSON body with the given status code, logging
// to logger if encoding fails.
func writeJSON(logger *slog.Logger, writer http.ResponseWriter, status int, data any) {
	writer.Header().Set("Content-Type", "application/json")
	writeStatus(writer, status)

	// The status line is already sent, so an encoding failure can only be logged.
	if err := json.NewEncoder(writer).Encode(data); err != nil {
		logger.Error("write JSON response", slog.Any("error", err))
	}
}

// writeStatus sends a response with no body.
func writeStatus(writer http.ResponseWriter, status int) {
	writer.WriteHeader(status)
}
