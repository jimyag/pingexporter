//go:build !darwin || cgo

package metrics

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jimyag/log"
	"github.com/jimyag/pingexporter/config"
	"github.com/nxtrace/NTrace-core/trace"
	"github.com/nxtrace/NTrace-core/util"
	"github.com/oschwald/maxminddb-golang"
	"github.com/prometheus/client_golang/prometheus"
)

type traceCollector struct {
	asn, city *maxminddb.Reader
	desc      map[string]*prometheus.Desc
	mu        sync.RWMutex
	results   map[string]traceSample
}

type traceSample struct {
	finished             time.Time
	lastSuccess          float64
	duration             float64
	result               *trace.Result
	path, previous       []string
	changes              float64
	lastChange           []hopChange
	firstSeen, confirmed time.Time
}

type hopChange struct {
	hop, before, after string
}

func startTrace(p *Ping) {
	// NextTrace otherwise reuses the first destination's source IP for the entire process.
	util.SrcPort = -1
	t := newTraceCollector(p)
	p.trace = t
	go t.run(p)
}

func (t *traceCollector) describe(ch chan<- *prometheus.Desc) {
	for _, desc := range t.desc {
		ch <- desc
	}
}

func newTraceCollector(p *Ping) *traceCollector {
	labels := append([]string{"addr", "ip", "version"}, p.globalKey...)
	labels = append(labels, p.cl.Labels()...)
	t := &traceCollector{desc: make(map[string]*prometheus.Desc), results: make(map[string]traceSample)}
	if dir := p.cfg.Trace.GeoLiteDir; dir != "" {
		open := func(name string) *maxminddb.Reader {
			reader, err := maxminddb.Open(filepath.Join(dir, "GeoLite2-"+name+".mmdb"))
			if err != nil {
				log.Panic(err).Msg("open trace GeoLite2 database")
			}
			return reader
		}
		t.asn, t.city = open("ASN"), open("City")
	}
	for name, help := range map[string]string{
		"success":                        "Whether the last trace ran to completion, including max hops and unreachable.",
		"reached":                        "Whether the destination replied to the last completed trace.",
		"duration_seconds":               "Elapsed time of the latest trace attempt.",
		"last_success_timestamp_seconds": "Last completed trace time, regardless of destination reachability.",
		"hops":                           "TTL at which the destination replied.",
		"unresponsive_hops":              "Number of TTLs without a reply.",
		"path_changes_total":             "Traces confirming a changed destination TTL or responder set twice in a row.",
		"path_change_first_seen_timestamp_seconds": "First sighting of the most recently confirmed route change.",
		"path_change_confirmed_timestamp_seconds":  "Time the most recent route change was confirmed.",
		"hop_response_ratio":                       "Fraction of probes with replies at this TTL.",
		"hop_rtt_seconds":                          "Mean round trip time of replies at this TTL.",
		"hop_rtt_min_seconds":                      "Minimum round trip time of replies at this TTL.",
		"hop_rtt_max_seconds":                      "Maximum round trip time of replies at this TTL.",
		"hop_info":                                 "Responder addresses observed at this TTL.",
	} {
		keys := slices.Clone(labels)
		if strings.HasPrefix(name, "path_change_") {
			keys = append(keys, "hop", "before", "after")
		}
		if strings.HasPrefix(name, "hop_") {
			keys = append(keys, "hop")
		}
		if name == "hop_info" {
			keys = append(keys, "router_ip")
			if t.asn != nil {
				keys = append(keys, "asn", "operator", "country", "city")
			}
		}
		t.desc[name] = newDesc("trace_"+name, help, keys, nil)
	}
	return t
}

// Run one trace at a time, using only addresses installed by the ping resolver.
func (t *traceCollector) run(p *Ping) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		targets := p.monitor.Export()
		t.mu.Lock()
		for key := range t.results {
			if _, ok := targets[key]; !ok {
				delete(t.results, key)
			}
		}
		t.mu.Unlock()
		var due string
		var earliest time.Time
		for key := range targets {
			addr, _, _ := config.ParseMonitorKey(key)
			interval := p.cfg.TargetConfigByAddr(addr).TraceInterval
			next := t.results[key].finished.Add(interval)
			if interval > 0 && !next.After(time.Now()) && (due == "" || next.Before(earliest)) {
				due, earliest = key, next
			}
		}
		if due == "" {
			continue
		}
		_, ip, _ := config.ParseMonitorKey(due)
		s := t.results[due]
		if err := s.probe(ip.IP, p.cfg.Trace.Device); err != nil {
			log.Error(err).Str("target", due).Msg("trace failed")
		}
		t.mu.Lock()
		t.results[due] = s
		t.mu.Unlock()
	}
}

func (s *traceSample) probe(ip net.IP, device string) error {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// Match NextTrace CLI platform IDs for device binding and ICMP setup.
	osType := 3
	switch runtime.GOOS {
	case "darwin":
		osType = 1
	case "windows":
		osType = 2
	}
	cfg, err := trace.NormalizeExplicitSourceConfig(trace.ICMPTrace, trace.Config{
		SourceDevice: device, OSType: osType,
		DstIP: ip, BeginHop: 1, MaxHops: 30, NumMeasurements: 3, MaxAttempts: 3,
		ParallelRequests: 6, Timeout: time.Second, PacketInterval: 50, TTLInterval: 100,
	})
	var r *trace.Result
	if err == nil {
		r, err = trace.TracerouteWithContext(ctx, trace.ICMPTrace, cfg)
	}
	previousFinish := s.finished
	s.finished = time.Now()
	s.duration = s.finished.Sub(start).Seconds()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && (r == nil || r.StopReason == nil || len(r.Hops) == 0) {
		err = errors.New("incomplete trace result")
	}
	if err == nil {
		for _, row := range r.Hops {
			for _, hop := range row {
				if op, ok := errors.AsType[*net.OpError](hop.Error); ok && op.Op == "write" {
					err = op
				}
			}
		}
	}
	if err != nil {
		s.result = nil
		s.previous = nil
		return err
	}
	s.lastSuccess = float64(s.finished.Unix())
	s.result = r
	s.trackPath(previousFinish)
	return nil
}

func (s *traceSample) trackPath(previousFinish time.Time) {
	if s.result.StopReason.Reason != trace.StopReasonDestination {
		s.previous = nil
		return
	}
	current := make([]string, len(s.result.Hops))
	for i, row := range s.result.Hops {
		var ips []string
		for _, h := range row {
			if h.Success && h.Address != nil {
				ips = append(ips, h.Address.String())
			}
		}
		slices.Sort(ips)
		current[i] = strings.Join(slices.Compact(ips), ",")
	}
	// Keep the last known responder across gaps, but never confirm a change with a timeout.
	if s.path == nil {
		s.path = slices.Clone(current)
	} else {
		var changes []hopChange
		next := slices.Clone(s.path)
		if len(current) != len(s.path) && len(current) == len(s.previous) {
			changes = append(changes, hopChange{"TTL", strconv.Itoa(len(s.path)), strconv.Itoa(len(current))})
			next = make([]string, len(current))
			copy(next, s.path)
		}
		for i, ips := range current[:min(len(next), len(current))] {
			if ips == "" || ips == next[i] {
				continue
			}
			if next[i] == "" {
				next[i] = ips
			} else if i < len(s.previous) && ips == s.previous[i] {
				changes = append(changes, hopChange{strconv.Itoa(i + 1), next[i], ips})
				next[i] = ips
			}
		}
		if len(changes) > 0 {
			s.changes++
			s.lastChange = changes
			s.firstSeen, s.confirmed = previousFinish, s.finished
		}
		s.path = next
	}
	s.previous = current
}

func (t *traceCollector) routerLabels(ttl, address string) []string {
	if t.asn == nil {
		return []string{ttl, address}
	}
	ip := net.ParseIP(address)
	var network struct {
		Number       uint   `maxminddb:"autonomous_system_number"`
		Organization string `maxminddb:"autonomous_system_organization"`
	}
	var place struct {
		Country struct {
			Code string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
		City struct {
			Names map[string]string `maxminddb:"names"`
		} `maxminddb:"city"`
	}
	if err := errors.Join(t.asn.Lookup(ip, &network), t.city.Lookup(ip, &place)); err != nil {
		log.Error(err).Str("router_ip", address).Msg("trace GeoLite2 lookup")
	}
	asn := ""
	if network.Number != 0 {
		asn = "AS" + strconv.FormatUint(uint64(network.Number), 10)
	}
	return []string{ttl, address, asn, network.Organization, place.Country.Code, place.City.Names["en"]}
}

func (t *traceCollector) collect(ch chan<- prometheus.Metric, key string, labels []string) {
	t.mu.RLock()
	s, ok := t.results[key]
	t.mu.RUnlock()
	if !ok {
		return
	}
	emit := func(name string, value float64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(t.desc[name], prometheus.GaugeValue, value, append(labels, extra...)...)
	}
	emit("last_success_timestamp_seconds", s.lastSuccess)
	emit("duration_seconds", s.duration)
	if s.path != nil {
		ch <- prometheus.MustNewConstMetric(t.desc["path_changes_total"], prometheus.CounterValue, s.changes, labels...)
	}
	for _, change := range s.lastChange {
		emit("path_change_first_seen_timestamp_seconds", float64(s.firstSeen.Unix()), change.hop, change.before, change.after)
		emit("path_change_confirmed_timestamp_seconds", float64(s.confirmed.Unix()), change.hop, change.before, change.after)
	}
	if s.result == nil {
		emit("success", 0)
		return
	}
	emit("success", 1)
	stop := s.result.StopReason
	if stop.Reason == trace.StopReasonDestination {
		emit("reached", 1)
		emit("hops", float64(stop.Hop))
	} else {
		emit("reached", 0)
	}
	missing := 0
	for i, row := range s.result.Hops {
		ttl := strconv.Itoa(i + 1)
		seen := map[string]bool{}
		var sum, low, high time.Duration
		replies := 0
		for _, h := range row {
			if !h.Success || h.Address == nil {
				continue
			}
			if replies == 0 || h.RTT < low {
				low = h.RTT
			}
			high = max(high, h.RTT)
			sum += h.RTT
			replies++
			ip := h.Address.String()
			if !seen[ip] {
				emit("hop_info", 1, t.routerLabels(ttl, ip)...)
				seen[ip] = true
			}
		}
		if len(row) > 0 {
			emit("hop_response_ratio", float64(replies)/float64(len(row)), ttl)
		}
		if replies == 0 {
			missing++
			continue
		}
		emit("hop_rtt_seconds", sum.Seconds()/float64(replies), ttl)
		emit("hop_rtt_min_seconds", low.Seconds(), ttl)
		emit("hop_rtt_max_seconds", high.Seconds(), ttl)
	}
	emit("unresponsive_hops", float64(missing))
}
