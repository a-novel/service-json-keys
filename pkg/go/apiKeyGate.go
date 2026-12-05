package servicejsonkeys

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/a-novel-kit/golib/httpf"
	"github.com/a-novel-kit/golib/logging"

	"github.com/a-novel/service-json-keys/v2/pkg/go/internal/tokens"
)

// apiKeyGateErrors answers 401 to a request the gate refuses, 403 to a key whose purpose lacks the
// permission of the route, and 400 to a body that failed to read, as a handler's own decoding does.
// A body past the route's limit answers 413, and a key the service could not serve 500.
var apiKeyGateErrors = httpf.ErrMap{
	ErrTokenRejected:      http.StatusUnauthorized,
	errPermissionMissing:  http.StatusForbidden,
	tokens.ErrRequestBody: http.StatusBadRequest,
}

var (
	// errRequestTokenMissing refuses a request whose Authorization header carries no Bearer token.
	errRequestTokenMissing = fmt.Errorf("%w: expected a request token as a Bearer token", ErrTokenRejected)
	// errPermissionMissing refuses a request whose key is made for a purpose that does not grant the
	// permission of the route.
	errPermissionMissing = errors.New("the purpose of the api key lacks the permission")
)

// APIKeyGateConfig configures [NewAPIKeyHandler].
type APIKeyGateConfig struct {
	// TokenOptional admits a request that carries no Authorization header, unauthenticated. Only a
	// local or test stack sets it, whose callers hold no key: production leaves it unset.
	TokenOptional bool
}

// APIKeyPermissions reads the section apiKeys of a service's permissions file, next to the roles
// of its users. It lists the purposes whose keys the service authenticates.
type APIKeyPermissions struct {
	// APIKeys maps a purpose to what it grants its keys. A purpose it omits authenticates nothing.
	APIKeys map[APIKeyPurpose]APIKeyGrant `json:"apiKeys" yaml:"apiKeys"`
}

// APIKeyGrant lists what the keys of a purpose may do, as a role lists what its users may do.
type APIKeyGrant struct {
	// Permissions are the permissions a key of the purpose may use, one per request.
	Permissions []string `json:"permissions" yaml:"permissions"`
}

// APIKeyPermissionsHandler returns a chi sub-router whose routes require one of permissions. It
// panics without one, as chi does on its own wiring mistakes: a route no token passes fails the
// service at startup.
type APIKeyPermissionsHandler func(r chi.Router, permissions ...string) chi.Router

// apiKeyContextKey is the context key of the request an API key authenticated.
type apiKeyContextKey struct{}

// NewAPIKeyHandler returns the gate of the routes API keys call, for every purpose of permissions,
// reading the keys through reader and logging each refusal through logger. A request token, sent as
// a Bearer token (RFC 6750 §2.1), passes when its "scope" (RFC 8693 §4.2) names a permission of the
// route that its key's purpose grants. A scope that names no permission of the route answers 401,
// as any refused token does, and a purpose that lacks the permission 403, as the user gate answers
// a role that lacks one.
//
// The gate fails closed unless config says otherwise, and holds the body in memory, so mount it
// under a body limit, as every route of httpf.NewMux is. It refuses a section that lists no
// purpose, or the empty purpose.
func NewAPIKeyHandler(
	reader APIKeyReader, permissions APIKeyPermissions, config APIKeyGateConfig, logger logging.Log,
) (APIKeyPermissionsHandler, error) {
	keys, err := tokens.NewAPIKeys(newAPIKeyExportGrpc(reader), slices.Collect(maps.Keys(permissions.APIKeys))...)
	if err != nil {
		return nil, fmt.Errorf("(NewAPIKeyHandler) new api keys: %w", err)
	}

	gate := apiKeyGate{verify: tokens.NewAPIKeyRequestVerify(keys).Exec, config: config, logger: logger}

	return func(r chi.Router, routePermissions ...string) chi.Router {
		if len(routePermissions) == 0 {
			panic("servicejsonkeys: a route gated by API keys requires a permission")
		}

		return r.With(gate.middleware(func(request *APIKeyRequest) error {
			return permissions.authorize(request, routePermissions)
		}))
	}, nil
}

// NewAPIKeyGate returns the middleware that refuses a request unless verifier authenticates it,
// whatever the token's "scope", and logs each refusal through logger.
//
// Deprecated: use [NewAPIKeyHandler], which gates each route by a permission of the key's purpose.
func NewAPIKeyGate(
	verifier APIKeyVerifier, config APIKeyGateConfig, logger logging.Log,
) func(http.Handler) http.Handler {
	gate := apiKeyGate{verify: verifier.VerifyRequestToken, config: config, logger: logger}

	return gate.middleware(func(*APIKeyRequest) error { return nil })
}

// RequestAPIKey returns the ID of the API key that authenticated the request of ctx. It reports
// false for a request the gate of [NewAPIKeyHandler] admitted without a token, or never saw.
func RequestAPIKey(ctx context.Context) (string, bool) {
	request, ok := ctx.Value(apiKeyContextKey{}).(*APIKeyRequest)
	if !ok {
		return "", false
	}

	return request.KeyID, true
}

// RequestTokenIssuedAt returns the "iat" of the request token of ctx, in whole seconds, and reports
// false where [RequestAPIKey] does. A write unsafe to repeat refuses a token no newer than the one
// that last made it.
func RequestTokenIssuedAt(ctx context.Context) (time.Time, bool) {
	request, ok := ctx.Value(apiKeyContextKey{}).(*APIKeyRequest)
	if !ok {
		return time.Time{}, false
	}

	return request.IssuedAt, true
}

// APIKeyKey keys a rate limit by the API key that authenticated the request, else by the visitor
// IP, for golib's httpf.Limits.By. Mount the limit after the gate of [NewAPIKeyHandler], so a
// request the gate refuses spends nothing of a key's budget.
func APIKeyKey(r *http.Request) (string, error) {
	keyID, signed := RequestAPIKey(r.Context())
	if !signed {
		return httpf.VisitorKey(r)
	}

	return "apikey:" + keyID, nil
}

// SignedByAPIKey reports whether an API key authenticated the request, as [RequestAPIKey] reports
// for its context. With chi's middleware.Maybe, it mounts a limit on those requests alone, so the
// ones a gate with TokenOptional admits without a key pass uncounted.
func SignedByAPIKey(r *http.Request) bool {
	_, signed := RequestAPIKey(r.Context())

	return signed
}

// authorize admits a request whose "scope" names a permission of the route that its key's purpose
// grants.
func (permissions APIKeyPermissions) authorize(request *APIKeyRequest, routePermissions []string) error {
	if !slices.Contains(routePermissions, request.Scope) {
		return fmt.Errorf("%w: the route does not require the scope %q", ErrTokenRejected, request.Scope)
	}

	if !slices.Contains(permissions.APIKeys[request.Purpose].Permissions, request.Scope) {
		return fmt.Errorf("%w: purpose %q, permission %q", errPermissionMissing, request.Purpose, request.Scope)
	}

	return nil
}

// An apiKeyGate authenticates the requests of one gate.
type apiKeyGate struct {
	verify func(ctx context.Context, request *VerifyRequestTokenRequest) (*APIKeyRequest, error)
	config APIKeyGateConfig
	logger logging.Log
}

// middleware returns the middleware that admits a request once its token verifies and authorize
// accepts the request the token authenticated.
func (gate apiKeyGate) middleware(authorize func(*APIKeyRequest) error) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gate.serve(w, r, next, authorize)
		})
	}
}

// serve authenticates one request, then hands it to next with its key on the context.
func (gate apiKeyGate) serve(
	w http.ResponseWriter, r *http.Request, next http.Handler, authorize func(*APIKeyRequest) error,
) {
	authorization := r.Header.Get("Authorization")
	if authorization == "" && gate.config.TokenOptional {
		next.ServeHTTP(w, r)

		return
	}

	// RFC 9110 §11.1: the name of an authentication scheme ignores case.
	scheme, token, _ := strings.Cut(authorization, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		gate.refuse(w, r, errRequestTokenMissing)

		return
	}

	// RFC 6750 §2.1: one or more spaces separate the scheme from the token.
	token = strings.TrimLeft(token, " ")

	request, err := gate.verify(r.Context(), &VerifyRequestTokenRequest{Token: token, Body: r.Body})
	if err == nil {
		err = authorize(request)
	}

	if err != nil {
		gate.refuse(w, r, err)

		return
	}

	// A handler changes nothing of the request it is handed, so the body goes on a copy.
	r = r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, request))
	r.Body = io.NopCloser(bytes.NewReader(request.Body))

	next.ServeHTTP(w, r)
}

// refuse answers a request the gate refuses, through [httpf.HandleError], which logs err.
//
// A refused token answers 401 with the WWW-Authenticate challenge RFC 9110 §15.5.2 requires. The
// challenge carries no error code, which RFC 6750 §3 only recommends: every refusal reads alike, so
// the answer never says which check failed. The log does. A purpose that lacks the permission
// answers 403 with insufficient_scope (RFC 6750 §3.1), as the user gate does.
func (gate apiKeyGate) refuse(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrTokenRejected):
		w.Header().Set("WWW-Authenticate", "Bearer")
	case errors.Is(err, errPermissionMissing):
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
	}

	httpf.HandleError(r.Context(), gate.logger, w, trace.SpanFromContext(r.Context()), apiKeyGateErrors, err)
}
