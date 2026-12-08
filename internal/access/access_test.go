package access_test

import (
	"bytes"
	"crypto/x509"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/nm1996/beacon/internal/access"
	"github.com/nm1996/beacon/internal/auth"
	"github.com/nm1996/beacon/internal/ratelimit"
)

const (
	serviceToken = "service-token-0123456789"
	readerToken  = "reader-token-0123456789"
)

// fakeAuthenticator knows two tokens and one certificate name.
type fakeAuthenticator struct{}

func (fakeAuthenticator) Authenticate(token string) (auth.Identity, bool) {
	switch token {
	case serviceToken:
		return auth.NewIdentity("orders", auth.PermissionRegister, auth.PermissionDiscover), true
	case readerToken:
		return auth.NewIdentity("dashboard", auth.PermissionDiscover), true
	default:
		return auth.Identity{}, false
	}
}

func (fakeAuthenticator) AuthenticateCertificate(certificate *x509.Certificate) (auth.Identity, bool) {
	for _, name := range certificate.DNSNames {
		if name == "orders.internal" {
			return auth.NewIdentity("orders-cert", auth.PermissionRegister), true
		}
	}

	return auth.Identity{}, false
}

func newGate(t *testing.T, limit *ratelimit.Limiter) (*access.Gate, *bytes.Buffer, map[string]int, map[string]int) {
	t.Helper()

	var logs bytes.Buffer

	failed := map[string]int{}
	limited := map[string]int{}

	gate := access.New(access.Config{
		Authenticator: fakeAuthenticator{},
		FailureLimit:  limit,
		Logger:        slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		AuthFailed:    func(reason string) { failed[reason]++ },
		RateLimited:   func(limit string) { limited[limit]++ },
	})

	return gate, &logs, failed, limited
}

func TestCheckDecidesLikeBothTransports(t *testing.T) {
	known := &x509.Certificate{DNSNames: []string{"orders.internal"}}
	unknown := &x509.Certificate{DNSNames: []string{"stranger.internal"}, URIs: []*url.URL{{Scheme: "spiffe", Host: "example.org", Path: "/stranger"}}}

	tests := map[string]struct {
		credentials access.Credentials
		permission  auth.Permission
		wantCaller  string
		wantProblem access.Problem
		wantReason  string
	}{
		"token":                     {credentials: access.Credentials{Authorization: []string{"Bearer " + serviceToken}}, permission: auth.PermissionRegister, wantCaller: "orders"},
		"scheme in any case":        {credentials: access.Credentials{Authorization: []string{"bEaReR " + serviceToken}}, permission: auth.PermissionRegister, wantCaller: "orders"},
		"certificate":               {credentials: access.Credentials{Certificate: known}, permission: auth.PermissionRegister, wantCaller: "orders-cert"},
		"empty header, certificate": {credentials: access.Credentials{Authorization: []string{""}, Certificate: known}, permission: auth.PermissionRegister, wantCaller: "orders-cert"},
		"token wins over certificate": {
			credentials: access.Credentials{Authorization: []string{"Bearer nope-nope-nope-nope"}, Certificate: known},
			permission:  auth.PermissionRegister, wantProblem: access.ProblemUnknownToken, wantReason: access.FailureInvalid,
		},
		"nothing":             {permission: auth.PermissionDiscover, wantProblem: access.ProblemMissing, wantReason: access.FailureMissing},
		"wrong scheme":        {credentials: access.Credentials{Authorization: []string{"Basic " + serviceToken}}, permission: auth.PermissionDiscover, wantProblem: access.ProblemMalformed, wantReason: access.FailureInvalid},
		"no token":            {credentials: access.Credentials{Authorization: []string{"Bearer   "}}, permission: auth.PermissionDiscover, wantProblem: access.ProblemMalformed, wantReason: access.FailureInvalid},
		"twice":               {credentials: access.Credentials{Authorization: []string{"Bearer " + serviceToken, "Bearer " + serviceToken}}, permission: auth.PermissionDiscover, wantProblem: access.ProblemMalformed, wantReason: access.FailureInvalid},
		"unknown token":       {credentials: access.Credentials{Authorization: []string{"Bearer nope-nope-nope-nope"}}, permission: auth.PermissionDiscover, wantProblem: access.ProblemUnknownToken, wantReason: access.FailureInvalid},
		"unknown certificate": {credentials: access.Credentials{Certificate: unknown}, permission: auth.PermissionDiscover, wantProblem: access.ProblemUnknownCertificate, wantReason: access.FailureInvalid},
		"forbidden":           {credentials: access.Credentials{Authorization: []string{"Bearer " + readerToken}}, permission: auth.PermissionRegister, wantProblem: access.ProblemForbidden, wantReason: access.FailureForbidden},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gate, _, failed, _ := newGate(t, nil)
			tt.credentials.Network = "192.0.2.1"

			caller, refusal := gate.Check(t.Context(), tt.credentials, tt.permission)

			if tt.wantProblem == 0 {
				if refusal != nil {
					t.Fatalf("expected the call to go ahead, got %v: %s", refusal.Problem, refusal.Message())
				}

				if !caller.Authenticated || caller.Identity.Name != tt.wantCaller {
					t.Errorf("expected caller %q, got %+v", tt.wantCaller, caller)
				}

				if len(failed) != 0 {
					t.Errorf("expected no failure reported, got %v", failed)
				}

				return
			}

			if refusal == nil {
				t.Fatalf("expected %v, got caller %+v", tt.wantProblem, caller)
			}

			if refusal.Problem != tt.wantProblem || refusal.Reason != tt.wantReason {
				t.Errorf("expected %v %q, got %v %q", tt.wantProblem, tt.wantReason, refusal.Problem, refusal.Reason)
			}

			if refusal.Permission != tt.permission {
				t.Errorf("expected the refusal to name %q, got %q", tt.permission, refusal.Permission)
			}

			if failed[tt.wantReason] != 1 || len(failed) != 1 {
				t.Errorf("expected one %q failure reported, got %v", tt.wantReason, failed)
			}

			if strings.Contains(refusal.Message(), serviceToken) || refusal.Message() == "" {
				t.Errorf("unexpected message %q", refusal.Message())
			}
		})
	}
}

func TestForbiddenMessageNamesCallerAndPermission(t *testing.T) {
	gate, logs, _, _ := newGate(t, nil)

	_, refusal := gate.Check(t.Context(), access.Credentials{Authorization: []string{"Bearer " + readerToken}}, auth.PermissionRegister)
	if refusal == nil {
		t.Fatal("expected a refusal")
	}

	if got, want := refusal.Message(), `"dashboard" does not have the register permission`; got != want {
		t.Errorf("expected message %q, got %q", want, got)
	}

	if !strings.Contains(logs.String(), "caller=dashboard") {
		t.Errorf("expected the caller in the log, got %s", logs.String())
	}
}

func TestDisabledGateLetsEveryoneChangeEverything(t *testing.T) {
	for name, gate := range map[string]*access.Gate{"nil": nil, "no authenticator": access.New(access.Config{})} {
		t.Run(name, func(t *testing.T) {
			if gate.Enabled() {
				t.Fatal("expected the gate to be off")
			}

			caller, refusal := gate.Check(t.Context(), access.Credentials{Network: "192.0.2.1"}, auth.PermissionManage)
			if refusal != nil {
				t.Fatalf("expected the call to go ahead, got %v", refusal.Problem)
			}

			if !caller.Discovery().AnyInstance {
				t.Error("expected an unauthenticated caller to change any instance")
			}

			if got := caller.RegistrationKey(); got != "network:192.0.2.1" {
				t.Errorf("expected registrations keyed by network, got %q", got)
			}
		})
	}
}

func TestAuthenticatedCallerIsKeyedByID(t *testing.T) {
	gate, _, _, _ := newGate(t, nil)

	caller, refusal := gate.Check(t.Context(), access.Credentials{Authorization: []string{"Bearer " + serviceToken}, Network: "192.0.2.1"}, auth.PermissionRegister)
	if refusal != nil {
		t.Fatalf("expected the call to go ahead, got %v", refusal.Problem)
	}

	if got := caller.RegistrationKey(); got != "caller:orders" {
		t.Errorf("expected registrations keyed by caller, got %q", got)
	}

	discovered := caller.Discovery()
	if discovered.ID != "orders" || discovered.AnyInstance {
		t.Errorf("expected an owner without manage, got %+v", discovered)
	}
}

func TestOnlyInvalidCredentialsCountTowardsTheFailureLimit(t *testing.T) {
	gate, logs, _, limited := newGate(t, ratelimit.New(1e-9, 2, 0))
	network := access.Credentials{Network: "198.51.100.7"}

	check := func(authorization ...string) *access.Refusal {
		credentials := network
		credentials.Authorization = authorization
		_, refusal := gate.Check(t.Context(), credentials, auth.PermissionRegister)

		return refusal
	}

	// Missing credentials and a forbidden caller do not count.
	for range 5 {
		check()
		check("Bearer " + readerToken)
	}

	// Two invalid attempts use the burst, the third is refused before its
	// credentials are looked at, even valid ones.
	check("Bearer nope-nope-nope-nope")
	check("Bearer nope-nope-nope-nope")

	refusal := check("Bearer " + serviceToken)
	if refusal == nil || refusal.Problem != access.ProblemRateLimited {
		t.Fatalf("expected the network to be rate limited, got %+v", refusal)
	}

	if refusal.RetryAfter <= 0 {
		t.Errorf("expected a positive wait, got %s", refusal.RetryAfter)
	}

	if limited[access.LimitAuthFailures] != 1 {
		t.Errorf("expected one rate-limited call reported, got %v", limited)
	}

	if !strings.Contains(logs.String(), "limit=auth_failures") {
		t.Errorf("expected the limit in the log, got %s", logs.String())
	}
}

func TestRefusalsNeverLogTokens(t *testing.T) {
	gate, logs, _, _ := newGate(t, nil)

	for _, authorization := range []string{"Bearer " + readerToken, "Bearer wrong-" + serviceToken, "Token " + serviceToken} {
		gate.Check(t.Context(), access.Credentials{Authorization: []string{authorization}}, auth.PermissionManage)
	}

	for _, secret := range []string{serviceToken, readerToken} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("a token was logged: %s", logs.String())
		}
	}
}

func TestRefusalsLogTheTransportsAttributes(t *testing.T) {
	gate, logs, _, _ := newGate(t, nil)

	gate.Check(t.Context(), access.Credentials{Certificate: &x509.Certificate{DNSNames: []string{"stranger.internal"}}}, auth.PermissionRegister,
		slog.String("method", "/beacon.v1.RegistryService/Register"))

	for _, want := range []string{"reason=invalid", "stranger.internal", "method=/beacon.v1.RegistryService/Register"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("expected %q in the log, got %s", want, logs.String())
		}
	}
}

func TestBearerToken(t *testing.T) {
	tests := map[string]struct {
		value string
		token string
		ok    bool
	}{
		"bearer":       {value: "Bearer abc", token: "abc", ok: true},
		"lower case":   {value: "bearer abc", token: "abc", ok: true},
		"padded":       {value: "Bearer   abc  ", token: "abc", ok: true},
		"other scheme": {value: "Basic abc"},
		"no token":     {value: "Bearer "},
		"no space":     {value: "Bearer"},
	}

	for name, tt := range tests {
		token, ok := access.BearerToken(tt.value)
		if token != tt.token || ok != tt.ok {
			t.Errorf("%s: expected %q %v, got %q %v", name, tt.token, tt.ok, token, ok)
		}
	}
}
