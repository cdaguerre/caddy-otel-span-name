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
}
```

- `<header>`: the response header holding the span name. Default: `X-Span-Name`. An absent or empty
  header leaves the span name unchanged.
- `cache_name`: only read the `Cache-Status` member of this cache (e.g. `Souin`). Default: any cache.
- `cache_hit`: set the `cache.hit` boolean span attribute from `Cache-Status`. Default: `on`. The
  attribute is set only when the response carries a `Cache-Status` member for the cache; it is `true`
  when that member has the `hit` parameter.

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
