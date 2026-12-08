// Package access decides whether a call may go ahead: it finds the caller
// from the credentials the call carries, checks the permission the call
// needs, and keeps the per-network limit on failed attempts.
//
// The HTTP and gRPC transports both ask a Gate, so they accept and refuse
// exactly the same calls and only translate its answers into their own
// status codes. See design record 0010.
package access

import (
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nm1996/beacon/internal/auth"
	"github.com/nm1996/beacon/internal/discovery"
	"github.com/nm1996/beacon/internal/ratelimit"
)

// Reasons a call is refused, passed to Config.AuthFailed and used as the
// reason label of beacon_auth_failures_total.
const (
	// FailureMissing is a call with neither an authorization value nor a
	// verified client certificate.
	FailureMissing = "missing"
	// FailureInvalid is a malformed authorization value, an unknown token,
	// or a verified client certificate that no entry names.
	FailureInvalid = "invalid"
	// FailureForbidden is a known caller without the needed permission.
	FailureForbidden = "forbidden"
)

// Limits that refuse calls, passed to Config.RateLimited and used as the
// limit label of beacon_rate_limited_total.
const (
	// LimitRegistrations is the per-caller limit on new registrations.
	LimitRegistrations = "registrations"
	// LimitAuthFailures is the per-network limit on failed authentication.
	LimitAuthFailures = "auth_failures"
)

// Authenticator finds the identity a bearer token or a verified client
// certificate belongs to. *auth.Identities, and the credentials store,
// satisfy it.
type Authenticator interface {
	Authenticate(token string) (auth.Identity, bool)
	AuthenticateCertificate(certificate *x509.Certificate) (auth.Identity, bool)
}

// Credentials are what a call carries to prove who sent it.
type Credentials struct {
	// Authorization holds every value of the call's Authorization header
	// or "authorization" metadata, in order. Nil, or one empty value, means
	// there is none.
	Authorization []string
	// Certificate is the client's leaf certificate if the TLS handshake
	// verified it against the configured client CAs, and nil otherwise.
	Certificate *x509.Certificate
	// Network is the client's network, the key of the failed-attempt
	// limit: its IPv4 address or the /64 of its IPv6 address.
	Network string
}

// present reports whether credentials carry an authorization value.
func (credentials Credentials) present() bool {
	return len(credentials.Authorization) > 1 ||
		(len(credentials.Authorization) == 1 && credentials.Authorization[0] != "")
}

// Problem is what is wrong with a refused call.
type Problem int

// The problems a Gate finds.
const (
	// ProblemMissing is a call without credentials.
	ProblemMissing Problem = iota + 1
	// ProblemMalformed is an authorization value that is not
	// "Bearer <token>", or more than one value.
	ProblemMalformed
	// ProblemUnknownToken is a well-formed bearer token that no entry has.
	ProblemUnknownToken
	// ProblemUnknownCertificate is a verified client certificate that no
	// entry names.
	ProblemUnknownCertificate
	// ProblemForbidden is a known caller without the needed permission.
	ProblemForbidden
	// ProblemRateLimited is a call from a network that failed
	// authentication too often.
	ProblemRateLimited
)

// Refusal says why a Gate refused a call, for the transport to answer it.
type Refusal struct {
	// Problem is what is wrong.
	Problem Problem
	// Reason is FailureMissing, FailureInvalid or FailureForbidden, or
	// empty for ProblemRateLimited.
	Reason string
	// Caller is the name of the known caller, for ProblemForbidden.
	Caller string
	// Permission is the permission the call needed.
	Permission auth.Permission
	// RetryAfter is how long to wait, for ProblemRateLimited.
	RetryAfter time.Duration
}

// Message describes the refusal for people. It never contains a token.
func (refusal *Refusal) Message() string {
	switch refusal.Problem {
	case ProblemMissing:
		return "A bearer token or client certificate is required"
	case ProblemMalformed:
		return `The Authorization header must be sent once, as "Bearer <token>"`
	case ProblemUnknownToken:
		return "The bearer token is not valid"
	case ProblemUnknownCertificate:
		return "The client certificate is trusted but not listed in Beacon's tokens file"
	case ProblemForbidden:
		return fmt.Sprintf("%q does not have the %s permission", refusal.Caller, refusal.Permission)
	case ProblemRateLimited:
		return "Too many failed authentication attempts from this network"
	default:
		return "The request was refused"
	}
}

// Caller is who a Gate let through.
type Caller struct {
	// Identity is the authenticated caller. It is the zero Identity when
	// authentication is off.
	Identity auth.Identity
	// Authenticated is whether the Gate checked credentials, that is,
	// whether authentication is on.
	Authenticated bool
	// Network is the client's network, as in Credentials.
	Network string
}

// Discovery describes the caller to the discovery layer. Without
// authentication everyone may change every instance, as before ownership
// existed. With it, the caller may change instances others registered only
// with the manage permission.
func (caller Caller) Discovery() discovery.Caller {
	if !caller.Authenticated {
		return discovery.Caller{AnyInstance: true}
	}

	return DiscoveryCaller(caller.Identity)
}

// DiscoveryCaller describes an authenticated identity to the discovery
// layer.
func DiscoveryCaller(identity auth.Identity) discovery.Caller {
	return discovery.Caller{ID: identity.ID, Name: identity.Name, AnyInstance: identity.Allows(auth.PermissionManage)}
}

// RegistrationKey is whom the caller's registrations count against: the
// authenticated caller wherever it connects from, or the client network
// when authentication is off.
func (caller Caller) RegistrationKey() string {
	if caller.Authenticated {
		return IdentityKey(caller.Identity)
	}

	return NetworkKey(caller.Network)
}

// IdentityKey is the registration-limit key of an authenticated identity.
func IdentityKey(identity auth.Identity) string {
	return "caller:" + identity.ID
}

// NetworkKey is the registration-limit key of an unauthenticated client
// network.
func NetworkKey(network string) string {
	return "network:" + network
}

// Config configures a Gate.
type Config struct {
	// Authenticator, if not nil, turns authentication on. Without it every
	// call goes ahead.
	Authenticator Authenticator
	// FailureLimit limits failed authentication per client network; nil
	// turns the limit off.
	FailureLimit *ratelimit.Limiter
	// Logger receives a line for every refused call. Nil discards them.
	Logger *slog.Logger
	// AuthFailed, if not nil, is called with the Reason of every refusal
	// but those of the failure limit.
	AuthFailed func(reason string)
	// RateLimited, if not nil, is called with LimitAuthFailures for every
	// call the failure limit refuses.
	RateLimited func(limit string)
}

// Gate requires a caller with the right permission. It is safe for
// concurrent use. A nil *Gate lets every call through, as one without an
// Authenticator does.
type Gate struct {
	config Config
}

// New returns a Gate configured by config.
func New(config Config) *Gate {
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}

	if config.AuthFailed == nil {
		config.AuthFailed = func(string) {}
	}

	if config.RateLimited == nil {
		config.RateLimited = func(string) {}
	}

	return &Gate{config: config}
}

// Enabled reports whether the Gate checks credentials.
func (gate *Gate) Enabled() bool {
	return gate != nil && gate.config.Authenticator != nil
}

// Check decides whether a call with credentials may do what permission
// allows. A call with an authorization value is judged by it alone; one
// without is judged by its client certificate, if TLS verified one.
//
// Every attempt holds a place under the failure limit while its
// credentials are checked, so concurrent attempts cannot all pass before
// any is counted. The place is spent if the credentials are invalid and
// given back otherwise: calls without credentials are probes or
// misconfiguration, and a known caller lacking a permission has already
// proved who it is.
//
// A refusal is reported to the callbacks and logged, with attributes
// added to its line; the transport only has to answer it.
func (gate *Gate) Check(ctx context.Context, credentials Credentials, permission auth.Permission, attributes ...slog.Attr) (Caller, *Refusal) {
	if !gate.Enabled() {
		return Caller{Network: credentials.Network}, nil
	}

	reservation, ok, wait := gate.config.FailureLimit.Reserve(credentials.Network)
	if !ok {
		gate.config.RateLimited(LimitAuthFailures)

		refusal := &Refusal{Problem: ProblemRateLimited, Permission: permission, RetryAfter: wait}
		gate.log(ctx, slog.LevelWarn, append([]slog.Attr{
			slog.String("reason", "rate_limited"),
			slog.String("limit", LimitAuthFailures),
			slog.String("network", credentials.Network),
		}, attributes...))

		return Caller{}, refusal
	}

	identity, refusal, names := gate.identifyCounted(credentials, reservation)
	if refusal == nil && !identity.Allows(permission) {
		refusal = &Refusal{Problem: ProblemForbidden, Reason: FailureForbidden, Caller: identity.Name}
	}

	if refusal != nil {
		refusal.Permission = permission
		gate.refuse(ctx, refusal, credentials, names, attributes)

		return Caller{Network: credentials.Network}, refusal
	}

	return Caller{Identity: identity, Authenticated: true, Network: credentials.Network}, nil
}

// identifyCounted identifies the caller while reservation holds a place
// under the failure limit, then spends it if the credentials were invalid
// and releases it otherwise, even if identifying panics. names are the
// names of a verified certificate no entry lists, for the log.
func (gate *Gate) identifyCounted(credentials Credentials, reservation ratelimit.Reservation) (identity auth.Identity, refusal *Refusal, names []string) {
	invalid := false

	defer func() {
		if invalid {
			reservation.Spend()
		} else {
			reservation.Release()
		}
	}()

	identity, refusal, names = gate.identify(credentials)
	invalid = refusal != nil && refusal.Reason == FailureInvalid

	return identity, refusal, names
}

// identify finds the caller, or says why it cannot.
func (gate *Gate) identify(credentials Credentials) (auth.Identity, *Refusal, []string) {
	authenticator := gate.config.Authenticator

	if credentials.present() {
		if len(credentials.Authorization) != 1 {
			return auth.Identity{}, &Refusal{Problem: ProblemMalformed, Reason: FailureInvalid}, nil
		}

		token, ok := BearerToken(credentials.Authorization[0])
		if !ok {
			return auth.Identity{}, &Refusal{Problem: ProblemMalformed, Reason: FailureInvalid}, nil
		}

		identity, ok := authenticator.Authenticate(token)
		if !ok {
			return auth.Identity{}, &Refusal{Problem: ProblemUnknownToken, Reason: FailureInvalid}, nil
		}

		return identity, nil, nil
	}

	if credentials.Certificate == nil {
		return auth.Identity{}, &Refusal{Problem: ProblemMissing, Reason: FailureMissing}, nil
	}

	identity, ok := authenticator.AuthenticateCertificate(credentials.Certificate)
	if !ok {
		return auth.Identity{}, &Refusal{Problem: ProblemUnknownCertificate, Reason: FailureInvalid}, certificateNames(credentials.Certificate)
	}

	return identity, nil, nil
}

// refuse reports and logs a refusal. Calls without any credentials are
// logged at debug level only, since probes and misconfigured clients can
// send many; tokens are never logged.
func (gate *Gate) refuse(ctx context.Context, refusal *Refusal, credentials Credentials, names []string, attributes []slog.Attr) {
	gate.config.AuthFailed(refusal.Reason)

	level := slog.LevelWarn
	if refusal.Reason == FailureMissing {
		level = slog.LevelDebug
	}

	line := make([]slog.Attr, 0, len(attributes)+4)

	switch {
	case refusal.Problem == ProblemForbidden:
		line = append(line, slog.String("caller", refusal.Caller))
	case names != nil:
		line = append(line, slog.Any("certificate_names", names))
	}

	line = append(line, slog.String("reason", refusal.Reason), slog.String("network", credentials.Network))
	line = append(line, attributes...)

	gate.log(ctx, level, line)
}

// log writes the line of a refused call.
func (gate *Gate) log(ctx context.Context, level slog.Level, attributes []slog.Attr) {
	gate.config.Logger.LogAttrs(ctx, level, "request refused", attributes...)
}

// BearerToken extracts the token from an authorization value of the form
// "Bearer <token>". The scheme is case-insensitive, as RFC 9110 requires.
func BearerToken(value string) (string, bool) {
	scheme, token, found := strings.Cut(value, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}

	token = strings.TrimSpace(token)

	return token, token != ""
}

// certificateNames lists the DNS and URI names of certificate, which are
// not secret, so an operator can see which entry is missing from the
// tokens file.
func certificateNames(certificate *x509.Certificate) []string {
	names := make([]string, 0, len(certificate.DNSNames)+len(certificate.URIs))
	names = append(names, certificate.DNSNames...)

	for _, uri := range certificate.URIs {
		names = append(names, uri.String())
	}

	return names
}
