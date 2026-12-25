// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package server is the HTTP edge.
// Fiber app + middleware + route registration.
// Domain logic lives in internal/domain/<thing>/.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	docsite "github.com/yousysadmin/mailyard/docs"

	"github.com/gofiber/fiber/v3"
	slogfiber "github.com/samber/slog-fiber"
	"github.com/valyala/fasthttp"

	"github.com/yousysadmin/mailyard/internal/core/authenticator"
	"github.com/yousysadmin/mailyard/internal/core/clientip"
	"github.com/yousysadmin/mailyard/internal/core/crypto"
	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/response"
	authdomain "github.com/yousysadmin/mailyard/internal/domain/auth"
	"github.com/yousysadmin/mailyard/internal/domain/eventstream"
	"github.com/yousysadmin/mailyard/internal/domain/relaynode"
	akmodel "github.com/yousysadmin/mailyard/internal/models/apikey"
	nodemodel "github.com/yousysadmin/mailyard/internal/models/relaynode"
)

// Server is the HTTP listener and the routes mounted on it. New builds
// it, Start binds, Shutdown drains.
type Server struct {
	app    *fiber.App
	rt     *env.Runtime
	tlsCfg *tls.Config // nil = serve plain HTTP
}

// Options is what New needs that the Runtime does not already carry.
type Options struct {
	Runtime *env.Runtime

	// TLS is the already-materialized server certificate config, nil
	// to serve plain HTTP. serve.go builds it (through the shared
	// tlsbuild.Builder) so the HTTP server and the SMTP listeners can
	// share one certificate manager.
	TLS *tls.Config

	// HealthOnly registers the probes and nothing else. Set by the
	// worker subcommand, where the console and the API have no reason
	// to be reachable but an orchestrator still needs somewhere to
	// point a liveness check. The metrics scrape is unaffected - it
	// binds metrics.addr of its own, so every role serves it.
	HealthOnly bool
}

// baseBodyLimit is the floor for the request body across the API.
// 1 MiB is generous headroom for any operator-driven JSON CRUD.
const baseBodyLimit = 1 * 1024 * 1024

// bodyLimitFor sizes the request body cap so a send carrying the
// configured attachment payload can actually reach the handler.
//
// Attachments travel as base64 inside the JSON body, which inflates
// them by 4/3, so a limit equal to sending.max_total_attachment_size
// would reject a payload of exactly that size. Without the headroom
// the size checks in smtpclient.ValidateAttachments are unreachable -
// fasthttp answers 413 before any handler runs, and the configured
// limit is a number nothing enforces.
//
// This is the SERVER's limit, and only the routes in LargeBodyPaths
// get it. Fiber has no per-route override - checked again on v3, where
// BodyLimit still reaches only app.server - but fasthttp's
// HeaderReceived hook can lower it per request, and perRequestLimits
// does, because a body is buffered in full BEFORE the handler chain
// runs: neither auth nor a rate limiter gets to refuse it first. Left
// as one ceiling, a stranger could hold Concurrency times this much
// memory by posting to the login route. Operators who do not send
// large attachments should still lower sending.max_total_attachment_size,
// which lowers this with it.
func bodyLimitFor(cfg *env.Config) int {
	total := cfg.Sending.MaxTotalAttachmentSize

	// A relay node forwards a whole received message as base64 in a
	// JSON body, so inbound.max_message_size lands here too. Left out,
	// an operator raising that above the attachment ceiling gets a 413
	// from fasthttp before any handler runs, which the node treats as
	// final and drops a message it already answered 250 for.
	if cfg.RelayNodes.Enabled && cfg.Inbound.MaxMessageSize > total {
		total = cfg.Inbound.MaxMessageSize
	}

	if total <= 0 {
		return baseBodyLimit
	}

	// maxBodyLimit keeps a mistyped config from asking fasthttp to
	// buffer an absurd body. Config.Validate rejects anything larger,
	// so reaching this clamp means validation was bypassed.
	const maxBodyLimit = 512 * 1024 * 1024
	limit := total*4/3 + baseBodyLimit
	if limit < baseBodyLimit {
		return baseBodyLimit
	}

	if limit > maxBodyLimit {
		return maxBodyLimit
	}

	return int(limit)
}

// New builds the Fiber app around an already-resolved TLS config.
// The caller materializes *tls.Config (rather than Start doing it) so
// a bad cert path / missing ACME hosts surfaces synchronously during
// boot, and so every listener in the process can share one.
func New(opts Options) (*Server, error) {
	fiberCfg := fiber.Config{
		BodyLimit: bodyLimitFor(opts.Runtime.Config),

		// Generous rather than tight on purpose. These are a backstop
		// against a socket going nowhere, not a latency policy, and a
		// reverse proxy in front will usually be stricter.
		//
		// WriteTimeout is not the whole story for a STREAMED response -
		// see streamWriteTimeout below, which is why the event feed does
		// not die every two minutes.
		ReadTimeout:  2 * time.Minute,
		WriteTimeout: 2 * time.Minute,
		IdleTimeout:  75 * time.Second,

		// A request body is read into memory BEFORE the handler chain
		// runs, so neither auth nor the rate limiter can refuse one
		// first. This is the only bound on how many of those exist at
		// once - see env.ServerConfig.MaxConcurrentRequests. Set above
		// the request limit admission enforces, so the plain-text wall
		// here is the backstop and not what a caller meets first.
		Concurrency: connectionCeiling(opts.Runtime.Config.Server.MaxConcurrentRequests),

		// 8 KiB rather than fasthttp's 4 KiB. Our own session cookie is
		// a 369-byte JWT, and it arrives alongside whatever else the
		// browser has for
		// the origin plus the headers each proxy hop adds. Past the
		// buffer fasthttp answers 431 before any handler runs, which
		// reads as the site being broken for one person and fine for
		// everybody else.
		ReadBufferSize: 8 * 1024,

		// Every error a handler returns, and Fiber's own 404, answered
		// in the envelope three generated SDKs expect. Without it the
		// stock handler writes err.Error() as text/plain, so a store
		// failure reaching the top of a handler became a 500 carrying
		// the Postgres message.
		ErrorHandler: errorHandler,

		// The wire policy, stated once in the response package: every
		// c.JSON in the tree marshals under it (json/v2 - a nil slice
		// is [], a nil map stays null, a bad byte from received mail is
		// coerced instead of failing the response), and request parsing
		// through the app decoder is v2-strict. Left unset, Fiber falls
		// back to v1 semantics and empty lists quietly go back to null
		// - which the generated Python and Ruby clients do not survive.
		JSONEncoder: func(v any) ([]byte, error) { return response.Marshal(v) },
		JSONDecoder: func(data []byte, v any) error { return response.Unmarshal(data, v) },
	}

	// TrustProxy governs what Fiber itself will read out of a forwarding
	// header: c.Scheme() (which the HSTS check in securityHeaders rests
	// on) and c.Host(). Behind a proxy those come from X-Forwarded-Proto and
	// X-Forwarded-Host, and only from a peer on this list.
	//
	// ProxyHeader is deliberately NOT set, so c.IP() stays the TCP peer
	// and nothing else. Fiber reads X-Forwarded-For leftmost-first,
	// which is the half of the header the CALLER writes - the address of
	// the caller is resolved in internal/core/clientip instead, by
	// walking the header from the right.
	if proxies := opts.Runtime.Config.Server.TrustedProxies; len(proxies) > 0 {
		fiberCfg.TrustProxy = true
		fiberCfg.TrustProxyConfig = fiber.TrustProxyConfig{Proxies: proxies}
	}

	// Parsed once, at boot: an unreadable entry is a trust list that is
	// not what the operator wrote, and finding that out per request
	// means finding it out never.
	resolver, err := clientip.New(opts.Runtime.Config.Server.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("server.trusted_proxies: %w", err)
	}

	app := fiber.New(fiberCfg)
	app.Server().HeaderReceived = perRequestLimits(credentialVerifier(opts.Runtime),
		opts.Runtime.Config.RelayNodes.Enabled)

	app.Use(safeRecover)
	app.Use(refuseContentEncoding)

	// script-src is built once, from the hashes of whatever inline scripts
	// the embedded documentation actually contains.
	app.Use(securityHeaders(scriptSrcFor(docsite.FS()),
		strings.HasPrefix(strings.ToLower(opts.Runtime.Config.Server.PublicURL), "https://")))
	app.Use(cachePolicy)

	// Ahead of the access log - see refusalLogEvery.
	app.Use(newAdmission(opts.Runtime.Config.Server.MaxConcurrentRequests,
		opts.Runtime.Config.Server.MaxConcurrentPerIP, resolver, opts.Runtime.Log).handler)
	app.Use(skipPaths(
		// redactURLs first: the paths whose URL is itself a credential
		// are logged by route pattern and never reach slog-fiber, which
		// records the raw path, the query and every route param.
		redactURLs(opts.Runtime.Log,
			slogfiber.NewWithFilters(opts.Runtime.Log, accessLogFilters()...)),
		streamingPaths...,
	))
	app.Use(requestContext(opts.Runtime, resolver))

	registerRoutes(app, opts.Runtime, opts.HealthOnly)

	return &Server{app: app, rt: opts.Runtime, tlsCfg: opts.TLS}, nil
}

// streamWriteTimeout is the write deadline for the endpoints that stream.
//
// fasthttp sets the write deadline ONCE, after the handler returns and
// before it writes the response, and a streamed body is written under
// that one deadline - so the app-wide WriteTimeout is not a per-write
// budget for a stream, it is the stream's whole lifetime.
//
// The feed recycles itself at eventstream.MaxStreamLife, so this only has
// to sit above that. Derived from it rather than written down, because
// two numbers that must stay ordered are one number and a margin.
const streamWriteTimeout = eventstream.MaxStreamLife + 5*time.Minute

// apiBodyLimit is the request body cap on the authenticated API
// surfaces, /api/v1 and /app/api, for every route that does not carry
// attachments. Sized from what the biggest ordinary body actually is:
// a template version is two 1 MiB fields plus sample data, a
// subscriber import is 10 000 rows. It goes only to a credential that
// verifies, like the attachment ceiling above it.
const apiBodyLimit = 8 * 1024 * 1024

// relayInboundPath forwards a whole received message. A node proves
// itself to the handler by a token in the BODY, and to the
// HeaderReceived hook by the same credential in
// relaynode.ControlHeader, which lifts the ceiling to the server's. An
// unverified request there keeps apiBodyLimit rather than
// baseBodyLimit.
const relayInboundPath = "/api/relay-nodes/inbound"

// relayClaimPath is where a pull node fetches its mail.
const relayClaimPath = "/api/relay-nodes/claim"

// LargeBodyPaths are the routes whose body may legitimately be as big
// as the server's limit (bodyLimitFor): attachments travel inside the
// JSON, base64 encoded, and a relay node forwards a whole received
// message the same way. A `*` stands for one path segment, an id.
// Everything else gets apiBodyLimit or, off the API, baseBodyLimit.
//
// Exported for the guard in tests/ that asks the router whether each
// entry still names a route - an entry nobody matches is a route
// renamed out from under its ceiling, answering 413.
var LargeBodyPaths = []string{
	"/api/v1/emails/send",
	"/api/v1/emails/send-template",
	"/api/v1/emails/batch",
	"/api/v1/templates/*/attachments",
	"/api/v1/template-assets",
	// A template export bundle carries every version, each up to a
	// template's own size.
	"/api/v1/templates/import",
	// Mounted only where relay_nodes.enabled is set. Without it the
	// path answers 404, and the unverified exception in
	// unverifiedBodyLimit is off too.
	relayInboundPath,
}

// perRequestLimits builds the HeaderReceived hook, which raises the
// write deadline for the streaming endpoints and sets the body ceiling
// per request.
//
// A zero field in the returned config means "honor the server's own
// value". The URI here is the RAW request target, while the router
// matches it with dot segments removed and escapes decoded, so the
// ceiling is the narrower of the two spellings' - a path cannot be
// spelled into a tier its route does not have.
//
// Anything above baseBodyLimit goes only to a request whose credential
// verifies, because fasthttp allocates the body buffer from the declared
// Content-Length before reading any of it. A body declared within
// baseBodyLimit is not checked, since the ceiling cannot refuse it. On
// LargeBodyPaths the server's read timeout also waits on a verified
// credential, and elsewhere naming one is enough to keep it.
func perRequestLimits(verified func(*fasthttp.RequestHeader) bool,
	relayNodes bool,
) func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
	return func(h *fasthttp.RequestHeader) fasthttp.RequestConfig {
		uri := string(h.RequestURI())
		if i := strings.IndexAny(uri, "?#"); i >= 0 {
			uri = uri[:i]
		}

		limit := narrowest(bodyLimitForPath(uri), bodyLimitForPath(routedPath(uri)))
		credential := carriesCredential(h)
		switch {
		case limit == 0:
			credential = verified(h)
			if !credential {
				limit = unverifiedBodyLimit(uri, relayNodes)
			}
		case limit > baseBodyLimit && declaresMoreThan(h, baseBodyLimit) && !verified(h):
			limit = unverifiedBodyLimit(uri, relayNodes)
		}

		cfg := fasthttp.RequestConfig{MaxRequestBodySize: limit}
		if !credential {
			cfg.ReadTimeout = uncredentialedReadTimeout
		}

		// A node may sit behind a slow link, and a message it cannot
		// finish sending within the server's own timeout never arrives.
		if limit == 0 && isRelayInbound(h) {
			cfg.ReadTimeout = nodemodel.ForwardWindow(int64(h.ContentLength()))
		}

		if isStreamingPath(uri) {
			cfg.WriteTimeout = streamWriteTimeout
		}

		// The answer to a claim is whole messages, going to that same
		// slow link. How large it will be is not known yet.
		if relayNodes && normalizePath(uri) == relayClaimPath {
			cfg.WriteTimeout = nodemodel.LongestTransfer
		}

		return cfg
	}
}

// isRelayInbound reports whether the request is a relay node's forward.
func isRelayInbound(h *fasthttp.RequestHeader) bool {
	uri := string(h.RequestURI())
	if i := strings.IndexAny(uri, "?#"); i >= 0 {
		uri = uri[:i]
	}

	return normalizePath(uri) == relayInboundPath
}

// unverifiedBodyLimit is the ceiling for a request whose credential does
// not verify: baseBodyLimit, except on the relay inbound route where
// relay nodes are enabled.
func unverifiedBodyLimit(path string, relayNodes bool) int {
	if relayNodes && normalizePath(path) == relayInboundPath {
		return apiBodyLimit
	}

	return baseBodyLimit
}

// narrowest is the smaller of two body ceilings, where 0 is the
// server's own and so the largest.
func narrowest(a, b int) int {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}

	return min(a, b)
}

// routedPath is a raw request path the way the router reads it: escapes
// of unreserved characters decoded and dot segments removed.
func routedPath(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' && i+2 < len(raw) {
			if v, err := strconv.ParseUint(raw[i+1:i+3], 16, 8); err == nil && unreserved(byte(v)) {
				b.WriteByte(byte(v))
				i += 2

				continue
			}
		}

		b.WriteByte(raw[i])
	}

	return path.Clean("/" + b.String())
}

// unreserved reports an RFC 3986 unreserved character.
func unreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// declaresMoreThan reports whether the body may exceed n bytes: a
// chunked body or a Content-Length above n. A request with neither
// header has no body.
func declaresMoreThan(h *fasthttp.RequestHeader, n int) bool {
	cl := h.ContentLength()

	return cl == -1 || cl > n
}

// carriesCredential reports whether the request names any credential
// at all: an Authorization header or the session cookie. Nothing is
// verified, so it decides only the read timeout off the attachment
// routes.
func carriesCredential(h *fasthttp.RequestHeader) bool {
	if len(h.Peek(fiber.HeaderAuthorization)) > 0 {
		return true
	}

	return len(h.Cookie(authdomain.SessionCookieHost)) > 0 || len(h.Cookie(authdomain.SessionCookie)) > 0
}

// credentialCheckTimeout bounds the key lookup made from the
// HeaderReceived hook, which has no request context of its own.
const credentialCheckTimeout = 5 * time.Second

// credentialVerifier reports whether the request carries a credential
// that verifies, checked the way the gates check it: an API key or a
// platform key by prefix lookup, constant-time hash and IsValid, a
// session token by its signature and claims. Session liveness and a
// key's IP list are left to the gates, this decides only how much body
// to accept. A bearer is judged alone, as extractToken judges it. On
// the relay inbound route a node credential in relaynode.ControlHeader
// is judged the way the relay handlers judge the one in the body.
func credentialVerifier(rt *env.Runtime) func(*fasthttp.RequestHeader) bool {
	sessionKey := crypto.DeriveKey(rt.Config.Auth.JWTSecret, crypto.KeySession)
	sessionVerifies := func(raw string) bool {
		_, err := authenticator.ParseToken(sessionKey, raw)

		return err == nil
	}

	nodes := &relaynode.Handler{Runtime: rt}

	return func(h *fasthttp.RequestHeader) bool {
		if rt.Config.Auth.Disabled {
			return true
		}

		if rt.Config.RelayNodes.Enabled && isRelayInbound(h) {
			id, token, ok := strings.Cut(string(h.Peek(nodemodel.ControlHeader)), ":")
			if ok {
				ctx, cancel := context.WithTimeout(context.Background(), credentialCheckTimeout)
				defer cancel()

				return nodes.VerifyControl(ctx, id, token)
			}
		}

		raw, _ := strings.CutPrefix(string(h.Peek(fiber.HeaderAuthorization)), "Bearer ")
		if raw == "" {
			for _, name := range []string{authdomain.SessionCookieHost, authdomain.SessionCookie} {
				if v := h.Cookie(name); len(v) > 0 && sessionVerifies(string(v)) {
					return true
				}
			}

			return false
		}

		ctx, cancel := context.WithTimeout(context.Background(), credentialCheckTimeout)
		defer cancel()

		now := time.Now().UTC()
		switch {
		case strings.HasPrefix(raw, akmodel.AdminPrefix):
			k, err := rt.Store.AdminAPIKey.GetByPrefix(ctx, akmodel.TokenPrefix(raw))

			return err == nil && k != nil && akmodel.HashEquals(raw, k.KeyHash) && k.IsValid(now)
		case strings.HasPrefix(raw, akmodel.Prefix):
			k, err := rt.Store.APIKey.GetByPrefix(ctx, akmodel.TokenPrefix(raw))

			return err == nil && k != nil && akmodel.HashEquals(raw, k.KeyHash) && k.IsValid(now)
		}

		return sessionVerifies(raw)
	}
}

// bodyLimitForPath is the body ceiling a verified request gets, where 0
// means the server's own. Three tiers: the attachment routes take the
// server's, the two API prefixes take apiBodyLimit, and everything
// else - login, the SES webhook, tracking, health, the console shell -
// takes baseBodyLimit. The auth routes are carved out of the API tier
// because they are the ones a stranger reaches, and nothing there is
// bigger than a form.
func bodyLimitForPath(path string) int {
	p := normalizePath(path)
	for _, pattern := range LargeBodyPaths {
		if pathMatches(pattern, p) {
			return 0
		}
	}

	if strings.HasPrefix(p, env.ConsolePath+"/api/auth/") {
		return baseBodyLimit
	}

	if strings.HasPrefix(p, "/api/v1/") || strings.HasPrefix(p, env.ConsolePath+"/api/") {
		return apiBodyLimit
	}

	return baseBodyLimit
}

// pathMatches compares a normalized path against a LargeBodyPaths
// pattern segment by segment, `*` standing for any one segment.
func pathMatches(pattern, path string) bool {
	want := strings.Split(pattern, "/")
	got := strings.Split(path, "/")
	if len(want) != len(got) {
		return false
	}

	for i := range want {
		if want[i] != "*" && want[i] != got[i] {
			return false
		}
	}

	return true
}

// errorHandler answers every error that reaches the top of the chain,
// including Fiber's own for a path that matched no route.
//
// A *fiber.Error carries the status the framework chose and a message it
// wrote, and both are safe to repeat - nothing in this tree constructs
// one, so the message is never a detail of ours. Anything else is ours and goes
// through response.Internal, which logs it, softens a malformed uuid to
// a 404, and tells the caller nothing it should not know.
func errorHandler(c fiber.Ctx, err error) error {
	if fe, ok := errors.AsType[*fiber.Error](err); ok {
		return response.Coded(c, fe.Code, strings.ToLower(fe.Message))
	}

	return response.Internal(c, err)
}

// Start blocks serving HTTP or HTTPS depending on whether TLS was configured.
// Returns Fiber's listener error verbatim so serve.go's
// errCh path keeps working unchanged.
func (s *Server) Start() error {
	addr := s.rt.Config.Server.Addr
	// v3 asks about listening at Listen time rather than at New time.
	// One value for both paths below: the startup banner is noise in a
	// service that logs its own start line.
	listenCfg := fiber.ListenConfig{DisableStartupMessage: true}

	if s.tlsCfg != nil {
		ln, err := tls.Listen("tcp", addr, s.tlsCfg)
		if err != nil {
			return fmt.Errorf("tls listen %s: %w", addr, err)
		}

		// No certificate source is logged here. Which certificate this
		// serves is resolved per handshake - assigned, then acme, then the
		// self-signed pair - so a word logged here would be a guess that
		// stops being true the moment an admin assigns one.
		slog.Info("server start", "addr", addr, "tls", true)

		return s.app.Listener(ln, listenCfg)
	}

	slog.Info("server start", "addr", addr, "tls", false)

	return s.app.Listen(addr, listenCfg)
}

// Shutdown stops accepting connections and waits for in-flight
// requests, but only up to timeout.
//
// The bound is not optional. fasthttp treats a streamed response as an
// active connection, so any endpoint that holds one open (the SSE
// feed) makes an unbounded app.Shutdown wait for the CLIENT to hang
// up. Callers close the event bus first, which ends those streams
// cooperatively - this is the backstop for anything that does not.
func (s *Server) Shutdown(timeout time.Duration) error {
	err := s.app.ShutdownWithTimeout(timeout)
	if errors.Is(err, context.DeadlineExceeded) {
		// Not fatal: the listener is closed and the process is exiting
		// anyway. Worth saying out loud, because a handler that will
		// not finish is a bug somewhere.
		slog.Warn("server: shutdown timed out with requests still in flight", "timeout", timeout)

		return nil
	}

	return err
}

// refuseContentEncoding answers 415 to a request body in any encoding but
// identity, before a handler reads it. Fiber and fasthttp inflate a
// compressed body against the app-wide BodyLimit, which is sized for
// attachments, so the per-path ceilings in perRequestLimits bound only
// the bytes on the wire. No client of this server compresses a request
// body, and a browser never does.
func refuseContentEncoding(c fiber.Ctx) error {
	for _, v := range c.Request().Header.PeekAll(fiber.HeaderContentEncoding) {
		for part := range strings.SplitSeq(string(v), ",") {
			if p := strings.TrimSpace(part); p != "" && !strings.EqualFold(p, "identity") {
				return response.UnsupportedMediaType(c, "a compressed request body is not accepted")
			}
		}
	}

	return c.Next()
}

// safeRecover catches panics inside any downstream handler, logs the
// reason + stack trace server-side, and returns a generic 500 to the
// caller. Fiber's stock recover.New writes the panic value into the
// response body, which leaks internal state (paths, types, sometimes
// secrets in *fmt.wrapError values) to whoever triggered the panic.
func safeRecover(c fiber.Ctx) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic recovered",
				"reason", fmt.Sprintf("%v", r),
				"path", c.Path(),
				"method", c.Method(),
				"client_ip", clientip.From(c),
				"stack", string(debug.Stack()),
			)
			err = response.Internal(c, nil)
		}
	}()

	return c.Next()
}

// cachePolicy is the default answer to "may this response be stored",
// and the answer is no. It runs on every request, before any route, so
// a surface that never thought about caching is safe rather than
// silently heuristic, which is what a response with no Cache-Control
// gets.
//
// no-store and not no-cache: almost everything this binary answers is
// session-bound or otherwise dynamic, and no-store forbids storing
// entirely, in the browser AND in any intermediate proxy, where
// no-cache merely requires revalidation of something already written
// to disk. That matters most on a shared machine and after a logout or
// a privilege change.
//
// The two static mounts override it, because mountConsole and
// mountDocs register later in the chain and c.Set replaces. Those are
// the only two places allowed to widen this, and each does it for
// paths it can name.
func cachePolicy(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")

	return c.Next()
}

// securityHeaders sets baseline browser-side defenses on every
// response. The headers are cheap, idempotent and path-independent, so
// a bare 401 from an unprotected handler still gets them.
//
// script-src carries no 'unsafe-inline'. The embedded documentation
// writes one inline script - the colour-mode probe, which must run
// before paint - so the policy names its sha256 instead, computed at
// boot from the bytes the binary ships (inlineScriptHashes). A constant
// here would be refused by the browser after the next docs build, and
// the only symptom would be pages rendering without their theme. One
// hash covers the site: the script is byte-identical on every page.
//
// A hash makes a browser ignore 'unsafe-inline' entirely, and inline
// event handlers, which a hash cannot cover, appear in neither build.
//
// style-src KEEPS 'unsafe-inline' and cannot lose it: Vue writes element
// styles for every :style binding, and there is no hash or nonce for a
// style attribute. Rendering goes through Vue's escaping.
//
// Fonts are bundled and served from this origin. 'unsafe-eval' is off,
// so bundling that needs it has to opt in deliberately.
func securityHeaders(scriptSrc string, publicHTTPS bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		// HSTS, but only on a connection that really arrived over TLS.
		// Without it a browser has nothing telling it to refuse the
		// plain-HTTP version of the site, and the first request of a
		// session is exactly the one that can be intercepted. The cookie's
		// Secure flag is no help there, because the attacker is the one
		// answering.
		//
		// We check c.Scheme(), which honours the trusted-proxy list, so
		// the usual deployment (TLS at a proxy, plain HTTP upstream) sets
		// the header and a local dev instance does not. Browsers ignore
		// HSTS over HTTP anyway, so setting it always would be harmless
		// but misleading to read.
		//
		// NOT c.Protocol(), which is what this read was called in Fiber
		// v2. In v3 that name answers the HTTP version - "HTTP/1.1" -
		// and compares equal to nothing here, so the header would simply
		// never be sent and no build or test would say so.
		//
		// No preload and no includeSubDomains. Both are promises about
		// hostnames this process does not own, and preload is hard to
		// undo.
		//
		// OR an https public_url, the same predicate the Secure cookie
		// uses: behind a TLS-terminating proxy c.Scheme() is "http"
		// until server.trusted_proxies names the proxy. A browser
		// ignores the header over plain HTTP.
		if c.Scheme() == "https" || publicHTTPS {
			c.Set("Strict-Transport-Security", "max-age=31536000")
		}

		c.Set("X-Content-Type-Options", "nosniff")
		c.Set("X-Frame-Options", "DENY")
		// no-referrer, not strict-origin-when-cross-origin: that one
		// still sends the FULL URL on same-origin requests, and three
		// SPA documents carry a credential in theirs - /reset-password,
		// /verify-email and /invitations all take ?token=. The console
		// fires six API calls on page load, each arrived with the
		// reset token in its Referer, and the access logger records
		// the referer field - so the token walked around redactURLs
		// through a side door. Nothing of ours reads Referer (checked,
		// server and console both), Origin is unaffected (CORS and
		// passkeys keep working), and a click-tracking redirect now
		// leaks nothing to the destination site either.
		c.Set("Referrer-Policy", "no-referrer")
		c.Set("Cross-Origin-Opener-Policy", "same-origin")
		c.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
		c.Set("Content-Security-Policy",
			"default-src 'self'; "+
				// Stated rather than inherited from default-src: 'self'
				// would let an attachment download be re-served as an
				// <object>.
				"object-src 'none'; "+
				"script-src "+scriptSrc+"; "+
				"style-src 'self' 'unsafe-inline'; "+

				// Images from anywhere. This is the one directive here that
				// is not as tight as it could be, and we mean it.
				//
				// An email's images are the email: a logo on a CDN, a hero
				// image in somebody's marketing bucket, a signature graphic
				// on a host we have never heard of. A preview that renders
				// none of them is not a preview, and the console shows
				// bodies on seven pages, including template and campaign
				// previews built on the fly that have no route of their own
				// to be served from.
				//
				// `*` covers neither data: nor blob:, so both are listed.
				// Emails embed logos as data URIs constantly and dropping
				// them would break the case this exists for.
				//
				// The cost is real and worth writing down: an injected
				// script could beacon data out through an image URL, where
				// `default-src 'self'` would otherwise keep it on our
				// origin.
				//
				// It costs nothing in privacy, though. HtmlPreview.vue
				// rewrites every remote src to a data-attribute before it
				// renders, so images stay off until the reader asks for
				// them, the same way a mail client behaves and for the same
				// reason - fetching a remote image tells its host that the
				// message was opened.
				"img-src * data: blob:; "+
				"font-src 'self'; "+
				"connect-src 'self'; "+
				"frame-ancestors 'none'; "+
				"base-uri 'self'; "+
				"form-action 'self'")

		return c.Next()
	}
}

// accessLogFilters returns the slog-fiber filters applied to every
// request. Each filter returns false to drop the entry, true to keep.
//
// The /auth/me probe is the SPA's "is the user logged in?" probe fired on
// every page load. A 401 there is the expected answer when there's
// no session cookie, not a security event. slog-fiber's default
// behavior promotes any 4xx to WARN, which floods the log on every
// unauthenticated visit to the login page. Drop just that exact
// (path, status) pair so login 401s and 401s on protected endpoints
// still log - those signal credential stuffing or someone probing
// the API.
// streamingPaths are endpoints whose response body never ends.
//
// The access logger records the response size, which it gets from
// c.Response().Body() - and on a streamed body that call drains the
// stream, so on an endless one it blocks forever. The request then
// hangs with no headers ever sent. slog-fiber's own filters do not
// help: they are evaluated after the body has already been read.
var streamingPaths = []string{env.ConsolePath + "/api/events/stream"}

// streamedDownloads are the bulk reads whose body is written from the
// database as the caller takes it, or gives back an export slot when it
// is done. The access logger reads a body to log its size, which would
// hold the whole document in memory and give the slot back before a
// byte went out, so redactURLs writes their entry instead.
var streamedDownloads = []string{
	"/api/v1/data/export",
	"/api/v1/audit-log/export",
	env.ConsolePath + "/api/security-log/export",
}

// skipPaths runs h for every request except the listed paths, which
// are passed straight through.
//
// The comparison is against the NORMALIZED path, because the router is
// neither case sensitive nor strict about a trailing slash: a request for
// /app/api/events/STREAM/ reaches the streaming handler, and a raw string
// compare did not skip the logger for it - which is a request that hangs
// with no headers ever sent, holding a connection until the stream
// recycles itself half an hour later.
func skipPaths(h fiber.Handler, paths ...string) fiber.Handler {
	skip := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		skip[normalizePath(p)] = struct{}{}
	}

	return func(c fiber.Ctx) error {
		if _, ok := skip[normalizePath(c.Path())]; ok {
			return c.Next()
		}

		return h(c)
	}
}

// isStreamingPath reports whether a path is one of the endpoints whose
// response body never ends.
func isStreamingPath(path string) bool {
	target := normalizePath(path)
	for _, p := range streamingPaths {
		if normalizePath(p) == target {
			return true
		}
	}

	return false
}

// normalizePath folds a request path the way the router does before it
// matches: lowercased, since CaseSensitive is off, and without trailing
// slashes, since StrictRouting is off.
//
// Those two are the whole set of variations that reach the same handler -
// proven rather than assumed in TestTheLoggerSkipsEveryFormOfAStreamingPath,
// which asks the router which forms arrive and requires this to agree.
func normalizePath(path string) string {
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		return "/"
	}

	return strings.ToLower(trimmed)
}

func accessLogFilters() []slogfiber.Filter {
	return []slogfiber.Filter{
		func(c fiber.Ctx) bool {
			return c.Path() != env.ConsolePath+"/api/auth/me" ||
				c.Response().StatusCode() != http.StatusUnauthorized
		},
	}
}
