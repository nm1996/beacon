// Package grpcapi serves the registry over gRPC, as defined in
// api/beacon/v1/registry.proto. It follows the HTTP API: every rule lives
// in the discovery layer, and authentication, permissions, rate limits and
// error reasons are the same, the limits being the very same instances so
// a client cannot double its budget by switching transports.
package grpcapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"strconv"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	beaconv1 "github.com/nm1996/beacon/api/beacon/v1"
	"github.com/nm1996/beacon/internal/access"
	"github.com/nm1996/beacon/internal/auth"
	"github.com/nm1996/beacon/internal/discovery"
	"github.com/nm1996/beacon/internal/ratelimit"
	"github.com/nm1996/beacon/internal/watch"
)

// errorDomain is the domain of every google.rpc.ErrorInfo Beacon sends.
const errorDomain = "beacon"

// Paging limits, the same as the HTTP API's.
const (
	defaultPageSize = 500
	maxPageSize     = 1000
)

// Discovery is what the server needs from the discovery layer.
// *discovery.Service satisfies it.
type Discovery interface {
	Register(ctx context.Context, registration discovery.Registration, caller discovery.Caller) (discovery.Instance, bool, error)
	Heartbeat(ctx context.Context, id string, caller discovery.Caller) error
	List(ctx context.Context, query discovery.ListQuery) ([]discovery.Instance, error)
	Unregister(ctx context.Context, id string, caller discovery.Caller) error
	TTL() time.Duration
}

// Authenticator finds the identity of a bearer token or a verified client
// certificate. *auth.Identities, and the credentials store, satisfy it.
type Authenticator = access.Authenticator

// Config holds what the server shares with the HTTP API.
type Config struct {
	// Authenticator, if not nil, turns authentication on.
	Authenticator Authenticator
	// RegistrationLimit and FailureLimit are the HTTP API's limiters; nil
	// turns a limit off.
	RegistrationLimit *ratelimit.Limiter
	FailureLimit      *ratelimit.Limiter
	// TLS, if not nil, serves over TLS with it, asking for client
	// certificates as it says.
	TLS credentials.TransportCredentials
	// Observe, if not nil, is called after every call with its full method
	// name, status code and duration.
	Observe func(method string, code codes.Code, duration time.Duration)
	// RateLimited, if not nil, is called with the limit that refused a call.
	RateLimited func(limit string)
	// AuthFailed, if not nil, is called with the reason a call was refused:
	// missing, invalid or forbidden.
	AuthFailed func(reason string)
	// Watches serves the Watch RPC. Nil answers it with UNIMPLEMENTED.
	Watches *watch.Hub
}

// permissions maps each RegistryService method to the permission it needs.
var permissions = map[string]auth.Permission{
	beaconv1.RegistryService_Register_FullMethodName:      auth.PermissionRegister,
	beaconv1.RegistryService_Heartbeat_FullMethodName:     auth.PermissionRegister,
	beaconv1.RegistryService_Unregister_FullMethodName:    auth.PermissionRegister,
	beaconv1.RegistryService_ListInstances_FullMethodName: auth.PermissionDiscover,
	beaconv1.RegistryService_Watch_FullMethodName:         auth.PermissionDiscover,
}

// NewServer returns a gRPC server with the registry service, the standard
// health service, reporting SERVING, and server reflection, so grpcurl
// works. Health and reflection need no credentials, like GET /health.
func NewServer(service Discovery, logger *slog.Logger, config Config) *grpc.Server {
	server := &registryServer{discovery: service, logger: logger, config: config, gate: access.New(access.Config{
		Authenticator: config.Authenticator,
		FailureLimit:  config.FailureLimit,
		Logger:        logger,
		AuthFailed:    config.AuthFailed,
		RateLimited:   config.RateLimited,
	})}

	options := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(server.observe, server.authorize),
		grpc.ChainStreamInterceptor(server.observeStream, server.authorizeStream),
	}
	if config.TLS != nil {
		options = append(options, grpc.Creds(config.TLS))
	}

	grpcServer := grpc.NewServer(options...)
	beaconv1.RegisterRegistryServiceServer(grpcServer, server)

	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus(beaconv1.RegistryService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcServer, healthServer)

	reflection.Register(grpcServer)

	return grpcServer
}

// registryServer implements beaconv1.RegistryServiceServer.
type registryServer struct {
	beaconv1.UnimplementedRegistryServiceServer

	discovery Discovery
	logger    *slog.Logger
	config    Config
	gate      *access.Gate
}

// callerKey is the context key under which authorize stores the caller.
type callerKey struct{}

// observe reports every call to Config.Observe.
func (server *registryServer) observe(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	started := time.Now()
	response, err := handler(ctx, request)

	if server.config.Observe != nil {
		server.config.Observe(info.FullMethod, status.Code(err), time.Since(started))
	}

	return response, err
}

// authorize checks the credentials of calls to RegistryService with the
// same access.Gate rules as the HTTP Guard, and stores the caller in the
// context. Without an Authenticator every caller may change every
// instance.
func (server *registryServer) authorize(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	permission, protected := permissions[info.FullMethod]
	if !protected {
		return handler(ctx, request)
	}

	caller, err := server.check(ctx, info.FullMethod, permission)
	if err != nil {
		return nil, err
	}

	return handler(context.WithValue(ctx, callerKey{}, caller), request)
}

// observeStream reports every stream to Config.Observe when it ends, with
// how long it was open.
func (server *registryServer) observeStream(service any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	started := time.Now()
	err := handler(service, stream)

	if server.config.Observe != nil {
		server.config.Observe(info.FullMethod, status.Code(err), time.Since(started))
	}

	return err
}

// authorizeStream checks the credentials of streams to RegistryService as
// authorize does for unary calls.
func (server *registryServer) authorizeStream(service any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	permission, protected := permissions[info.FullMethod]
	if !protected {
		return handler(service, stream)
	}

	caller, err := server.check(stream.Context(), info.FullMethod, permission)
	if err != nil {
		return err
	}

	return handler(service, &callerStream{ServerStream: stream, ctx: context.WithValue(stream.Context(), callerKey{}, caller)})
}

// callerStream is a stream whose context carries the caller.
type callerStream struct {
	grpc.ServerStream

	// ctx is fixed for the stream's life, as grpc.ServerStream's own is.
	ctx context.Context
}

// Context returns the stream's context with the caller.
func (stream *callerStream) Context() context.Context {
	return stream.ctx
}

// check asks the Gate whether the call in ctx to method may do what
// permission allows, and answers a refusal with its gRPC status.
func (server *registryServer) check(ctx context.Context, method string, permission auth.Permission) (access.Caller, error) {
	caller, refusal := server.gate.Check(ctx, credentialsOf(ctx), permission,
		slog.String("method", method),
		slog.String("transport", "grpc"),
	)
	if refusal == nil {
		return caller, nil
	}

	switch refusal.Problem {
	case access.ProblemRateLimited:
		return access.Caller{}, rateLimitedError(refusal.RetryAfter, refusal.Message())
	case access.ProblemForbidden:
		return access.Caller{}, errorWithReason(codes.PermissionDenied, "forbidden", refusal.Message())
	default:
		return access.Caller{}, errorWithReason(codes.Unauthenticated, "unauthorized", refusal.Message())
	}
}

// credentialsOf finds what the call in ctx carries to prove who sent it:
// its authorization metadata, its verified client certificate and its
// peer's network.
func credentialsOf(ctx context.Context) access.Credentials {
	found := access.Credentials{
		Authorization: metadata.ValueFromIncomingContext(ctx, "authorization"),
		Network:       peerNetwork(ctx),
	}

	if caller, ok := peer.FromContext(ctx); ok {
		if info, ok := caller.AuthInfo.(credentials.TLSInfo); ok && len(info.State.VerifiedChains) > 0 && len(info.State.VerifiedChains[0]) > 0 {
			found.Certificate = info.State.VerifiedChains[0][0]
		}
	}

	return found
}

// rateLimited reports a refusal by limit.
func (server *registryServer) rateLimited(limit string) {
	if server.config.RateLimited != nil {
		server.config.RateLimited(limit)
	}
}

// callerFrom returns what authorize stored in ctx.
func callerFrom(ctx context.Context) access.Caller {
	caller, _ := ctx.Value(callerKey{}).(access.Caller)
	return caller
}

// Register adds or refreshes an instance, within the registration limit.
func (server *registryServer) Register(ctx context.Context, request *beaconv1.RegisterRequest) (*beaconv1.RegisterResponse, error) {
	caller := callerFrom(ctx)

	if ok, wait := server.config.RegistrationLimit.Allow(caller.RegistrationKey()); !ok {
		server.rateLimited(access.LimitRegistrations)
		return nil, rateLimitedError(wait, "Too many registrations from this caller")
	}

	instance, created, err := server.discovery.Register(ctx, discovery.Registration{
		ID:             request.GetId(),
		IdempotencyKey: request.GetIdempotencyKey(),
		Name:           request.GetName(),
		Address:        request.GetAddress(),
		Port:           int(request.GetPort()),
	}, caller.Discovery())
	if err != nil {
		return nil, server.discoveryError(ctx, err)
	}

	return &beaconv1.RegisterResponse{
		Id:      instance.ID,
		Ttl:     durationpb.New(server.discovery.TTL()),
		Created: created,
	}, nil
}

// Heartbeat renews an instance.
func (server *registryServer) Heartbeat(ctx context.Context, request *beaconv1.HeartbeatRequest) (*beaconv1.HeartbeatResponse, error) {
	if err := server.discovery.Heartbeat(ctx, request.GetId(), callerFrom(ctx).Discovery()); err != nil {
		return nil, server.discoveryError(ctx, err)
	}

	return &beaconv1.HeartbeatResponse{}, nil
}

// Unregister removes an instance.
func (server *registryServer) Unregister(ctx context.Context, request *beaconv1.UnregisterRequest) (*beaconv1.UnregisterResponse, error) {
	if err := server.discovery.Unregister(ctx, request.GetId(), callerFrom(ctx).Discovery()); err != nil {
		return nil, server.discoveryError(ctx, err)
	}

	return &beaconv1.UnregisterResponse{}, nil
}

// ListInstances returns a page of live instances.
func (server *registryServer) ListInstances(ctx context.Context, request *beaconv1.ListInstancesRequest) (*beaconv1.ListInstancesResponse, error) {
	size := int(request.GetPageSize())

	switch {
	case size == 0:
		size = defaultPageSize
	case size < 0 || size > maxPageSize:
		return nil, errorWithReason(codes.InvalidArgument, "invalid_query", fmt.Sprintf("page_size must be between 0 and %d", maxPageSize))
	}

	after := ""
	if token := request.GetPageToken(); token != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(decoded) == 0 {
			return nil, errorWithReason(codes.InvalidArgument, "invalid_query", "page_token was not issued by Beacon")
		}

		after = string(decoded)
	}

	// One more than the page holds, to learn whether another follows.
	instances, err := server.discovery.List(ctx, discovery.ListQuery{Name: request.GetName(), After: after, Limit: size + 1})
	if err != nil {
		return nil, server.discoveryError(ctx, err)
	}

	response := &beaconv1.ListInstancesResponse{}

	if len(instances) > size {
		instances = instances[:size]
		response.NextPageToken = base64.RawURLEncoding.EncodeToString([]byte(instances[len(instances)-1].ID))
	}

	for _, instance := range instances {
		response.Instances = append(response.Instances, instanceMessage(instance))
	}

	return response, nil
}

// Watch sends a snapshot of the live instances named in request, or of
// every live instance, and then every change, until the client cancels or
// the Hub ends the subscription. See design record 0011.
func (server *registryServer) Watch(request *beaconv1.WatchRequest, stream grpc.ServerStreamingServer[beaconv1.WatchResponse]) error {
	if server.config.Watches == nil {
		return status.Error(codes.Unimplemented, "Watch is not enabled on this node")
	}

	subscription, err := server.config.Watches.Subscribe(request.GetName())
	if err != nil {
		return watchError(err)
	}
	defer subscription.Close()

	ctx := stream.Context()

	for {
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-subscription.Done():
			return watchError(subscription.Err())
		case event := <-subscription.Events():
			if err := stream.Send(watchResponse(event)); err != nil {
				return err
			}
		}
	}
}

// watchResponse converts a watch event to its message.
func watchResponse(event watch.Event) *beaconv1.WatchResponse {
	response := &beaconv1.WatchResponse{Snapshot: event.Snapshot, Removed: event.Removed}

	for _, instance := range event.Added {
		response.Added = append(response.Added, instanceMessage(instance))
	}

	return response
}

// watchError maps why a subscription ended to UNAVAILABLE, with a reason
// telling clients that reconnecting is the answer.
func watchError(err error) error {
	switch {
	case err == nil, errors.Is(err, watch.ErrClosed):
		return errorWithReason(codes.Unavailable, "shutting_down", "Beacon is shutting down; reconnect to another node")
	case errors.Is(err, watch.ErrTooSlow):
		return errorWithReason(codes.Unavailable, "watch_too_slow", "The stream fell too far behind; reconnect for a new snapshot")
	default:
		return errorWithReason(codes.Unavailable, "storage_unavailable", "Beacon cannot read its storage backend; reconnect later")
	}
}

// instanceMessage converts an instance to its message.
func instanceMessage(instance discovery.Instance) *beaconv1.Instance {
	return &beaconv1.Instance{
		Id:            instance.ID,
		Name:          instance.Name,
		Address:       instance.Address,
		Port:          int32(instance.Port), //nolint:gosec // ports are validated to 1-65535
		LastHeartbeat: timestamppb.New(instance.LastHeartbeat),
	}
}

// discoveryError maps an error from the discovery layer to a status with
// the HTTP API's error code as its ErrorInfo reason. Unexpected errors are
// logged and reported without details.
func (server *registryServer) discoveryError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, discovery.ErrInvalidRegistration):
		return errorWithReason(codes.InvalidArgument, "invalid_service", err.Error())
	case errors.Is(err, discovery.ErrIdempotencyKeyReused):
		return errorWithReason(codes.InvalidArgument, "idempotency_key_reused", "This idempotency key was used for a registration with a different name, address or port")
	case errors.Is(err, discovery.ErrInstanceNotFound):
		return errorWithReason(codes.NotFound, "service_not_found", "No service is registered with this ID")
	case errors.Is(err, discovery.ErrInstanceNotOwned):
		return errorWithReason(codes.PermissionDenied, "instance_not_owned", "This instance was registered by another caller")
	case errors.Is(err, discovery.ErrInstanceConflict):
		return errorWithReason(codes.AlreadyExists, "instance_exists", "Another instance has this ID")
	case errors.Is(err, discovery.ErrRegistryFull), errors.Is(err, discovery.ErrOwnerQuotaExceeded):
		return errorWithReason(codes.ResourceExhausted, "quota_exceeded", "Beacon, or this caller, holds the maximum number of instances")
	default:
		server.logger.ErrorContext(ctx, "discovery operation failed", slog.Any("error", err))
		return errorWithReason(codes.Internal, "internal_error", "Internal server error")
	}
}

// errorWithReason returns a status with code and message, carrying an
// ErrorInfo with reason.
func errorWithReason(code codes.Code, reason, message string) error {
	result, err := status.New(code, message).WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: errorDomain})
	if err != nil {
		return status.Error(code, message)
	}

	return result.Err()
}

// rateLimitedError is ResourceExhausted with reason rate_limited and a
// RetryInfo saying how long to wait, rounded up to whole seconds as the
// HTTP API's Retry-After is.
func rateLimitedError(wait time.Duration, message string) error {
	seconds := int64(math.MaxInt32)
	if wait < time.Duration(math.MaxInt64)-time.Second {
		seconds = max(1, int64((wait+time.Second-1)/time.Second))
	}

	result, err := status.New(codes.ResourceExhausted, message+"; retry after the delay in RetryInfo").WithDetails(
		&errdetails.ErrorInfo{Reason: "rate_limited", Domain: errorDomain, Metadata: map[string]string{"retry_after_seconds": strconv.FormatInt(seconds, 10)}},
		&errdetails.RetryInfo{RetryDelay: durationpb.New(time.Duration(seconds) * time.Second)},
	)
	if err != nil {
		return status.Error(codes.ResourceExhausted, message)
	}

	return result.Err()
}

// peerNetwork returns the network of the connection's peer, keyed as the
// HTTP API keys it: the IPv4 address or the IPv6 /64. gRPC calls carry no
// forwarded address, so trusted proxies do not apply.
func peerNetwork(ctx context.Context) string {
	caller, ok := peer.FromContext(ctx)
	if !ok || caller.Addr == nil {
		return "unknown"
	}

	host, _, err := net.SplitHostPort(caller.Addr.String())
	if err != nil {
		host = caller.Addr.String()
	}

	address, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}

	address = address.Unmap().WithZone("")
	if address.Is4() {
		return address.String()
	}

	prefix, err := address.Prefix(64)
	if err != nil {
		return address.String()
	}

	return prefix.String()
}
