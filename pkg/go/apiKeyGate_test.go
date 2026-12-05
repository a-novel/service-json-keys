package servicejsonkeys_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/a-novel-kit/golib/httpf"

	"github.com/a-novel/service-json-keys/v2/internal/config/configtest"
	servicejsonkeys "github.com/a-novel/service-json-keys/v2/pkg/go"
	"github.com/a-novel/service-json-keys/v2/pkg/go/internal/tokens"
	"github.com/a-novel/service-json-keys/v2/pkg/go/servicejsonkeystest"
)

// unavailableAPIKeys is a reader of API keys whose service is down.
type unavailableAPIKeys struct{}

func (unavailableAPIKeys) APIKeyGet(
	context.Context, *servicejsonkeys.APIKeyGetRequest, ...grpc.CallOption,
) (*servicejsonkeys.APIKeyGetResponse, error) {
	return nil, status.Error(codes.Unavailable, "unavailable")
}

func TestNewAPIKeyGate(t *testing.T) {
	t.Parallel()

	const (
		purpose = servicejsonkeys.APIKeyPurposePublishNarrativeEnginePlugin
		body    = `{"plugin":"scenes-composer","version":"1.0.0"}`
		// keyHeader is where the test handler writes the ID of the key the gate authenticated.
		keyHeader = "X-Test-Key"
	)

	key := servicejsonkeystest.NewAPIKey(t, purpose)
	unknown := servicejsonkeystest.NewAPIKey(t, purpose)

	valid := "Bearer " + key.Sign(t, servicejsonkeystest.TypRequestToken, key.RequestClaims([]byte(body)))

	testCases := []struct {
		name string

		// reader serves the API keys, the key of the test when nil.
		reader        servicejsonkeys.APIKeyReader
		config        servicejsonkeys.APIKeyGateConfig
		authorization string
		maxBodySize   int64
		brokenBody    bool

		expectStatus int
		// expectKey is the ID of the key the handler finds in its context.
		expectKey string
	}{
		{
			name: "Success",

			authorization: valid,

			expectStatus: http.StatusOK,
			expectKey:    key.ID,
		},
		{
			name: "Success/SchemeCase",

			authorization: "bearer" + strings.TrimPrefix(valid, "Bearer"),

			expectStatus: http.StatusOK,
			expectKey:    key.ID,
		},
		{
			// RFC 6750 §2.1: one or more spaces separate the scheme from the token.
			name: "Success/SchemeSpaces",

			authorization: "Bearer  " + strings.TrimPrefix(valid, "Bearer "),

			expectStatus: http.StatusOK,
			expectKey:    key.ID,
		},
		{
			// A local stack whose callers hold no key lets them in, unauthenticated.
			name: "Success/TokenOptional",

			config: servicejsonkeys.APIKeyGateConfig{TokenOptional: true},

			expectStatus: http.StatusOK,
		},
		{
			name: "Error/NoToken",

			expectStatus: http.StatusUnauthorized,
		},
		{
			name: "Error/OtherScheme",

			authorization: "Basic " + strings.TrimPrefix(valid, "Bearer "),

			expectStatus: http.StatusUnauthorized,
		},
		{
			name: "Error/RefusedToken",

			authorization: "Bearer " + unknown.Sign(
				t, servicejsonkeystest.TypRequestToken, unknown.RequestClaims([]byte(body)),
			),

			expectStatus: http.StatusUnauthorized,
		},
		{
			// A token is optional, never ignored: one the gate refuses still closes it.
			name: "Error/TokenOptionalRefusedToken",

			config: servicejsonkeys.APIKeyGateConfig{TokenOptional: true},
			authorization: "Bearer " + unknown.Sign(
				t, servicejsonkeystest.TypRequestToken, unknown.RequestClaims([]byte(body)),
			),

			expectStatus: http.StatusUnauthorized,
		},
		{
			// The token vouches for another body than the one the request carries.
			name: "Error/OtherBody",

			authorization: "Bearer " + key.Sign(
				t, servicejsonkeystest.TypRequestToken, key.RequestClaims([]byte(`{"plugin":"other"}`)),
			),

			expectStatus: http.StatusUnauthorized,
		},
		{
			name: "Error/BodyTooLarge",

			authorization: valid,
			maxBodySize:   int64(len(body) - 1),

			expectStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name: "Error/UnreadableBody",

			authorization: valid,
			brokenBody:    true,

			expectStatus: http.StatusBadRequest,
		},
		{
			// A key the service could not serve is the server's fault, never the caller's.
			name: "Error/KeyUnavailable",

			reader:        unavailableAPIKeys{},
			authorization: valid,

			expectStatus: http.StatusInternalServerError,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			reader := testCase.reader
			if reader == nil {
				reader = servicejsonkeystest.APIKeys{key}
			}

			verifier, err := servicejsonkeys.NewAPIKeyVerifier(reader, purpose)
			require.NoError(t, err)

			// The handler reads the body the gate checked, and the key that authenticated the request.
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received, err := io.ReadAll(r.Body)
				if err != nil || string(received) != body {
					w.WriteHeader(http.StatusInternalServerError)

					return
				}

				keyID, _ := servicejsonkeys.RequestAPIKey(r.Context())
				w.Header().Set(keyHeader, keyID)
				w.WriteHeader(http.StatusOK)
			})

			request := httptest.NewRequestWithContext(
				t.Context(), http.MethodPost, "/v1/plugin/version", strings.NewReader(body),
			)
			if testCase.authorization != "" {
				request.Header.Set("Authorization", testCase.authorization)
			}

			recorder := httptest.NewRecorder()
			if testCase.maxBodySize > 0 {
				request.Body = http.MaxBytesReader(recorder, request.Body, testCase.maxBodySize)
			}

			if testCase.brokenBody {
				request.Body = io.NopCloser(iotest.ErrReader(errors.New("foo")))
			}

			handed := request.Body

			gate := servicejsonkeys.NewAPIKeyGate(verifier, testCase.config, configtest.Logger)
			gate(next).ServeHTTP(recorder, request)

			// A handler reads the body of the request it is handed, and changes nothing of that request.
			require.Equal(t, handed, request.Body)

			require.Equal(t, testCase.expectStatus, recorder.Code)
			require.Equal(t, testCase.expectKey, recorder.Header().Get(keyHeader))

			// Every refused token reads alike, so the answer never says which check failed.
			if testCase.expectStatus == http.StatusUnauthorized {
				require.Equal(t, "Bearer", recorder.Header().Get("WWW-Authenticate"))
				require.Equal(t, http.StatusText(http.StatusUnauthorized)+"\n", recorder.Body.String())
			}
		})
	}
}

func TestNewAPIKeyHandler(t *testing.T) {
	t.Parallel()

	const (
		purpose = servicejsonkeys.APIKeyPurposePublishNarrativeEnginePlugin
		// permission is the permission of the route under test.
		permission = "narrative:plugin:publish"
		// otherPermission is another permission the purpose grants.
		otherPermission = "narrative:plugin:translate"
		body            = `{"plugin":"scenes-composer","version":"1.0.0"}`
		// keyHeader and issuedAtHeader are where the test handler writes what the gate authenticated.
		keyHeader      = "X-Test-Key"
		issuedAtHeader = "X-Test-Issued-At"
	)

	permissions := servicejsonkeys.APIKeyPermissions{APIKeys: map[string]servicejsonkeys.APIKeyGrant{
		purpose:         {Permissions: []string{permission, otherPermission}},
		"read-registry": {Permissions: []string{"narrative:plugin:read"}},
	}}

	key := servicejsonkeystest.NewAPIKey(t, purpose)
	// reader is a key of a purpose the section lists, without the permission of the route.
	reader := servicejsonkeystest.NewAPIKey(t, "read-registry")
	// outsider is a key of a purpose the section omits.
	outsider := servicejsonkeystest.NewAPIKey(t, "unlisted-purpose")

	// The token was signed a minute ago, so the handler reads its own "iat", not the time it runs.
	issuedAt := time.Now().Add(-time.Minute).Unix()

	// sign returns a request token of signer for the body, scoped to scope unless it is empty.
	sign := func(signer *servicejsonkeystest.APIKey, scope string) string {
		claims := signer.RequestClaims([]byte(body))
		claims["iat"] = issuedAt
		claims["exp"] = issuedAt + int64(servicejsonkeys.APIKeyRequestLifetime.Seconds())

		if scope != "" {
			claims["scope"] = scope
		}

		return "Bearer " + signer.Sign(t, servicejsonkeystest.TypRequestToken, claims)
	}

	testCases := []struct {
		name string

		config        servicejsonkeys.APIKeyGateConfig
		authorization string
		// routePermissions are the permissions the route is mounted with.
		routePermissions []string

		expectStatus int
		// expectChallenge is the WWW-Authenticate challenge of a refusal.
		expectChallenge string
		// expectKey is the ID of the key the handler finds in its context.
		expectKey string
	}{
		{
			name: "Success",

			authorization:    sign(key, permission),
			routePermissions: []string{permission},

			expectStatus: http.StatusOK,
			expectKey:    key.ID,
		},
		{
			// A route that takes several permissions admits a token scoped to any of them.
			name: "Success/OneOfTheRoutePermissions",

			authorization:    sign(key, permission),
			routePermissions: []string{"narrative:plugin:read", permission},

			expectStatus: http.StatusOK,
			expectKey:    key.ID,
		},
		{
			// A local stack whose callers hold no key lets them in, unauthenticated.
			name: "Success/TokenOptional",

			config:           servicejsonkeys.APIKeyGateConfig{TokenOptional: true},
			routePermissions: []string{permission},

			expectStatus: http.StatusOK,
		},
		{
			name: "Error/NoToken",

			routePermissions: []string{permission},

			expectStatus:    http.StatusUnauthorized,
			expectChallenge: "Bearer",
		},
		{
			// The token is scoped to another permission, which the purpose grants too.
			name: "Error/OtherScope",

			authorization:    sign(key, otherPermission),
			routePermissions: []string{permission},

			expectStatus:    http.StatusUnauthorized,
			expectChallenge: "Bearer",
		},
		{
			name: "Error/NoScope",

			authorization:    sign(key, ""),
			routePermissions: []string{permission},

			expectStatus:    http.StatusUnauthorized,
			expectChallenge: "Bearer",
		},
		{
			// The key verifies, and its purpose does not grant the permission of the route.
			name: "Error/PurposeLacksPermission",

			authorization:    sign(reader, permission),
			routePermissions: []string{permission},

			expectStatus:    http.StatusForbidden,
			expectChallenge: `Bearer error="insufficient_scope"`,
		},
		{
			// A purpose the section omits authenticates nothing.
			name: "Error/PurposeOutsideSection",

			authorization:    sign(outsider, permission),
			routePermissions: []string{permission},

			expectStatus:    http.StatusUnauthorized,
			expectChallenge: "Bearer",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			withAPIKey, err := servicejsonkeys.NewAPIKeyHandler(
				servicejsonkeystest.APIKeys{key, reader, outsider}, permissions, testCase.config, configtest.Logger,
			)
			require.NoError(t, err)

			// The handler writes the key that authenticated the request, and when its token was signed.
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				keyID, _ := servicejsonkeys.RequestAPIKey(r.Context())
				w.Header().Set(keyHeader, keyID)

				signedAt, signed := servicejsonkeys.RequestTokenIssuedAt(r.Context())
				if signed {
					w.Header().Set(issuedAtHeader, strconv.FormatInt(signedAt.Unix(), 10))
				}

				w.WriteHeader(http.StatusOK)
			})

			router := chi.NewRouter()
			withAPIKey(router, testCase.routePermissions...).Post("/v1/plugin/version", next)

			request := httptest.NewRequestWithContext(
				t.Context(), http.MethodPost, "/v1/plugin/version", strings.NewReader(body),
			)
			if testCase.authorization != "" {
				request.Header.Set("Authorization", testCase.authorization)
			}

			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			require.Equal(t, testCase.expectStatus, recorder.Code)
			require.Equal(t, testCase.expectChallenge, recorder.Header().Get("WWW-Authenticate"))
			require.Equal(t, testCase.expectKey, recorder.Header().Get(keyHeader))

			if testCase.expectKey != "" {
				require.Equal(t, strconv.FormatInt(issuedAt, 10), recorder.Header().Get(issuedAtHeader))
			}

			// Every refused token reads alike, so the answer never says which check failed.
			if testCase.expectStatus == http.StatusUnauthorized {
				require.Equal(t, http.StatusText(http.StatusUnauthorized)+"\n", recorder.Body.String())
			}
		})
	}

	t.Run("Error/NoPurpose", func(t *testing.T) {
		t.Parallel()

		_, err := servicejsonkeys.NewAPIKeyHandler(
			servicejsonkeystest.APIKeys{key}, servicejsonkeys.APIKeyPermissions{}, servicejsonkeys.APIKeyGateConfig{},
			configtest.Logger,
		)
		require.ErrorIs(t, err, tokens.ErrPurposeRequired)
	})

	// A route no token passes is a wiring mistake, which fails at registration.
	t.Run("Error/RouteWithoutPermission", func(t *testing.T) {
		t.Parallel()

		withAPIKey, err := servicejsonkeys.NewAPIKeyHandler(
			servicejsonkeystest.APIKeys{key}, permissions, servicejsonkeys.APIKeyGateConfig{}, configtest.Logger,
		)
		require.NoError(t, err)

		require.Panics(t, func() { withAPIKey(chi.NewRouter()) })
	})
}

func TestAPIKeyPermissions(t *testing.T) {
	t.Parallel()

	// file is the permissions file the package docs show.
	file := []byte(`roles:
  "auth:user":
    priority: 1
    permissions:
      - "narrative:plugin:read"
apiKeys:
  "publish-narrative-engine-plugin":
    permissions:
      - "narrative:plugin:publish"
`)

	// Role and UserPermissions read the roles as the authentication service does. This module
	// cannot import that service, which depends on it.
	type Role struct {
		Inherits    []string `yaml:"inherits"`
		Permissions []string `yaml:"permissions"`
		Priority    int      `yaml:"priority"`
	}

	type UserPermissions struct {
		Roles map[string]Role `yaml:"roles"`
	}

	// Permissions is the struct the package docs show, which reads the file once.
	type Permissions struct {
		UserPermissions                   `yaml:",inline"`
		servicejsonkeys.APIKeyPermissions `yaml:",inline"`
	}

	// decode decodes the file as strictly as the engine does.
	decode := func(dst any) error {
		return yaml.UnmarshalWithOptions(file, dst, yaml.DisallowUnknownField())
	}

	t.Run("Success", func(t *testing.T) {
		t.Parallel()

		var permissions Permissions
		require.NoError(t, decode(&permissions))
		require.Equal(t, Permissions{
			Roles: map[string]Role{
				"auth:user": {Priority: 1, Permissions: []string{"narrative:plugin:read"}},
			},
			APIKeys: map[string]servicejsonkeys.APIKeyGrant{
				"publish-narrative-engine-plugin": {Permissions: []string{"narrative:plugin:publish"}},
			},
		}, permissions)
	})

	// Alone, the section refuses the roles beside it.
	t.Run("Error/SectionAlone", func(t *testing.T) {
		t.Parallel()

		var permissions servicejsonkeys.APIKeyPermissions
		require.ErrorContains(t, decode(&permissions), `unknown field "roles"`)
	})
}

// handedByAPIKeyGate serves a request through a gate that knows key and admits a request without a
// token, and returns the request the gate hands its handler. The request carries a token key signed
// when signed is set, and the IP of its visitor either way.
func handedByAPIKeyGate(t *testing.T, key *servicejsonkeystest.APIKey, signed bool) *http.Request {
	t.Helper()

	const (
		body       = `{"plugin":"scenes-composer","version":"1.0.0"}`
		permission = "narrative:plugin:publish"
	)

	permissions := servicejsonkeys.APIKeyPermissions{APIKeys: map[string]servicejsonkeys.APIKeyGrant{
		key.Purpose: {Permissions: []string{permission}},
	}}

	withAPIKey, err := servicejsonkeys.NewAPIKeyHandler(
		servicejsonkeystest.APIKeys{key}, permissions, servicejsonkeys.APIKeyGateConfig{TokenOptional: true},
		configtest.Logger,
	)
	require.NoError(t, err)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/plugin/version", strings.NewReader(body))
	if signed {
		claims := key.RequestClaims([]byte(body))
		claims["scope"] = permission
		request.Header.Set("Authorization", "Bearer "+key.Sign(t, servicejsonkeystest.TypRequestToken, claims))
	}

	var handed *http.Request

	router := chi.NewRouter()
	withAPIKey(router, permission).Post("/v1/plugin/version", func(_ http.ResponseWriter, r *http.Request) { handed = r })

	middleware.ClientIPFromRemoteAddr(router).ServeHTTP(httptest.NewRecorder(), request)
	require.NotNil(t, handed, "the gate refused the request")

	return handed
}

func TestAPIKeyKey(t *testing.T) {
	t.Parallel()

	key := servicejsonkeystest.NewAPIKey(t, servicejsonkeys.APIKeyPurposePublishNarrativeEnginePlugin)

	testCases := []struct {
		name string

		signed bool

		// expect returns the key the request the gate handed on counts under.
		expect func(handed *http.Request) (string, error)
	}{
		{
			name: "Success",

			signed: true,

			expect: func(*http.Request) (string, error) { return "apikey:" + key.ID, nil },
		},
		{
			// A request the gate admitted without a key counts as its visitor.
			name: "Success/NoToken",

			expect: httpf.VisitorKey,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			handed := handedByAPIKeyGate(t, key, testCase.signed)

			expect, err := testCase.expect(handed)
			require.NoError(t, err)

			got, err := servicejsonkeys.APIKeyKey(handed)
			require.NoError(t, err)
			require.Equal(t, expect, got)
		})
	}
}

func TestSignedByAPIKey(t *testing.T) {
	t.Parallel()

	key := servicejsonkeystest.NewAPIKey(t, servicejsonkeys.APIKeyPurposePublishNarrativeEnginePlugin)

	testCases := []struct {
		name string

		signed bool
	}{
		{
			name: "Success",

			signed: true,
		},
		{
			// A gate with TokenOptional admits the request without a key.
			name: "Success/NoToken",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			handed := handedByAPIKeyGate(t, key, testCase.signed)

			require.Equal(t, testCase.signed, servicejsonkeys.SignedByAPIKey(handed))
		})
	}
}
