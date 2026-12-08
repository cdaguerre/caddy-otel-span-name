# caddy-otel-span-name

A [Caddy](https://caddyserver.com) HTTP handler that renames the request's OpenTelemetry span from a
response header set by the upstream application, and flags cache hits reported in the
[RFC 9211](https://www.rfc-editor.org/rfc/rfc9211) `Cache-Status` response header (as emitted by
[Souin](https://github.com/darkweak/souin), for instance).

Caddy's `tracing` directive names the server span when the request starts, from what is known then
(method, path). The application knows the operation it served (`trips.list`, `GET /trips/{id}`), so it
returns it in a header and this handler applies it once the response is back: span names stay low
cardinality, and span metrics group by operation.

## Install

```sh
xcaddy build --with github.com/cdaguerre/caddy-otel-span-name
```

## Caddyfile

```caddyfile
update_span_name [<header>] {
	cache_name <name>
	cache_hit  on|off
	cache_span on|off
	cache_span_key on|off
	cache_span_op <sentry.op>
}
```

- `<header>`: the response header holding the span name. Default: `X-Span-Name`. An absent or empty
  header leaves the span name unchanged.
- `cache_name`: only read the `Cache-Status` member of this cache (e.g. `Souin`). Default: any cache.
- `cache_hit`: set the `cache.hit` boolean span attribute from `Cache-Status`. Default: `on`. The
  attribute is set only when the response carries a `Cache-Status` member for the cache; it is `true`
  when that member has the `hit` parameter.

- `cache_span`: add a child client span for each response the cache reports on, named `get <cache>`
  (`get Souin`), with `cache.pool`, `cache.operation.name` (`get`) and `cache.hit`. It needs `cache_name`
  (the span is named after the cache, which a response header must not choose). A request the cache
  bypassed (`fwd=bypass`: a mutation, a request it does not cache) is not a cache read and gets no span.
  It lasts what the handler took, the response included: a miss includes the upstream's time, and its
  spans overlap this one. It is how a backend with a cache view (Sentry's Caches) sees the HTTP cache.
  Default: `off` (one more span per cacheable request). `cache_hit off` only turns off the attribute of
  the request's span: this one always says it.
- `cache_span_key`: put the request path (read before the chain, never the query string) on that span
  as `cache.key`, a one-item string array. Default: `off`: a path can carry an identifier or a token,
  and is unbounded as a value.
- `cache_span_op`: set as the span's `sentry.op` attribute, for a backend that reads the operation from
  there (`cache.get`). Default: not set.

The handler must run inside the span, so after `tracing`, and outside the cache so it sees the
`Cache-Status` header the cache adds. Use a `route` to pin the order:

```caddyfile
:80 {
	route {
		tracing
		update_span_name X-Operation-Name {
			cache_name Souin
		}
		cache
		reverse_proxy app:8080
	}
}
```

Sampled-out requests are skipped entirely. The span is renamed even when the rest of the chain returns
an error. The header is not removed from the response.

## JSON

```json
{
  "handler": "otel_update_span_name",
  "header": "X-Operation-Name",
  "cache_name": "Souin",
  "disable_cache_hit": false
}
```
