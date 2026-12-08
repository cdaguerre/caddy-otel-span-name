package otelspanname

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
)

func TestUnmarshalCaddyfile(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    UpdateSpanName
		wantErr bool
	}{
		{name: "no argument keeps the default", input: `update_span_name`, want: UpdateSpanName{}},
		{name: "header argument", input: `update_span_name X-Operation-Name`, want: UpdateSpanName{HeaderName: "X-Operation-Name"}},
		{name: "quoted header argument", input: `update_span_name "X-Operation-Name"`, want: UpdateSpanName{HeaderName: "X-Operation-Name"}},
		{name: "too many arguments", input: `update_span_name a b`, wantErr: true},
		{name: "empty header", input: `update_span_name ""`, wantErr: true},
		{
			name: "block",
			input: `update_span_name X-Operation-Name {
				cache_name Souin
				cache_hit off
			}`,
			want: UpdateSpanName{HeaderName: "X-Operation-Name", CacheName: "Souin", DisableCacheHit: true},
		},
		{name: "cache_name without value", input: "update_span_name {\ncache_name\n}", wantErr: true},
		{name: "cache_name with two values", input: "update_span_name {\ncache_name a b\n}", wantErr: true},
		{name: "cache_hit invalid value", input: "update_span_name {\ncache_hit maybe\n}", wantErr: true},
		{name: "unknown subdirective", input: "update_span_name {\nfoo bar\n}", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got UpdateSpanName
			err := got.UnmarshalCaddyfile(caddyfile.NewTestDispenser(tt.input))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.HeaderName != tt.want.HeaderName || got.CacheName != tt.want.CacheName || got.DisableCacheHit != tt.want.DisableCacheHit {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestProvisionAndValidate(t *testing.T) {
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()

	usn := &UpdateSpanName{}
	if err := usn.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if usn.HeaderName != DefaultHeader || usn.headerKey != DefaultHeader {
		t.Fatalf("default header not applied: %+v", usn)
	}
	if err := usn.Validate(); err != nil {
		t.Fatal(err)
	}

	usn = &UpdateSpanName{HeaderName: "x-operation-name"}
	if err := usn.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if usn.headerKey != "X-Operation-Name" {
		t.Fatalf("header key not canonicalized: %q", usn.headerKey)
	}

	usn = &UpdateSpanName{HeaderName: "bad header"}
	if err := usn.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if err := usn.Validate(); err == nil {
		t.Fatal("expected an invalid header name to fail validation")
	}
}

func TestCacheHit(t *testing.T) {
	tests := []struct {
		name      string
		values    []string
		cacheName string
		hit       bool
		found     bool
	}{
		{name: "absent", values: nil},
		{name: "empty", values: []string{""}},
		{name: "souin hit", values: []string{"Souin; hit; ttl=42; key=GET-/airlines; detail=REDIS"}, hit: true, found: true},
		{name: "souin stale hit", values: []string{"Souin; hit; ttl=-3; key=GET-/a; detail=REDIS; fwd=stale"}, hit: true, found: true},
		{name: "souin miss", values: []string{"Souin; fwd=uri-miss; stored; key=GET-/airlines"}, found: true},
		{name: "souin bypass", values: []string{"Souin; fwd=bypass; detail=IS-MUTATION-REQUEST"}, found: true},
		{name: "bare hit without further params", values: []string{"Souin; hit"}, hit: true, found: true},
		{name: "hit is a parameter, not a substring", values: []string{"Souin; fwd=uri-miss; key=GET-/hits; detail=hit-or-miss"}, found: true},
		{name: "unquoted key with a comma", values: []string{"Souin; hit; ttl=1; key=GET-/x?ids=1,2; detail=REDIS"}, hit: true, found: true},
		{name: "unquoted key with a comma on a miss", values: []string{"Souin; fwd=uri-miss; key=GET-/x?ids=1,2; detail=REDIS"}, found: true},
		{name: "named cache hit", values: []string{"Souin; hit; ttl=1"}, cacheName: "Souin", hit: true, found: true},
		{name: "other cache only", values: []string{"CDN; hit"}, cacheName: "Souin"},
		{name: "list with the named cache missing", values: []string{"CDN; hit, Souin; fwd=uri-miss"}, cacheName: "Souin", found: true},
		{name: "list, any cache", values: []string{"Origin; fwd=uri-miss, CDN; hit"}, hit: true, found: true},
		{name: "multiple field lines", values: []string{"Origin; fwd=uri-miss", "Souin; hit; ttl=3"}, hit: true, found: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hit, found := cacheHit(tt.values, tt.cacheName)
			if hit != tt.hit || found != tt.found {
				t.Fatalf("cacheHit(%q, %q) = (%v, %v), want (%v, %v)", tt.values, tt.cacheName, hit, found, tt.hit, tt.found)
			}
		})
	}
}

func TestServeHTTP(t *testing.T) {
	errUpstream := errors.New("upstream failed")

	tests := []struct {
		name         string
		usn          UpdateSpanName
		header       http.Header
		nextErr      error
		wantName     string
		wantCacheHit *bool
	}{
		{name: "no header keeps the original name", wantName: "original"},
		{name: "renames from the default header", header: http.Header{"X-Span-Name": {"GET /trips"}}, wantName: "GET /trips"},
		{
			name:     "renames from a configured, non-canonical header",
			usn:      UpdateSpanName{HeaderName: "x-operation-name"},
			header:   http.Header{"X-Operation-Name": {"trips.list"}},
			wantName: "trips.list",
		},
		{name: "empty header value keeps the original name", header: http.Header{"X-Span-Name": {""}}, wantName: "original"},
		{
			name:     "renames when the chain fails",
			header:   http.Header{"X-Span-Name": {"trips.list"}},
			nextErr:  errUpstream,
			wantName: "trips.list",
		},
		{
			name:         "cache hit",
			header:       http.Header{"X-Span-Name": {"airlines.list"}, "Cache-Status": {"Souin; hit; ttl=10; key=GET-/airlines"}},
			wantName:     "airlines.list",
			wantCacheHit: ptr(true),
		},
		{
			name:         "cache miss",
			header:       http.Header{"X-Span-Name": {"airlines.list"}, "Cache-Status": {"Souin; fwd=uri-miss; stored"}},
			wantName:     "airlines.list",
			wantCacheHit: ptr(false),
		},
		{
			name:         "cache status without a span name",
			header:       http.Header{"Cache-Status": {"Souin; hit; ttl=10"}},
			wantName:     "original",
			wantCacheHit: ptr(true),
		},
		{
			name:     "cache hit disabled",
			usn:      UpdateSpanName{DisableCacheHit: true},
			header:   http.Header{"Cache-Status": {"Souin; hit; ttl=10"}},
			wantName: "original",
		},
		{
			name:     "cache status of another cache",
			usn:      UpdateSpanName{CacheName: "Souin"},
			header:   http.Header{"Cache-Status": {"CDN; hit"}},
			wantName: "original",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usn := tt.usn
			provision(t, &usn)

			recorder := tracetest.NewSpanRecorder()
			tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)).Tracer("test")
			ctx, span := tracer.Start(context.Background(), "original")

			req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
			err := usn.ServeHTTP(httptest.NewRecorder(), req, upstream(tt.header, tt.nextErr))
			span.End()

			if !errors.Is(err, tt.nextErr) {
				t.Fatalf("error = %v, want %v", err, tt.nextErr)
			}
			ended := recorder.Ended()
			if len(ended) != 1 {
				t.Fatalf("got %d ended spans, want 1", len(ended))
			}
			if got := ended[0].Name(); got != tt.wantName {
				t.Errorf("span name = %q, want %q", got, tt.wantName)
			}
			gotCacheHit := attr(ended[0].Attributes(), CacheHitAttribute)
			switch {
			case tt.wantCacheHit == nil && gotCacheHit != nil:
				t.Errorf("unexpected cache.hit=%v", gotCacheHit.AsBool())
			case tt.wantCacheHit != nil && gotCacheHit == nil:
				t.Errorf("cache.hit missing, want %v", *tt.wantCacheHit)
			case tt.wantCacheHit != nil && gotCacheHit.AsBool() != *tt.wantCacheHit:
				t.Errorf("cache.hit = %v, want %v", gotCacheHit.AsBool(), *tt.wantCacheHit)
			}
		})
	}
}

func TestServeHTTPWithoutRecordingSpan(t *testing.T) {
	usn := UpdateSpanName{}
	provision(t, &usn)

	header := http.Header{"X-Span-Name": {"trips.list"}, "Cache-Status": {"Souin; hit"}}

	// No span at all, and a sampled-out span: both must pass through untouched.
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample())).Tracer("test")
	sampledOut, span := tracer.Start(context.Background(), "original")
	defer span.End()

	for _, ctx := range []context.Context{context.Background(), sampledOut} {
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		if err := usn.ServeHTTP(httptest.NewRecorder(), req, upstream(header, nil)); err != nil {
			t.Fatal(err)
		}
	}
}

func BenchmarkServeHTTP(b *testing.B) {
	usn := UpdateSpanName{HeaderName: "X-Operation-Name"}
	usn.headerKey = http.CanonicalHeaderKey(usn.HeaderName)
	usn.logger = zap.NewNop()

	tracer := sdktrace.NewTracerProvider().Tracer("bench")
	ctx, span := tracer.Start(context.Background(), "original")
	defer span.End()

	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	w.Header().Set("X-Operation-Name", "airlines.list")
	w.Header().Set("Cache-Status", "Souin; hit; ttl=86000; key=GET-/airlines?locale=en; detail=REDIS")
	next := caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = usn.ServeHTTP(w, req, next)
	}
}

func BenchmarkCacheHit(b *testing.B) {
	values := []string{"Souin; hit; ttl=86000; key=GET-/airlines?locale=en; detail=REDIS"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cacheHit(values, "Souin")
	}
}

func provision(t *testing.T, usn *UpdateSpanName) {
	t.Helper()
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)
	if err := usn.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if err := usn.Validate(); err != nil {
		t.Fatal(err)
	}
}

// upstream writes the given response headers, then returns err.
func upstream(header http.Header, err error) caddyhttp.Handler {
	return caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(http.StatusOK)
		return err
	})
}

func attr(attrs []attribute.KeyValue, key attribute.Key) *attribute.Value {
	for _, kv := range attrs {
		if kv.Key == key {
			return &kv.Value
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

func TestCacheSpan(t *testing.T) {
	tests := []struct {
		name    string
		usn     UpdateSpanName
		header  http.Header
		wantHit bool
		wantOp  string
		want    bool
	}{
		{name: "a hit", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin"}, header: http.Header{"Cache-Status": {"Souin; hit; ttl=10"}}, wantHit: true, want: true},
		{name: "a miss with the operation for Sentry", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin", CacheSpanOp: "cache.get"}, header: http.Header{"Cache-Status": {"Souin; fwd=uri-miss; stored"}}, wantOp: "cache.get", want: true},
		{name: "off by default", header: http.Header{"Cache-Status": {"Souin; hit"}}},
		{name: "no cache status, no span", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin"}},
		{name: "another cache", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin"}, header: http.Header{"Cache-Status": {"CDN; hit"}}},
		{name: "a bypassed request is no cache read", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin"}, header: http.Header{"Cache-Status": {"Souin; fwd=bypass; detail=IS-MUTATION-REQUEST"}}},
		{name: "the cache is named by the member, not the first", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin"}, header: http.Header{"Cache-Status": {"Origin; fwd=miss, Souin; hit"}}, wantHit: true, want: true},
		{name: "without cache.hit on the request span", usn: UpdateSpanName{CacheSpan: true, CacheName: "Souin", DisableCacheHit: true}, header: http.Header{"Cache-Status": {"Souin; hit"}}, wantHit: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usn := tt.usn
			provision(t, &usn)

			recorder := tracetest.NewSpanRecorder()
			tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)).Tracer("test")
			ctx, span := tracer.Start(context.Background(), "original")

			req := httptest.NewRequest(http.MethodGet, "/airlines?q=secret", nil).WithContext(ctx)
			if err := usn.ServeHTTP(httptest.NewRecorder(), req, upstream(tt.header, nil)); err != nil {
				t.Fatal(err)
			}
			span.End()

			ended := recorder.Ended()
			if !tt.want {
				if len(ended) != 1 {
					t.Fatalf("got %d ended spans, want only the request's", len(ended))
				}
				return
			}
			if len(ended) != 2 {
				t.Fatalf("got %d ended spans, want the cache's and the request's", len(ended))
			}
			child := ended[0]
			if child.Name() != "get Souin" {
				t.Errorf("name = %q", child.Name())
			}
			if child.Parent().SpanID() != span.SpanContext().SpanID() {
				t.Error("the cache span is not a child of the request's")
			}
			got := map[string]attribute.Value{}
			for _, kv := range child.Attributes() {
				got[string(kv.Key)] = kv.Value
			}
			if got["cache.pool"].AsString() != "Souin" || got["cache.operation.name"].AsString() != "get" {
				t.Errorf("attributes = %v", got)
			}
			if got["cache.hit"].AsBool() != tt.wantHit {
				t.Errorf("cache.hit = %v, want %v", got["cache.hit"].AsBool(), tt.wantHit)
			}
			if _, ok := got["cache.key"]; ok {
				t.Errorf("cache.key is set without cache_span_key")
			}
			if op, ok := got["sentry.op"]; (tt.wantOp != "") != ok || (ok && op.AsString() != tt.wantOp) {
				t.Errorf("sentry.op = %v, want %q", op, tt.wantOp)
			}
		})
	}
}

func TestUnmarshalCacheSpan(t *testing.T) {
	var got UpdateSpanName
	if err := got.UnmarshalCaddyfile(caddyfile.NewTestDispenser("update_span_name {\ncache_span on\ncache_span_op cache.get\n}")); err != nil {
		t.Fatal(err)
	}
	if !got.CacheSpan || got.CacheSpanOp != "cache.get" {
		t.Fatalf("got %+v", got)
	}
	for _, bad := range []string{"update_span_name {\ncache_span maybe\n}", "update_span_name {\ncache_span_op\n}"} {
		var u UpdateSpanName
		if err := u.UnmarshalCaddyfile(caddyfile.NewTestDispenser(bad)); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

func TestCacheSpanKeyIsThePathBeforeTheChainRewroteIt(t *testing.T) {
	usn := UpdateSpanName{CacheSpan: true, CacheName: "Souin", CacheSpanKey: true}
	provision(t, &usn)

	recorder := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)).Tracer("test")
	ctx, span := tracer.Start(context.Background(), "original")
	req := httptest.NewRequest(http.MethodGet, "/airlines?q=secret", nil).WithContext(ctx)
	rewrite := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		r.URL.Path = "/rewritten"
		w.Header()["Cache-Status"] = []string{"Souin; hit"}
		return nil
	})
	if err := usn.ServeHTTP(httptest.NewRecorder(), req, rewrite); err != nil {
		t.Fatal(err)
	}
	span.End()

	for _, kv := range recorder.Ended()[0].Attributes() {
		if kv.Key == "cache.key" {
			if got := kv.Value.AsStringSlice(); len(got) != 1 || got[0] != "/airlines" {
				t.Fatalf("cache.key = %v, want [/airlines]", got)
			}
			return
		}
	}
	t.Fatal("cache.key missing")
}

func TestValidateCacheSpanNeedsACacheName(t *testing.T) {
	usn := UpdateSpanName{CacheSpan: true, HeaderName: "X-Span-Name"}
	if err := usn.Validate(); err == nil {
		t.Fatal("expected an error: the span is named after a cache the config does not name")
	}
}
