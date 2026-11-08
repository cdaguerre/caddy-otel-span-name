// Package otelspanname provides a Caddy HTTP handler that renames the request's
// OpenTelemetry span (created by Caddy's `tracing` directive) from a response
// header set by the upstream application, and flags cache hits reported in the
// RFC 9211 Cache-Status response header (as emitted by Souin, for instance).
package otelspanname

import (
	"fmt"
	"net/http"
	"strings"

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
	return nil
}

// ServeHTTP implements caddyhttp.MiddlewareHandler. It calls the next handler,
// then renames the current span from the configured response header and sets
// cache.hit from the Cache-Status response header.
func (usn *UpdateSpanName) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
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

	if !usn.DisableCacheHit {
		if hit, found := cacheHit(header[cacheStatusHeader], usn.CacheName); found {
			span.SetAttributes(CacheHitAttribute.Bool(hit))
		}
	}

	return err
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
	for _, value := range values {
		for value != "" {
			var member string
			member, value, _ = strings.Cut(value, ",")

			name, params, _ := strings.Cut(member, ";")
			name = strings.TrimSpace(name)
			if name == "" || (cacheName != "" && name != cacheName) {
				continue
			}
			found = true
			if hasHitParam(params) {
				return true, true
			}
		}
	}
	return false, found
}

func hasHitParam(params string) bool {
	for params != "" {
		var param string
		param, params, _ = strings.Cut(params, ";")
		if strings.TrimSpace(param) == "hit" {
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
