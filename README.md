# pingexporter

Pingexporter is a project that allows you to monitor the availability and latency of network hosts using ICMP ping requests.

It collects ping metrics and generates detailed reports for analysis.

This tool draws inspiration from both the [ping_exporter](https://github.com/czerwonk/ping_exporter) and [SmokePing](https://github.com/oetiker/SmokePing) repositories, combining their strengths and introducing additional enhancements.

## install

```bash
go get github.com/jimyag/pingexporter@latest
```

or via [github release](https://github.com/jimyag/pingexporter/releases)

## usage

```bash
pingexporter config.toml
```

`pingexporter --version` prints JSON with `gitTag`, `buildTime` and `goVersion`.

```bash
curl http://localhost:9113/metrics

```

## config

see [config file](config.toml) for more details

DNS targets are resolved at startup and refreshed every minute by default.
Set `dns.refresh` to a duration such as `"30s"` to change the interval, or a
negative duration such as `"-1s"` to disable refresh. Address changes add new
probes and remove obsolete ones without restarting probes whose addresses
have not changed. Failed or empty DNS responses keep the last resolved targets
until a later refresh succeeds. DNS lookups time out after five seconds.
The configured DNS server supports UDP queries with TCP fallback for truncated
responses.

Each target accepts `ip_version = "all"` (the default), `"v4"`, or `"v6"`:

```toml
[[targets]]
addr = "example.com"
ip_version = "v6"
```

Literal addresses must match the selected family. If a hostname has no addresses
in that family, resolution is reported as failed and existing probes are retained.

Configuration is checked before opening ICMP sockets. Ping intervals, timeouts
and history sizes must be positive. Target addresses must be nonempty and unique.
Label names must be valid Prometheus label names, must not start with `__`, and
must not use the built-in names `addr`, `ip` or `version`. Target labels must not
reuse global label names.

## DNS metrics

For each hostname target, `ping_exporter_dns_lookup_success` is 1 when the latest
lookup returned addresses and 0 after a failed or empty response.
`ping_exporter_dns_last_success_timestamp_seconds` records the last successful
lookup time, or 0 if none has succeeded. Both metrics include `addr`, global
labels and target labels. Literal IP targets do not emit DNS metrics.

`ping_exporter_dns_address_changes_total` counts changes to the selected address
set after its first successful resolution. Startup, address reordering and failed
or empty lookups do not increment it. Each change also writes a structured
`DNS addresses changed` log with `target`, `ip_version`, `previous_ips` and
`current_ips`. New and old addresses are not added as labels on this counter.

The `version` label on ping metrics is `v4` for IPv4 and `v6` for IPv6.
Earlier releases had these values reversed; update any queries that compensated
for the old behavior when upgrading.

## Optional ICMP traceroute

Trace builds embed [NextTrace v1.7.7](https://github.com/nxtrace/NTrace-core/tree/v1.7.7)
([GNU GPL v3](https://github.com/nxtrace/NTrace-core/blob/v1.7.7/LICENSE)).

Set `trace_interval` on individual targets. Omit it or use zero for ping only.
The minimum nonzero interval is 10 seconds. Linux requires raw ICMP permissions.
macOS uses unprivileged ICMP for ping and needs a CGO build with libpcap for traces.

```toml
[trace]
device = "en0" # optional, same source selection as nexttrace -D
# geolite_dir = "/opt/geolite" # optional local GeoLite2 databases

[[targets]]
addr = "example.com"
ip_version = "v4"
trace_interval = "5m"
```

Traces run serially against the resolved ping addresses, with at least the
configured interval after each completion. Each run probes up to 30 TTLs,
three times each, with a 45-second deadline. Scrapes read the latest snapshot.
The device applies to traces only. Omit it to use normal routing. The metrics
endpoint exposes router IPs. No reverse DNS or online geolocation is used.
Set `trace.geolite_dir` to a directory containing MaxMind's `GeoLite2-ASN.mmdb`
and `GeoLite2-City.mmdb` to add `asn`, `operator`, `country` and `city` labels
to `hop_info`. These labels are reserved when enabled. Locations are estimates
and can differ from the physical router location. Restart after replacing the files.
When tracing is enabled, reserve `hop`, `router_ip`, `before` and `after`.

All names below use the prefix `ping_exporter_trace_`.

- `success` reports execution, `duration_seconds` measures runtime and
  `last_success_timestamp_seconds` records the last completed run. A trace
  can complete at its hop limit with `reached=0`. Only a destination reply
  produces `hops` (destination TTL).
- `hop_response_ratio` counts replies per TTL. ICMP rate limiting can reduce
  it even when forwarding works. `unresponsive_hops` counts silent TTLs.
  `hop_rtt_seconds`, `hop_rtt_min_seconds` and `hop_rtt_max_seconds` use
  replies only and measure round trips from the source. Silent TTLs have no RTT.
- `hop_info` identifies each distinct responding address per TTL.
  `path_changes_total` increments once when two consecutive traces reaching
  the destination confirm a new destination TTL or a changed responder set at
  a known TTL. Silent hops cannot confirm changes and do not mask other hops.
  A new destination IP starts a separate series. The counter resets on restart.
  Sampled load balancing can still look like a route change.
- `path_change_first_seen_timestamp_seconds` and `path_change_confirmed_timestamp_seconds`
  keep the latest confirmed transition per target IP until the next change or
  restart. Each changed hop has a `before` and `after` responder set. For
  `hop="TTL"` the values are the old and new destination TTL. Query the range
  and deduplicate by transition and confirmation time to see history. The
  first observation only bounds when routing changed. Scrape more frequently
  than the trace interval to avoid missing events.

Import [the Grafana dashboard](dashboard/trace.json) with a Prometheus-compatible
data source. Configure the global `from_host` label and a `host` label on each
target. Select a source, target and destination IP. The change table filters
by confirmation time in the selected time range.
The history panel shows a separate band for each TTL and responder. Hover
to see the mean RTT at that TTL. Gray indicates no reply. An empty interval
means there is no sample for that series. The panel uses VictoriaMetrics'
`sort_by_label_numeric` to order hops.

## Development checks

Go 1.27.4 or newer is required.

```bash
go test -race ./...
go build ./...
```

The integration test runs the exporter as a subprocess with a local DNS server
and checks `/metrics` through DNS failures and address changes. On Linux, run it
with raw ICMP socket permissions:

```bash
go test -c -race -tags=integration -o /tmp/pingexporter-integration.test .
sudo /tmp/pingexporter-integration.test -test.v -test.timeout=90s
```

Branch pushes and pull requests run these checks. Tag releases must pass the
same checks before publishing binaries.
