// Package servicejsonkeys provides a gRPC client for the JSON Keys service.
//
// # How the service works
//
// The JSON Keys service is a centralized key manager. Services register named usages, each with
// its own signing algorithm, key rotation schedule and token parameters. The service holds all
// private keys and signs on behalf of callers, so private key material never leaves the server.
// Any service with access to the public keys can verify tokens locally.
//
// # Tokens and claims
//
// Tokens issued by this service are compact JWTs: three base64url-encoded segments
// (header, payload, signature) joined by dots, as defined by RFC 7519. The payload is a
// JSON object carrying the caller-supplied claims wrapped in the standard JWT claim
// envelope added by the service. Claims can be any JSON-serializable value.
//
// # Using this package
//
// [NewClient] dials the service, and [NewClaimsVerifier] builds per-usage public-key sources
// on top of it. A source fetches its keys on first use and caches them, so token verification
// needs no network call per token:
//
//	c, err := servicejsonkeys.NewClient("host:port", grpc.WithTransportCredentials(...))
//	if err != nil { ... }
//	defer c.Close()
//
//	// Verify a token locally; MyClaims must match the claims type used when signing for KeyUsageAuth.
//	verifier, err := servicejsonkeys.NewClaimsVerifier[MyClaims](c)
//	if err != nil { ... }
//	claims, err := verifier.VerifyClaims(ctx, &servicejsonkeys.VerifyClaimsRequest{
//	    Usage:       servicejsonkeys.KeyUsageAuth,
//	    AccessToken: tokenString, // compact JWT string
//	})
//
// # API keys
//
// An API key is an Ed25519 key pair made for one purpose, whose private half its owner alone holds.
// The service serves the public half by ID, and [NewAPIKeyVerifier] verifies what a key signed: a
// request token, which authenticates one request, and a proof, which stays with the entry the
// request creates.
//
// A service lists what each purpose grants in its permissions file, in a section apiKeys next to
// the roles of its users:
//
//	roles:
//	  "auth:user":
//	    priority: 1
//	    permissions:
//	      - "narrative:plugin:read"
//	apiKeys:
//	  "publish-narrative-engine-plugin":
//	    permissions:
//	      - "narrative:plugin:publish"
//
// [APIKeyPermissions] reads the section apiKeys, and the authentication service's Permissions the
// roles. A strict decoder refuses in each type the section of the other, so a service reads the
// file once, into one struct that inlines both:
//
//	type Permissions struct {
//		serviceauthentication.Permissions `yaml:",inline"`
//		servicejsonkeys.APIKeyPermissions `yaml:",inline"`
//	}
//
// [NewAPIKeyHandler] gates each route by a permission, as the authentication service's gate does
// for users. A request token names in "scope" the permission it uses, and passes on the routes of
// that permission alone:
//
//	withAPIKey, err := servicejsonkeys.NewAPIKeyHandler(
//		c, permissions.APIKeyPermissions, servicejsonkeys.APIKeyGateConfig{}, logger,
//	)
//	if err != nil { ... }
//	withAPIKey(router, "narrative:plugin:publish").Post("/v1/plugin/version", handler)
//
// A handler reads the ID of the key with [RequestAPIKey], and the "iat" of its token with
// [RequestTokenIssuedAt], so a write unsafe to repeat refuses a token no newer than its last one.
//
// A rate limit mounted after the gate counts per key with [APIKeyKey], for golib's httpf.Limits.By:
//
//	perKey := limits.By(rate, servicejsonkeys.APIKeyKey)
//	withAPIKey(router, "narrative:plugin:publish").With(perKey).Post("/v1/plugin/version", handler)
//
// Package servicejsonkeystest makes API keys for the tests of a consumer.
package servicejsonkeys
