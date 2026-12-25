// SPDX-License-Identifier: AGPL-3.0-or-later

// Package api wires together the sqi-server HTTP surface: the chi router,
// standard middleware stack, and all route groups.
//
// # Router layout
//
//	GET /healthz — liveness probe
//	GET /readyz — readiness probe
//	GET /metrics — Prometheus scrape endpoint
//	GET /debug/pprof/* — Go runtime profiling (gated by config)
//	/api/v1/* — REST API
//	GET /api/v1/ws — WebSocket upgrade
//	GET /api/v1/openapi.yaml — OpenAPI 3.1 spec
//	/* — embedded SPA + static assets
//
// # Middleware stack (outermost → innermost)
//
//  1. chi Recoverer          — catches panics, returns 500, logs stack trace
//  2. go-chi/cors            — CORS preflight + headers (origins from Config)
//  3. chi RequestID          — sets X-Request-ID; chi's version generates a
//     UUID when the header is absent
//  4. chi Compress           — gzip response bodies for clients that accept it
//  5. middleware.RequestLogger — structured slog request logging
//  6. middleware.RequestMetrics — Prometheus HTTP metrics
//
// # /api/v1 sub-router middleware
//
//  7. middleware.APIVersion("1") — sets X-API-Version: 1 on every API response.
//     To mark individual endpoints as deprecated, wrap their handler with
//     middleware.Deprecated.
//
// The structured-logging and metrics middleware are mounted on this router, so
// every HTTP and WebSocket request is logged and counted.
package api

import (
	"context"
	"log/slog"
	"net/http"
	httppprof "net/http/pprof"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"

	"github.com/uberware/sqi/internal/auth"
	"github.com/uberware/sqi/internal/auth/ldap"
	"github.com/uberware/sqi/internal/auth/oidc"
	"github.com/uberware/sqi/internal/auth/policy"
	"github.com/uberware/sqi/internal/health"
	"github.com/uberware/sqi/internal/metrics"
	"github.com/uberware/sqi/internal/middleware"
	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/ui"
	"github.com/uberware/sqi/internal/version"
	"github.com/uberware/sqi/internal/ws"
)

// Config holds HTTP-layer configuration for [NewRouter].
type Config struct {
	// CORSOrigins is the list of origins the CORS middleware allows.
	// Use ["*"] to permit all origins (suitable for local/dev deployments).
	// Defaults to ["*"] when empty.
	CORSOrigins []string

	// EnablePprof registers Go runtime profiling endpoints at /debug/pprof/
	// when true. Do not enable it on servers exposed to untrusted networks.
	EnablePprof bool

	// DisableRateLimit turns off per-IP rate limiting when true.
	// Use in tests and benchmarks where the loopback address would cause all
	// concurrent requests to share one bucket and trigger 429s.
	DisableRateLimit bool

	// AuthEnabled reflects config.AuthConfig.Enabled. When true, the session
	// cookie is in play and this router activates the browser-security
	// surface it requires: CORS AllowCredentials, the Origin-based CSRF guard
	// on the authenticated route group, and WebSocket Origin enforcement
	// (OriginPatterns instead of InsecureSkipVerify). When false, none of
	// the three is active.
	AuthEnabled bool

	// ValidateJobOwner mirrors config.AuthConfig.ValidateJobOwner: when true,
	// a submit-as owner override on POST /jobs and POST /products/{name}/jobs
	// must name a known user, else 400. Default true.
	ValidateJobOwner bool

	// ExprSubmissionDeadline mirrors config.OpenJDConfig.ExprSubmissionDeadline:
	// how long the OpenJD expression checker may work on one submission before
	// this server gives up and answers 503 (the wall-clock backstop). The
	// submission handlers turn it into an absolute instant per request.
	//
	// The zero value means no backstop.
	ExprSubmissionDeadline time.Duration

	// ExprLimits mirrors the operator's four openjd.expr_* settings, for the
	// routes that validate an OpenJD template without going through the
	// Submitter: POST/PUT /api/v1/products (a client-supplied body) and
	// GET /api/v1/presets/{name} + POST /api/v1/presets/{name}/install (a
	// sha256-pinned body from the operator's index). Every other submission
	// path reads these off the Submitter built at boot.
	//
	// The worker and capacity-group routes also judge each worker against
	// these limits for expr_withheld_reason, with the same comparison the
	// scheduler dispatches by ([openjd.WorkerExprShortfall]). So this must be
	// the scheduler's limits too: a different value here would show a verdict
	// the scheduler does not act on.
	//
	// The zero value means openjd's defaults.
	//
	// Leave [openjd.ExprLimits.Deadline] unset on this field. A Config is built
	// once per server, so a deadline stored here would be one absolute instant
	// that every later request is measured against, and every request would be
	// refused once it passed. [openjd.ValidateWithBudget] overwrites the field
	// from ValidateOptions.Deadline, and both handlers that read this field
	// turn ExprSubmissionDeadline into an instant per request.
	ExprLimits openjd.ExprLimits

	// HA is set on a server in a high-availability group: GET /leaderz is
	// mounted, and while the server is a standby every route other than the
	// probes and /metrics answers 503 naming the leader. Nil, as without HA,
	// mounts no /leaderz (404) and gates nothing.
	HA *HAGate
}

// HAGate is how the router asks a server in a high-availability group for
// its role, on every request.
type HAGate struct {
	// IsLeader reports whether this server currently leads.
	IsLeader func() bool
	// LeaderName names the server leading, "" when none is known.
	LeaderName func() string
}

// Deps holds the application-layer dependencies injected into the REST
// handlers. All fields are required; a nil field will cause a panic when the
// corresponding endpoint is first called.
type Deps struct {
	// Store provides access to all persistent state (jobs, tasks, workers, …).
	Store store.Store

	// Submitter handles the full OpenJD parse → validate → persist pipeline
	// used by POST /api/v1/jobs. Production always supplies an
	// *openjd.Submitter; it is typed as the interface so a test can substitute
	// a recording stub — see [JobSubmitter] for why that matters.
	Submitter JobSubmitter

	// Scheduler is the running scheduler instance, called by the job, task,
	// worker, queue and product routes that cancel, retry or wake work. May
	// be nil: a route that needs it to do its work (cancel, retry, deleting
	// an active job) then answers 503 and changes nothing, and a route that
	// only uses it to act sooner (a queue wake, reconciling a resumed or
	// dependent job) skips the call.
	Scheduler *scheduler.Scheduler

	// Hub is the WebSocket fan-out hub used by the /api/v1/ws handler.
	// May be nil in tests that do not exercise WebSocket push;
	// the handler then accepts subscriptions without delivering any pushes.
	Hub *ws.Hub

	// DiagReader exposes the in-memory diagnostic log buffer to
	// GET /api/v1/diagnostics/logs. It is nil-tolerant: when nil (diagnostics
	// disabled) the endpoint responds with 503.
	DiagReader DiagReader

	// Products is the product catalog (built-ins + stored), used by the
	// /api/v1/products endpoints. Required for product routes.
	Products *product.Catalog

	// PresetLib is the community preset library client used by the
	// /api/v1/presets endpoints. Nil-tolerant: when nil or unconfigured the
	// endpoints respond 503.
	PresetLib PresetLibrary

	// Servers describes this server and its high-availability group for
	// GET /api/v1/servers. The zero value is acceptable: the endpoint then
	// reports one server with no identity, as a farm without HA does.
	Servers ServersConfig

	// Version is the server build metadata reported by GET /api/v1/version.
	// The zero value is acceptable (fields default to empty strings).
	Version version.Info

	// Auth authenticates each REST request and the WebSocket upgrade. Nil is
	// treated as auth.Anonymous() (auth disabled): every request is the
	// anonymous superuser principal and behavior is unchanged.
	Auth auth.Authenticator

	// SessionTTL is the absolute lifetime of sessions minted by
	// POST /api/v1/auth/login. Mirrors config.AuthConfig.Session.TTL.
	SessionTTL time.Duration

	// CookieName is the session cookie name set by login and cleared by
	// logout. Mirrors config.AuthConfig.Session.CookieName; must match the
	// name the Auth authenticator (e.g. session.Authenticator) reads.
	CookieName string

	// CookieSecure controls the session cookie's Secure attribute: "auto"
	// (Secure when the request is TLS or carries X-Forwarded-Proto: https),
	// "true", or "false". Mirrors config.AuthConfig.Session.CookieSecure.
	CookieSecure string

	// LDAPVerifier authenticates accounts whose AuthSource is
	// store.AuthSourceLDAP. Nil when directory auth is disabled, in which
	// case only local accounts can log in.
	LDAPVerifier ldap.Verifier

	// LDAPConfig supplies the role mapping and role-source mode. Only read
	// when LDAPVerifier is non-nil.
	LDAPConfig ldap.Config

	// OIDCProvider authenticates SSO logins. Nil when SSO is disabled, in
	// which case the /auth/oidc/* routes are not registered at all.
	OIDCProvider oidc.Provider

	// OIDCConfig supplies claim names, role mapping, and the reauth/logout
	// modes. Only read when OIDCProvider is non-nil.
	OIDCConfig oidc.Config

	// OIDCStateKey signs the per-login state cookie. Generated per boot by
	// the server, never persisted: a restart invalidating in-flight logins is
	// cheaper than a key to configure, distribute, and rotate. Only read when
	// OIDCProvider is non-nil.
	OIDCStateKey []byte

	// NATSAuthEnabled mirrors config.NATSAuthConfig.Enabled: the broker
	// requires a per-worker nkey credential. POST /api/v1/workers/enroll is
	// mounted only when this and NATSAuthEnrollmentEndpointEnabled are both
	// true: with broker auth off there is no credential for it to issue, and
	// an operator who wants no self-service enrollment surface can turn
	// EnrollmentEndpointEnabled off independently.
	NATSAuthEnabled bool

	// NATSAuthEnrollmentEndpointEnabled mirrors
	// config.NATSAuthConfig.EnrollmentEndpointEnabled. See NATSAuthEnabled.
	NATSAuthEnrollmentEndpointEnabled bool

	// JoinTokenTTL is how long a join token minted by
	// POST /api/v1/workers/join-tokens remains valid. Mirrors
	// config.NATSAuthConfig.JoinTokenTTL, which is bounds-checked at config
	// load; this handler does not re-validate it.
	JoinTokenTTL time.Duration

	// JoinTokenSingleUse consumes a join token on its first successful
	// enrollment, rejecting a second attempt with the same token. Mirrors
	// config.NATSAuthConfig.JoinTokenSingleUse.
	JoinTokenSingleUse bool

	// WorkerRevoker handles DELETE /api/v1/workers/{id}/credential. Required
	// on any router that mounts REST resource routes — that route is always
	// registered, regardless of NATSAuthEnabled, so a nil value panics the
	// first time it is called. Production supplies *server.Server, which
	// revokes in the store and then disconnects the worker from the broker;
	// this package depends only on the [WorkerRevoker] interface, never on
	// internal/bus or internal/server.
	WorkerRevoker WorkerRevoker

	// CapacityStatus supplies each capacity group's last evaluation for the
	// /api/v1/capacity-groups endpoints. Nil-tolerant: with none, every
	// group's status is null. Production supplies the scheduler.
	CapacityStatus CapacityStatusReader

	// CapacityProviderNames are the script capacity providers the server's
	// configuration defines (capacity.providers), by bare name: "aws" here is
	// what a group names as "script:aws". Only the names reach the API; a
	// provider's command, environment and timeout never do. A group may name
	// only a configured script provider, and GET /capacity-providers lists
	// them. Nil means none.
	CapacityProviderNames []string
}

// resolveCORSOrigins returns the CORS allow-list to configure, dropping the
// wildcard when auth is enabled.
//
// AllowCredentials with a wildcard origin is an invalid CORS configuration
// (browsers reject it) and, if honored, would let any origin ride the session
// cookie. The wildcard is dropped and credentials stay enabled.
//
// Two situations reach that drop, and they log at different levels:
//
//   - No origins configured. This is the default: the embedded web UI is
//     same-origin and unaffected, and only a browser client served from a
//     different origin needs anything set. Logged at info.
//   - "*" configured explicitly. The operator asked for something that cannot
//     work with credentials, so it is logged as a warning.
func resolveCORSOrigins(cfg Config, logger *slog.Logger) []string {
	origins := cfg.CORSOrigins
	defaulted := len(origins) == 0
	if defaulted {
		origins = []string{"*"}
	}
	if !cfg.AuthEnabled || !slices.Contains(origins, "*") {
		return origins
	}

	if defaulted {
		logger.InfoContext(
			context.Background(),
			"cors: auth is enabled and no CORS origins are configured; serving "+
				"same-origin requests only, which is all the built-in web UI needs. "+
				"A browser client served from another origin must be named via "+
				"http.cors_origins / SQI_HTTP_CORS_ORIGINS / --http-cors-origins",
		)
	} else {
		logger.WarnContext(
			context.Background(),
			"cors: auth is enabled but CORS origins include \"*\"; dropping the wildcard, "+
				"because a wildcard origin cannot carry credentials and would let any "+
				"site ride the session cookie. Name the real origins explicitly via "+
				"http.cors_origins / SQI_HTTP_CORS_ORIGINS / --http-cors-origins",
		)
	}
	return slices.DeleteFunc(slices.Clone(origins), func(o string) bool { return o == "*" })
}

// The probe paths [MountProbes] mounts.
const (
	pathHealthz = "/healthz"
	pathReadyz  = "/readyz"
	pathLeaderz = "/leaderz"
	pathMetrics = "/metrics"
)

// ProbePaths are the paths [MountProbes] mounts: the probes a supervisor or
// load balancer reads, and /metrics. A standby serves exactly these
// ([middleware.Standby]) and answers everything else 503.
var ProbePaths = []string{pathHealthz, pathReadyz, pathLeaderz, pathMetrics}

// ProbeRouter is what [MountProbes] mounts on. A [chi.Router] is one; Get
// registers a GET-only route, Handle one for every method.
type ProbeRouter interface {
	Get(pattern string, h http.HandlerFunc)
	Handle(pattern string, h http.Handler)
}

// MountProbes mounts the probes and /metrics ([ProbePaths]) on r. /leaderz is
// the leader probe of a server in a high-availability group (haGroup); outside
// one it is mounted as a 404, so the web UI's catch-all cannot answer it 200:
// a load balancer pointed at /leaderz of a server outside a group must not
// take it for a leader.
func MountProbes(r ProbeRouter, haGroup bool, hr *health.Registry, m *metrics.Metrics) {
	r.Get(pathHealthz, hr.LivenessHandler().ServeHTTP)
	r.Get(pathReadyz, hr.ReadinessHandler().ServeHTTP)
	if haGroup {
		r.Get(pathLeaderz, hr.LeaderHandler().ServeHTTP)
	} else {
		r.Get(pathLeaderz, http.NotFound)
	}
	r.Handle(pathMetrics, m.Handler())
}

// mountObservability mounts the probes and /metrics ([MountProbes]) and, when
// enabled, the pprof endpoints.
func mountObservability(r chi.Router, cfg Config, logger *slog.Logger, m *metrics.Metrics, hr *health.Registry) {
	MountProbes(r, cfg.HA != nil, hr, m)

	if cfg.EnablePprof {
		logger.WarnContext(
			context.Background(),
			"pprof: profiling endpoints enabled; do not expose to untrusted networks",
			slog.String("prefix", "/debug/pprof/"),
		)
		r.HandleFunc("/debug/pprof/", httppprof.Index)
		r.HandleFunc("/debug/pprof/cmdline", httppprof.Cmdline)
		r.HandleFunc("/debug/pprof/profile", httppprof.Profile)
		r.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
		r.HandleFunc("/debug/pprof/trace", httppprof.Trace)
		r.Handle("/debug/pprof/goroutine", httppprof.Handler("goroutine"))
		r.Handle("/debug/pprof/heap", httppprof.Handler("heap"))
		r.Handle("/debug/pprof/allocs", httppprof.Handler("allocs"))
		r.Handle("/debug/pprof/block", httppprof.Handler("block"))
		r.Handle("/debug/pprof/mutex", httppprof.Handler("mutex"))
		r.Handle("/debug/pprof/threadcreate", httppprof.Handler("threadcreate"))
	}
}

// schedulerHooks is what the job, task, worker and queue handlers call the
// scheduler with.
type schedulerHooks interface {
	jobCanceler
	taskCanceler
	workerWaker
	workerRetrier
	queueWaker
	taskMemoryReader
}

// schedulerHooksOf returns sched as the handlers' scheduler hooks, or nil when
// no scheduler is wired. A typed-nil *scheduler.Scheduler stored in the
// interface is not itself nil, so the handler's nil check would pass and the
// call would panic.
func schedulerHooksOf(sched *scheduler.Scheduler) schedulerHooks {
	if sched == nil {
		return nil
	}
	return sched
}

// NewRouter builds and returns the chi router that serves the full sqi-server
// HTTP surface. The returned router is ready to be handed to http.Server.
//
// Pass a [Deps] value carrying every application-layer dependency the
// handlers need; optional ones (Hub, Scheduler, Products) may be nil.
func NewRouter(cfg Config, deps Deps, logger *slog.Logger, m *metrics.Metrics, hr *health.Registry) chi.Router {
	origins := resolveCORSOrigins(cfg, logger)

	r := chi.NewRouter()

	// ── Middleware stack ──────────────────────────────────────────────────────

	// 1. Recover from panics before any other middleware runs.
	r.Use(chimiddleware.Recoverer)

	corsOpts := cors.Options{
		AllowedOrigins: origins,
		AllowedMethods: []string{
			"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD",
		},
		AllowedHeaders: []string{
			"Accept",
			"Authorization",
			"Content-Type",
			"X-Request-ID",
		},
		ExposedHeaders: []string{
			"X-Request-ID",
			"X-API-Version",
		},
		// Credentials (the session cookie) are only meaningful once auth is
		// enabled: the browser must be told to send and accept the cookie
		// cross-origin. AllowedOrigins never contains "*" here (see
		// resolveCORSOrigins).
		AllowCredentials: cfg.AuthEnabled,
		MaxAge:           300, // seconds to cache preflight response
	}
	if cfg.AuthEnabled && len(origins) == 0 {
		// go-chi/cors treats a nil or empty AllowedOrigins as "allow every
		// origin" (see its New()), the opposite of what an empty list means
		// here: no cross-origin browser access. AllowOriginFunc overrides
		// that default so the wildcard drop denies cross-origin access.
		corsOpts.AllowOriginFunc = func(*http.Request, string) bool { return false }
	}

	// 2. CORS runs before any handler writes a response so preflight
	//    OPTIONS requests are handled and headers are injected.
	r.Use(cors.Handler(corsOpts))

	// 3. Request ID: chi generates a UUID v4 and writes it into the request
	//    header when X-Request-ID is absent. RequestLogger (step 5) reads the
	//    header, so it sees a populated ID whether the client supplied one or
	//    chi generated it. chi also stores the ID in the context under
	//    chimiddleware.RequestIDKey; middleware.RequestIDFromContext uses a
	//    separate key populated by RequestLogger, and both return the same
	//    value.
	r.Use(chimiddleware.RequestID)

	// 4. Gzip compression for clients that send Accept-Encoding: gzip.
	//    Level 5 balances CPU overhead against compression ratio.
	r.Use(chimiddleware.Compress(5))

	// 5. Structured request logging.
	r.Use(middleware.RequestLogger(logger))

	// 6. Prometheus HTTP metrics.
	r.Use(middleware.RequestMetrics(m))

	// HA standby gate, in a high-availability group only: a standby serves
	// the probes and its metrics and answers everything else 503. After
	// logging and metrics, so a gated request is still logged and counted.
	if cfg.HA != nil {
		r.Use(middleware.Standby(cfg.HA.IsLeader, cfg.HA.LeaderName, ProbePaths))
	}

	// ── Observability routes ──────────────────────────────────────────────────

	mountObservability(r, cfg, logger, m, hr)

	// ── REST API ────────────────────────────────────────────────
	// Assigned only when non-nil: a typed-nil *ws.Hub stored in an interface
	// is not itself nil, so the handlers' nil checks would pass.
	var notifier ws.Notifier
	if deps.Hub != nil {
		notifier = deps.Hub
	}
	// Server-level retry defaults for effective-policy reporting; the zero
	// value when no scheduler is wired.
	var retryDefaults scheduler.RetryPolicy
	if deps.Scheduler != nil {
		retryDefaults = deps.Scheduler.RetryDefaults()
	}
	hooks := schedulerHooksOf(deps.Scheduler)
	jobs := newJobHandler(deps.Store, deps.Submitter, hooks, notifier, logger, retryDefaults,
		cfg.ValidateJobOwner, cfg.ExprSubmissionDeadline)
	tasks := newTaskHandler(deps.Store, hooks, logger)
	workers := newWorkerHandler(deps.Store, notifier, deps.WorkerRevoker, hooks, hooks, cfg.ExprLimits, logger)
	workers.memory = hooks
	farms := newFarmHandler(deps.Store, logger)
	queues := newQueueHandler(deps.Store, hooks, logger)
	storageLocs := newStorageLocationHandler(deps.Store, logger)
	computeLocs := newComputeLocationHandler(deps.Store, logger)
	usagePools := newUsagePoolHandler(deps.Store, logger)
	capacityGroups := newCapacityGroupHandler(deps.Store, deps.CapacityStatus, deps.NATSAuthEnabled, deps.CapacityProviderNames, cfg.ExprLimits, logger)
	products := productHandlerFor(cfg, deps, notifier, logger)
	labels := labelHandlerFor(deps, notifier, logger)
	presets := newPresetHandler(deps.PresetLib, deps.Products, deps.Store, logger,
		cfg.ExprLimits, cfg.ExprSubmissionDeadline, deps.Version.Version)
	diagnostics := newDiagnosticsHandler(deps.DiagReader, logger)
	servers := newServersHandler(deps.Store, deps.Servers, logger)
	versionH := newVersionHandler(deps.Version)
	authH := newAuthHandler(authHandlerDeps{
		Store:        deps.Store,
		Logger:       logger,
		TTL:          deps.SessionTTL,
		CookieName:   deps.CookieName,
		CookieSecure: deps.CookieSecure,
		LDAPVerifier: deps.LDAPVerifier,
		LDAPConfig:   deps.LDAPConfig,
		OIDCProvider: deps.OIDCProvider,
		OIDCConfig:   deps.OIDCConfig,
		OIDCStateKey: deps.OIDCStateKey,
	})
	if cfg.AuthEnabled {
		// Derive the argon2id dummy hash here rather than on the first login
		// that misses a username; see dummyHash.
		warmDummyHash()
	}
	usersH := newUsersHandler(deps.Store, logger, deps.LDAPConfig.RoleSource, deps.OIDCConfig.RoleSource)
	apiKeysH := newAPIKeysHandler(deps.Store, logger)
	workerEnroll := newWorkerEnrollHandler(deps.Store, deps.WorkerRevoker, logger, deps.JoinTokenSingleUse, deps.JoinTokenTTL)
	az := newAuthz(deps.Store, logger)

	wsH := newWSHandler(logger, deps.Hub, deps.Store, deps.Auth, wsOriginConfig{
		Enabled:        cfg.AuthEnabled,
		AllowedOrigins: origins,
	})

	r.Route("/api/v1", func(api chi.Router) {
		// 7. Versioning header: X-API-Version: 1 on every response.
		api.Use(middleware.APIVersion("1"))

		// 8. Per-IP token-bucket rate limiting (applies to REST and /ws):
		//    20 req/s sustained, burst of 40. Disabled via
		//    cfg.DisableRateLimit (tests and benchmarks).
		if !cfg.DisableRateLimit {
			api.Use(middleware.RateLimit(middleware.RateLimitConfig{
				RequestsPerSecond: 20,
				Burst:             40,
			}, logger))
		}

		// WebSocket upgrade: authenticated by its own handler because of how
		// the WebSocket carries its token, so it stays outside the
		// middleware.Auth group.
		api.Get("/ws", wsH.ServeHTTP)

		// OpenAPI spec: public, because it documents the auth scheme itself.
		api.Get("/openapi.yaml", serveOpenAPISpec)

		// Public: login mints the session cookie, so no principal exists yet
		// for middleware.Auth to check.
		api.Post("/auth/login", authH.login)

		// Also public, and always mounted: the login page asks which login
		// methods exist before the user has any credential. It is mounted
		// even when SSO is off because "no SSO configured" is the answer the
		// page needs; authproviders.go describes what it discloses.
		api.Get("/auth/providers", authH.authProviders)

		// Also public, and mounted only when SSO is configured: an
		// unconfigured deployment answers 404. Both are browser navigations
		// that redirect; oidclogin.go explains why they are GETs that
		// middleware.CSRF does not cover.
		// The state key is part of "configured": the signed state cookie is
		// the only CSRF defense these public routes have, and an empty key
		// produces a MAC anyone can compute, which would accept a forged
		// callback.
		if deps.OIDCProvider != nil && len(deps.OIDCStateKey) > 0 {
			api.Get("/auth/oidc/login", authH.oidcLogin)
			api.Get("/auth/oidc/callback", authH.oidcCallback)
		}

		// Public: the join token in the request body is the credential that
		// authorizes an enrollment, and a worker enrolling for the first time
		// has no session or API key.
		// Mounted only when broker authentication is on (otherwise there is
		// no credential for it to issue) and the operator has left the
		// enrollment endpoint enabled (some sites provision every credential
		// by hand via "sqi-server worker enroll").
		//
		// When not mounted, a request here answers 405 rather than 404:
		// "/workers/enroll" has the same two-segment shape as "/workers/{id}"
		// (GET and DELETE are always registered on that pattern, in the groups
		// below), so chi routes it there with id="enroll" and the path matches
		// a registered pattern, but not for POST. openapi.yaml documents 405.
		if deps.NATSAuthEnabled && deps.NATSAuthEnrollmentEndpointEnabled {
			api.Post("/workers/enroll", workerEnroll.enroll)
		}

		// REST resource routes, gated by the auth middleware.
		api.Group(func(rest chi.Router) {
			// CSRF runs before Auth: it checks only for the presence of the
			// session cookie (an ambient credential), whether or not
			// authentication succeeds. Mounted only when auth is enabled; with
			// no session cookie in play there is nothing to guard.
			if cfg.AuthEnabled {
				rest.Use(middleware.CSRF(middleware.CSRFConfig{
					CookieName:     deps.CookieName,
					AllowedOrigins: origins,
				}, logger))
			}
			rest.Use(middleware.Auth(deps.Auth, logger))

			// Permission-free (any authenticated principal).
			rest.Post("/auth/logout", authH.logout)
			rest.Get("/auth/me", authH.me)
			rest.Patch("/auth/me", authH.updateMe)
			rest.Put("/auth/password", authH.changePassword)
			rest.Get("/version", versionH.getVersion)

			// users.read / users.manage (admin only)
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.UsersRead))
				g.Get("/users", usersH.list)
				g.Get("/users/{id}", usersH.get)
			})
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.UsersManage))
				g.Post("/users", usersH.create)
				g.Patch("/users/{id}", usersH.update)
				g.Put("/users/{id}/password", usersH.setPassword)
				g.Delete("/users/{id}", usersH.delete)
			})

			// apikeys.self (all authenticated roles)
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.APIKeysSelf))
				g.Post("/api-keys", apiKeysH.create)
				g.Get("/api-keys", apiKeysH.list)
				g.Delete("/api-keys/{id}", apiKeysH.revoke)
			})

			// apikeys.admin (admin only) — anyone's keys, list and revoke only.
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.APIKeysAdmin))
				g.Get("/users/{id}/api-keys", apiKeysH.listForUser)
				g.Delete("/users/{id}/api-keys/{keyId}", apiKeysH.revokeForUser)
			})

			// jobs.read
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.JobsRead))
				// Collection route: scoped inside the handler via scopeFilter.
				g.Get("/jobs", jobs.listJobs)
				// Object routes: owner-enforced. The middleware is chosen by what
				// {id} names on each route — a job id or a task id.
				g.With(az.requireJobAccessByJobID()).Get("/jobs/{id}", jobs.getJob)
				g.With(az.requireJobAccessByJobID()).Get("/jobs/{id}/tasks", tasks.listJobTasks)
				g.With(az.requireJobAccessByTaskID()).Get("/tasks/{id}", tasks.getTask)
				g.With(az.requireJobAccessByTaskID()).Get("/tasks/{id}/logs", tasks.getTaskLogs)
				g.With(az.requireJobAccessByTaskID()).Get("/tasks/{id}/attempts", tasks.getTaskAttempts)
				// Labels are read wherever jobs are, so anyone who sees a
				// job can read the labels it carries.
				g.Get("/labels", labels.listLabels)
				g.Get("/labels/{id}", labels.getLabel)
			})
			// labels.manage
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.LabelsManage))
				g.Post("/labels", labels.createLabel)
				g.Patch("/labels/{id}", labels.updateLabel)
				g.Delete("/labels/{id}", labels.deleteLabel)
			})
			// jobs.write
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.JobsWrite))
				// Creation routes: no prior object; the owner is bound in the
				// handler (see submitidentity.go).
				g.Post("/jobs", jobs.submitJob)
				g.Post("/products/{name}/jobs", products.submitProductJob)
				// Object routes: owner-enforced, so a `user` cannot cancel
				// or modify another owner's job.
				g.With(az.requireJobAccessByJobID()).Patch("/jobs/{id}", jobs.patchJob)
				g.With(az.requireJobAccessByJobID()).Put("/jobs/{id}/note", jobs.putJobNote)
				g.With(az.requireJobAccessByJobID()).Put("/jobs/{id}/labels", jobs.putJobLabels)
				g.With(az.requireJobAccessByJobID()).Post("/jobs/{id}/cancel", jobs.cancelJob)
				g.With(az.requireJobAccessByJobID()).Post("/jobs/{id}/retry", jobs.retryJob)
				g.With(az.requireJobAccessByJobID()).Delete("/jobs/{id}", jobs.deleteJob)
				g.With(az.requireJobAccessByTaskID()).Post("/tasks/{id}/retry", tasks.retryTask)
				g.With(az.requireJobAccessByTaskID()).Post("/tasks/{id}/cancel", tasks.cancelTask)
			})

			// workers.read / workers.manage
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.WorkersRead))
				g.Get("/workers", workers.listWorkers)
				g.Get("/workers/{id}", workers.getWorker)
			})
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.WorkersManage))
				g.Post("/workers/{id}/disable", workers.disableWorker)
				g.Post("/workers/{id}/enable", workers.enableWorker)
				g.Post("/workers/{id}/retry-failed-tasks", workers.retryFailedTasks)
				g.Delete("/workers/{id}", workers.removeWorker)
			})

			// workers.enroll is separate from workers.manage: minting a join
			// token attaches arbitrary compute that receives and executes job
			// code, a different privilege from enabling, disabling, or
			// deleting an existing worker.
			//
			// Join-token minting is mounted only when auth.enabled. Every
			// other permission-gated route in this file stays mounted with auth
			// off, because the anonymous Superuser principal that
			// middleware.Auth installs in that case is granted everything and
			// auth-off behavior is unchanged from a server without auth. For
			// this route that would let anyone who can reach the server mint a
			// credential for arbitrary compute.
			//
			// Revoke stays mounted unconditionally, like every other
			// permission-gated route. With auth.enabled false and
			// nats.auth.enabled true, every caller is the anonymous Superuser,
			// so an unauthenticated request can disconnect a worker, and
			// repeated requests can take the whole farm off the broker one
			// worker at a time. Revoke only removes access already granted; it
			// cannot attach compute or obtain a credential, so the exposure is
			// to availability, not escalation. Every other destructive worker
			// route (disable, delete) is exposed the same way in that
			// configuration.
			if cfg.AuthEnabled {
				rest.Group(func(g chi.Router) {
					g.Use(az.require(policy.WorkersEnroll))
					g.Post("/workers/join-tokens", workerEnroll.createJoinToken)
				})
			}
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.WorkersEnroll))
				g.Delete("/workers/{id}/credential", workerEnroll.revokeCredential)
			})

			// infra.read / infra.manage (farms, queues, storage, compute, usage-pools)
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.InfraRead))
				g.Get("/farms", farms.listFarms)
				g.Get("/farms/{id}", farms.getFarm)
				g.Get("/queues", queues.listQueues)
				g.Get("/queues/{id}", queues.getQueue)
				g.Get("/storage-locations", storageLocs.listStorageLocations)
				g.Get("/storage-locations/{id}", storageLocs.getStorageLocation)
				g.Get("/compute-locations", computeLocs.listComputeLocations)
				g.Get("/compute-locations/{id}", computeLocs.getComputeLocation)
				g.Get("/usage-pools", usagePools.listUsagePools)
				g.Get("/usage-pools/{id}", usagePools.getUsagePool)
			})
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.InfraManage))
				g.Post("/farms", farms.createFarm)
				g.Put("/farms/{id}", farms.updateFarm)
				g.Delete("/farms/{id}", farms.deleteFarm)
				g.Post("/queues", queues.createQueue)
				g.Put("/queues/{id}", queues.updateQueue)
				g.Post("/queues/{id}/pause", queues.pauseQueue)
				g.Post("/queues/{id}/resume", queues.resumeQueue)
				g.Delete("/queues/{id}", queues.deleteQueue)
				g.Post("/storage-locations", storageLocs.createStorageLocation)
				g.Put("/storage-locations/{id}", storageLocs.updateStorageLocation)
				g.Delete("/storage-locations/{id}", storageLocs.deleteStorageLocation)
				g.Post("/compute-locations", computeLocs.createComputeLocation)
				g.Put("/compute-locations/{id}", computeLocs.updateComputeLocation)
				g.Delete("/compute-locations/{id}", computeLocs.deleteComputeLocation)
				g.Post("/usage-pools", usagePools.createUsagePool)
				g.Put("/usage-pools/{id}", usagePools.updateUsagePool)
				g.Delete("/usage-pools/{id}", usagePools.deleteUsagePool)
			})

			// infra.read / infra.manage (capacity groups and the providers
			// they may name); minting a capacity group token is mounted only
			// when auth.enabled
			capacityGroups.mount(rest, az, cfg.AuthEnabled)

			// products.read / products.manage
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.ProductsRead))
				g.Get("/products", products.listProducts)
				g.Get("/products/{name}", products.getProduct)
				g.Get("/products/{name}/parameters", products.getProductParameters)
				g.Get("/presets", presets.listPresets)
				g.Get("/presets/{name}", presets.getPreset)
			})
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.ProductsManage))
				g.Post("/products", products.createProduct)
				g.Put("/products/{name}", products.updateProduct)
				g.Delete("/products/{name}", products.deleteProduct)
				g.Put("/products/{name}/labels", products.putProductLabels)
				g.Post("/presets/{name}/install", presets.installPreset)
			})

			// diagnostics.read
			rest.Group(func(g chi.Router) {
				g.Use(az.require(policy.DiagnosticsRead))
				g.Get("/diagnostics/logs", diagnostics.getDiagnosticsLogs)
				g.Get("/servers", servers.listServers)
			})
		})
	})

	// ── Embedded web UI ────────────────────────────────────────
	// Mounted as the root catch-all, so it handles only paths the API and
	// observability routes above did not claim. The handler serves embedded
	// assets and falls back to the SPA shell for client-side routes (any
	// extensionless path with no embedded file).
	if uiHandler, err := ui.NewHandler(logger); err != nil {
		// A failure here means the embedded asset tree is malformed. Log it
		// and leave the UI unmounted; the REST API and WebSocket keep working.
		logger.ErrorContext(
			context.Background(),
			"ui: embedded assets unavailable, web UI disabled",
			slog.Any("error", err),
		)
	} else {
		r.Handle("/*", uiHandler)
	}

	return r
}

// labelHandlerFor builds the label handler from deps, counting product usage
// against deps.Products when it is set.
func labelHandlerFor(deps Deps, notifier ws.Notifier, logger *slog.Logger) *labelHandler {
	// A nil *product.Catalog stored in the interface would not compare equal
	// to nil.
	var catalog productLister
	if deps.Products != nil {
		catalog = deps.Products
	}
	return newLabelHandler(deps.Store, catalog, notifier, logger)
}
