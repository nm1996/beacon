package api

import (
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/nm1996/beacon/internal/access"
	"github.com/nm1996/beacon/internal/auth"
	"github.com/nm1996/beacon/internal/ratelimit"
)

// Reasons a Guard refuses a request, passed to its failure callback and
// used as the reason label of beacon_auth_failures_total. They are the
// access package's, shared with the gRPC API.
const (
	// AuthFailureMissing is a request with neither an Authorization header
	// nor a verified client certificate.
	AuthFailureMissing = access.FailureMissing
	// AuthFailureInvalid is a malformed header, an unknown token, or a
	// verified client certificate that no entry names.
	AuthFailureInvalid = access.FailureInvalid
	// AuthFailureForbidden is a known caller without the needed permission.
	AuthFailureForbidden = access.FailureForbidden
)

// Error codes for refused requests.
const (
	codeUnauthorized = "unauthorized"
	codeForbidden    = "forbidden"
)

// Authenticator finds the identity a bearer token or a verified client
// certificate belongs to. *auth.Identities satisfies it.
type Authenticator = access.Authenticator

// Guard requires a caller with the right permission before a request
// reaches the handler it protects. A nil *Guard lets every request through,
// which is how authentication is turned off.
//
// The decision is made by an access.Gate, the same one the gRPC API uses;
// the Guard only finds the request's credentials and answers in HTTP.
type Guard struct {
	authenticator  Authenticator
	logger         *slog.Logger
	failed         func(reason string)
	failureLimit   *ratelimit.Limiter
	failureLimited func()
	proxies        TrustedProxies
	gate           *access.Gate
}

// NewGuard returns a Guard that identifies callers with authenticator and
// logs refused requests to logger. failed, if not nil, is called with one
// of the AuthFailure reasons for every refused request.
func NewGuard(authenticator Authenticator, logger *slog.Logger, failed func(reason string), options ...GuardOption) *Guard {
	if failed == nil {
		failed = func(string) {}
	}

	guard := &Guard{authenticator: authenticator, logger: logger, failed: failed, failureLimited: func() {}}

	for _, option := range options {
		option(guard)
	}

	guard.gate = access.New(access.Config{
		Authenticator: authenticator,
		FailureLimit:  guard.failureLimit,
		Logger:        logger,
		AuthFailed:    failed,
		RateLimited:   func(string) { guard.failureLimited() },
	})

	return guard
}

// identityKey is the context key under which Require stores the caller's
// identity for the handlers it protects.
type identityKey struct{}

// identityFrom returns the identity Require stored in ctx, if any.
func identityFrom(ctx context.Context) (auth.Identity, bool) {
	identity, ok := ctx.Value(identityKey{}).(auth.Identity)
	return identity, ok
}

// Require wraps next so it only serves requests from a caller that holds
// permission. A request with an Authorization header is judged by its
// bearer token alone; one without is judged by its client certificate, if
// TLS verified one. An unknown or missing caller gets 401 with a
// WWW-Authenticate challenge, a known one without the permission gets 403,
// and a network that failed too often gets 429.
func (guard *Guard) Require(permission auth.Permission, next http.Handler) http.Handler {
	if guard == nil {
		return next
	}

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		caller, refusal := guard.gate.Check(request.Context(), access.Credentials{
			Authorization: request.Header.Values("Authorization"),
			Certificate:   verifiedClientCertificate(request),
			Network:       clientNetwork(request, guard.proxies),
		}, permission,
			slog.String("method", request.Method),
			slog.String("path", request.URL.Path),
			slog.String("remote_addr", request.RemoteAddr),
		)
		if refusal != nil {
			guard.answer(writer, refusal)
			return
		}

		next.ServeHTTP(writer, request.WithContext(context.WithValue(request.Context(), identityKey{}, caller.Identity)))
	})
}

// answer writes the HTTP response for refusal, which the Gate has already
// reported and logged.
func (guard *Guard) answer(writer http.ResponseWriter, refusal *access.Refusal) {
	status := http.StatusUnauthorized
	code := codeUnauthorized
	challenge := `Bearer realm="beacon"`

	switch refusal.Problem {
	case access.ProblemRateLimited:
		writeRateLimited(guard.logger, writer, refusal.RetryAfter,
			refusal.Message()+"; retry after the time in the Retry-After header")

		return
	case access.ProblemForbidden:
		status = http.StatusForbidden
		code = codeForbidden
		challenge = fmt.Sprintf(`Bearer realm="beacon", error="insufficient_scope", scope=%q`, refusal.Permission)
	case access.ProblemMalformed:
		challenge = `Bearer realm="beacon", error="invalid_request"`
	case access.ProblemUnknownToken:
		challenge = `Bearer realm="beacon", error="invalid_token"`
	case access.ProblemMissing, access.ProblemUnknownCertificate:
	}

	writer.Header().Set("WWW-Authenticate", challenge)
	writeJSON(guard.logger, writer, status, ErrorResponse{Error: ErrorDetail{Code: code, Message: refusal.Message()}})
}

// verifiedClientCertificate returns the client's leaf certificate if the TLS
// handshake verified it against the configured client CAs, and nil
// otherwise, including for plain HTTP and for certificates sent but not
// verified.
func verifiedClientCertificate(request *http.Request) *x509.Certificate {
	if request.TLS == nil || len(request.TLS.VerifiedChains) == 0 || len(request.TLS.VerifiedChains[0]) == 0 {
		return nil
	}

	return request.TLS.VerifiedChains[0][0]
}
