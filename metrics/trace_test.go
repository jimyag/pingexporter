//go:build !darwin || cgo

package metrics

import (
	"net"
	"testing"
	"time"

	"github.com/jimyag/pingexporter/config"
	"github.com/nxtrace/NTrace-core/trace"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestTraceMetrics(t *testing.T) {
	a := trace.Hop{Success: true, Address: &net.IPAddr{IP: net.IPv4(192, 0, 2, 1)}, RTT: 2 * time.Millisecond}
	b := trace.Hop{Success: true, Address: &net.IPAddr{IP: net.IPv4(192, 0, 2, 2)}, RTT: 8 * time.Millisecond}
	r := &trace.Result{Hops: [][]trace.Hop{{a, b, {}}, {{}, {}, {}}, {b, b, b}}, StopReason: &trace.StopReason{Reason: trace.StopReasonDestination, Hop: 3}}
	c := newTraceCollector(&Ping{cfg: &config.Config{}, cl: config.NewCustomLabel(nil)})
	read := func(result *trace.Result) map[string][]float64 {
		c.results["test"] = traceSample{result: result}
		ch := make(chan prometheus.Metric, 64)
		c.collect(ch, "test", []string{"test", "192.0.2.2", "v4"})
		close(ch)
		values := map[string][]float64{}
		for m := range ch {
			var d dto.Metric
			if err := m.Write(&d); err != nil {
				t.Fatal(err)
			}
			for name, desc := range c.desc {
				if desc == m.Desc() {
					values[name] = append(values[name], d.GetGauge().GetValue())
				}
			}
		}
		return values
	}
	got := read(r)
	if len(got["hop_info"]) != 3 || len(got["hop_rtt_seconds"]) != 2 || got["hop_rtt_seconds"][0] != 0.005 || got["hop_response_ratio"][0] != 2.0/3 || got["hop_response_ratio"][1] != 0 || got["unresponsive_hops"][0] != 1 || got["hops"][0] != 3 || got["path_changes_total"] != nil {
		t.Fatal(got)
	}
	r.StopReason.Reason = trace.StopReasonMaxHops
	if got = read(r); got["success"][0] != 1 || got["reached"][0] != 0 || got["hops"] != nil {
		t.Fatal(got)
	}
	if got = read(nil); got["success"][0] != 0 || got["reached"] != nil || got["hop_info"] != nil {
		t.Fatal(got)
	}

	r.StopReason.Reason = trace.StopReasonDestination
	s := traceSample{result: r}
	for i, row := range [][]trace.Hop{{a, b}, {b, a, a}, {a}, {}, {a}, {a}} {
		r.Hops = [][]trace.Hop{row, {{}}, {b}}
		s.finished = time.Unix(int64(i+1), 0)
		s.trackPath(s.finished.Add(-time.Second))
		if (i < 5 && s.changes != 0) || (i == 5 && s.changes != 1) {
			t.Fatalf("step %d: changes %v", i, s.changes)
		}
	}
	if len(s.lastChange) != 1 || s.lastChange[0] != (hopChange{"1", "192.0.2.1,192.0.2.2", "192.0.2.1"}) || s.firstSeen.Unix() != 5 || s.confirmed.Unix() != 6 {
		t.Fatalf("wrong transition: %+v", s)
	}
	r.Hops = [][]trace.Hop{{a}, {b}}
	s.trackPath(s.finished)
	if s.changes != 1 {
		t.Fatal("single short trace counted")
	}
	s.trackPath(s.finished)
	if s.changes != 2 || s.lastChange[0] != (hopChange{"TTL", "3", "2"}) {
		t.Fatal("confirmed TTL change missed")
	}
	r.Hops = [][]trace.Hop{{b}, {a}, {b}}
	s.trackPath(s.finished)
	r.Hops = [][]trace.Hop{{b}, {b}}
	s.trackPath(s.finished)
	if s.changes != 3 || len(s.lastChange) != 1 || s.lastChange[0] != (hopChange{"1", "192.0.2.1", "192.0.2.2"}) {
		t.Fatal("a transient TTL change masked a confirmed first-hop change")
	}
}
