// Package otelspanname provides a Caddy HTTP handler that renames the request's
// OpenTelemetry span (created by Caddy's `tracing` directive) from a response
// header set by the upstream application, and flags cache hits reported in the
// RFC 9211 Cache-Status response header (as emitted by Souin, for instance).
package otelspanname

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/net/http/httpguts"
)

const (
	// DefaultHeader is the response header read when none is configured.
	DefaultHeader = "X-Span-Name"

	// CacheHitAttribute is the span attribute set from the Cache-Status header.
	CacheHitAttribute = attribute.Key("cache.hit")

	cacheStatusHeader = "Cache-Status" // already in canonical form

	tracerName = "github.com/cdaguerre/caddy-otel-span-name"
)

func init() {
	caddy.RegisterModule(UpdateSpanName{})
	httpcaddyfile.RegisterHandlerDirective("update_span_name", parseCaddyfileHandlerDirective)
	httpcaddyfile.RegisterDirectiveOrder("update_span_name", httpcaddyfile.After, "header")
}

// UpdateSpanName renames the active span after the rest of the handler chain
// has run, using the value of a response header.
//
// It must run inside the span, i.e. after the `tracing` handler in the chain.
type UpdateSpanName struct {
	// HeaderName is the response header holding the span name. Default: X-Span-Name.
	HeaderName string `json:"header,omitempty"`

	// CacheName restricts cache hit detection to the Cache-Status member of
	// this cache (e.g. "Souin"). Empty matches any cache.
	CacheName string `json:"cache_name,omitempty"`

	// DisableCacheHit turns off the cache.hit span attribute.
	DisableCacheHit bool `json:"disable_cache_hit,omitempty"`

	// CacheSpan adds a child span for each response the cache reports on (a
	// `get <cache>` client span: cache.pool, cache.operation.name, cache.hit,
	// cache.key), the way a cache read of the application is traced, so that
	// backends with a cache view (Sentry's Caches) list the HTTP cache too.
	CacheSpan bool `json:"cache_span,omitempty"`

	// CacheSpanKey puts the request path on that span as `cache.key` (a one-item
	// string array, as Sentry reads it). Off by default: a path can carry an
	// identifier or a token, and is unbounded as an attribute value.
	CacheSpanKey bool `json:"cache_span_key,omitempty"`

	// CacheSpanOp is set as the `sentry.op` attribute of that span, for a
	// backend that reads the operation from there (e.g. "cache.get"). Empty:
	// not set.
	CacheSpanOp string `json:"cache_span_op,omitempty"`

	headerKey string
	logger    *zap.Logger
}

// CaddyModule returns the Caddy module information.
func (UpdateSpanName) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.otel_update_span_name",
		New: func() caddy.Module { return new(UpdateSpanName) },
	}
}

// Provision implements caddy.Provisioner.
func (usn *UpdateSpanName) Provision(ctx caddy.Context) error {
	usn.logger = ctx.Logger()
	if usn.HeaderName == "" {
		usn.HeaderName = DefaultHeader
	}
	// Canonicalize once so the hot path is a plain map lookup.
	usn.headerKey = http.CanonicalHeaderKey(usn.HeaderName)
	return nil
}

// Validate implements caddy.Validator.
func (usn *UpdateSpanName) Validate() error {
	if !httpguts.ValidHeaderFieldName(usn.HeaderName) {
		return fmt.Errorf("invalid header name %q", usn.HeaderName)
	}
	// The span is named and pooled after the cache, and that comes from a
	// response header: an upstream must not choose it.
	if usn.CacheSpan && usn.CacheName == "" {
		return fmt.Errorf("cache_span needs cache_name: the span is named after that cache")
	}
	return nil
}

// ServeHTTP implements caddyhttp.MiddlewareHandler. It calls the next handler,
// then renames the current span from the configured response header and sets
// cache.hit from the Cache-Status response header.
func (usn *UpdateSpanName) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	var startedAt time.Time
	var key string
	if usn.CacheSpan {
		// Before the chain: a handler inside it may rewrite the URL.
		startedAt, key = time.Now(), r.URL.Path
	}
	err := next.ServeHTTP(w, r)

	// Unsampled or absent spans drop every change: skip the header work.
	span := trace.SpanFromContext(r.Context())
	if !span.IsRecording() {
		return err
	}

	header := w.Header()

	// Rename even when the chain returned an error: the upstream may well have
	// named the operation before failing, and the error is what makes the span
	// worth finding.
	if name := firstValue(header, usn.headerKey); name != "" {
		span.SetName(name)
		if ce := usn.logger.Check(zap.DebugLevel, "span renamed"); ce != nil {
			ce.Write(zap.String("name", name))
		}
	}

	if !usn.DisableCacheHit || usn.CacheSpan {
		if status := cacheStatus(header[cacheStatusHeader], usn.CacheName); status.found {
			if !usn.DisableCacheHit {
				span.SetAttributes(CacheHitAttribute.Bool(status.hit))
			}
			// A request the cache did not look at (a mutation, a bypass) is no cache read.
			if usn.CacheSpan && !status.bypass {
				usn.cacheSpan(r, span, status, key, startedAt)
			}
		}
	}

	return err
}

// cacheSpan records the cache's answer as a child client span of the request's,
// from the start of the handler to now: what the handler took, the response
// included (a miss includes the upstream's time, and its spans overlap this one).
func (usn *UpdateSpanName) cacheSpan(r *http.Request, parent trace.Span, status cacheAnswer, key string, startedAt time.Time) {
	attrs := []attribute.KeyValue{
		attribute.String("cache.pool", status.name),
		attribute.String("cache.operation.name", "get"),
		CacheHitAttribute.Bool(status.hit),
	}
	if usn.CacheSpanKey {
		attrs = append(attrs, attribute.StringSlice("cache.key", []string{key}))
	}
	if usn.CacheSpanOp != "" {
		attrs = append(attrs, attribute.String("sentry.op", usn.CacheSpanOp))
	}
	_, child := parent.TracerProvider().Tracer(tracerName).Start(
		trace.ContextWithSpan(r.Context(), parent),
		"get "+status.name,
		trace.WithTimestamp(startedAt),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
	child.End()
}

// firstValue returns the first value of a header by its canonical key, without
// the per-call canonicalization of http.Header.Get.
func firstValue(h http.Header, canonicalKey string) string {
	if v := h[canonicalKey]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// cacheHit reports whether a Cache-Status header (RFC 9211) records a hit.
// found is false when no list member belongs to cacheName (any cache when
// empty). A member counts as a hit when it carries a bare `hit` parameter.
//
// The parse is deliberately lenient: Souin writes its cache key unquoted, so a
// key containing ',' or ';' splits into extra, hit-less fragments; those never
// hide the real member's `hit` parameter.
func cacheHit(values []string, cacheName string) (hit, found bool) {
	status := cacheStatus(values, cacheName)

	return status.hit, status.found
}

// cacheAnswer is what a Cache-Status header says: the cache it is from (the
// first member that is one), whether it hit, and whether the cache bypassed
// the request (`fwd=bypass`: a mutation, a request it does not cache).
type cacheAnswer struct {
	name               string
	hit, found, bypass bool
}

func cacheStatus(values []string, cacheName string) cacheAnswer {
	var answer cacheAnswer
	for _, value := range values {
		for value != "" {
			var member string
			member, value, _ = strings.Cut(value, ",")

			memberName, params, _ := strings.Cut(member, ";")
			memberName = strings.TrimSpace(memberName)
			if memberName == "" || (cacheName != "" && memberName != cacheName) {
				continue
			}
			if !answer.found {
				answer.name = memberName
			}
			answer.found = true
			if hasHitParam(params) {
				answer.hit = true
				return answer
			}
			if hasParam(params, "fwd=bypass") {
				answer.bypass = true
			}
		}
	}
	return answer
}

func hasHitParam(params string) bool {
	return hasParam(params, "hit")
}

func hasParam(params, want string) bool {
	for params != "" {
		var param string
		param, params, _ = strings.Cut(params, ";")
		if strings.TrimSpace(param) == want {
			return true
		}
	}
	return false
}

// UnmarshalCaddyfile sets up the handler from Caddyfile tokens. Syntax:
//
//	update_span_name [<header>] {
//		cache_name <name>
//		cache_hit  on|off
//		cache_span on|off
//		cache_span_key on|off
//		cache_span_op <sentry.op>
//	}
func (usn *UpdateSpanName) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // consume directive name

	if d.NextArg() {
		usn.HeaderName = strings.TrimSpace(d.Val())
		if usn.HeaderName == "" {
			return d.Err("header name must not be empty")
		}
	}
	if d.NextArg() {
		return d.ArgErr()
	}

	for d.NextBlock(0) {
		switch d.Val() {
		case "cache_name":
			if !d.NextArg() {
				return d.ArgErr()
			}
			usn.CacheName = d.Val()
		case "cache_span":
			if !d.NextArg() {
				return d.ArgErr()
			}
			switch d.Val() {
			case "on":
				usn.CacheSpan = true
			case "off":
				usn.CacheSpan = false
			default:
				return d.Errf("cache_span: expected on or off, got %q", d.Val())
			}
		case "cache_span_key":
			if !d.NextArg() {
				return d.ArgErr()
			}
			switch d.Val() {
			case "on":
				usn.CacheSpanKey = true
			case "off":
				usn.CacheSpanKey = false
			default:
				return d.Errf("cache_span_key: expected on or off, got %q", d.Val())
			}
		case "cache_span_op":
			if !d.NextArg() {
				return d.ArgErr()
			}
			usn.CacheSpanOp = d.Val()
		case "cache_hit":
			if !d.NextArg() {
				return d.ArgErr()
			}
			switch d.Val() {
			case "on":
				usn.DisableCacheHit = false
			case "off":
				usn.DisableCacheHit = true
			default:
				return d.Errf("cache_hit: expected on or off, got %q", d.Val())
			}
		default:
			return d.Errf("unrecognized subdirective %q", d.Val())
		}
		if d.NextArg() {
			return d.ArgErr()
		}
	}

	return nil
}

func parseCaddyfileHandlerDirective(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	usn := new(UpdateSpanName)
	err := usn.UnmarshalCaddyfile(h.Dispenser)
	return usn, err
}

// Interface guards
var (
	_ caddy.Provisioner           = (*UpdateSpanName)(nil)
	_ caddy.Validator             = (*UpdateSpanName)(nil)
	_ caddyhttp.MiddlewareHandler = (*UpdateSpanName)(nil)
	_ caddyfile.Unmarshaler       = (*UpdateSpanName)(nil)
)
