package metrics

import (
	"net"
	"sort"

	mon "github.com/digineo/go-ping/monitor"
	"github.com/jimyag/log"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/jimyag/pingexporter/config"
)

type Ping struct {
	monitor        *mon.Monitor
	cfg            *config.Config
	cl             *config.CustomLabel
	globalKey      []string
	bestDesc       *prometheus.Desc
	worstDesc      *prometheus.Desc
	meanDesc       *prometheus.Desc
	stdDevDesc     *prometheus.Desc
	lossDesc       *prometheus.Desc //package lost / packets send
	dnsSuccess     *prometheus.GaugeVec
	dnsLastSuccess *prometheus.GaugeVec
	dnsChanges     *prometheus.CounterVec
	trace          interface {
		collect(chan<- prometheus.Metric, string, []string)
		describe(chan<- *prometheus.Desc)
	}
}

func New(cfg *config.Config) *Ping {
	cl := config.NewCustomLabel(cfg.Targets)
	p := &Ping{
		cfg: cfg,
		cl:  cl,
	}
	p.init()
	m, err := cfg.GenMonitor(p.recordDNSLookup)
	if err != nil {
		log.Panic(err).Msg("gen monitor")
	}
	p.monitor = m
	for _, target := range cfg.Targets {
		if target.TraceInterval > 0 {
			startTrace(p)
			break
		}
	}
	return p
}

func (p *Ping) Collect(ch chan<- prometheus.Metric) {
	p.dnsSuccess.Collect(ch)
	p.dnsLastSuccess.Collect(ch)
	p.dnsChanges.Collect(ch)
	for key, metrics := range p.monitor.Export() {
		// addr ipAddr version
		addr, ipAddr, version := config.ParseMonitorKey(key)
		labelValues := []string{addr, ipAddr.String(), version}
		if p.globalKey != nil {
			for _, k := range p.globalKey {
				labelValues = append(labelValues, p.cfg.GlobalLabels[k])
			}
		}
		customLabelVal := p.cl.Values(p.cfg.TargetConfigByAddr(addr))
		labelValues = append(labelValues, customLabelVal...)
		if p.trace != nil {
			p.trace.collect(ch, key, labelValues)
		}
		if metrics.PacketsSent > metrics.PacketsLost {
			ch <- prometheus.MustNewConstMetric(p.bestDesc, prometheus.GaugeValue, float64(metrics.Best), labelValues...)
			ch <- prometheus.MustNewConstMetric(p.worstDesc, prometheus.GaugeValue, float64(metrics.Worst), labelValues...)
			ch <- prometheus.MustNewConstMetric(p.meanDesc, prometheus.GaugeValue, float64(metrics.Mean), labelValues...)
			ch <- prometheus.MustNewConstMetric(p.stdDevDesc, prometheus.GaugeValue, float64(metrics.StdDev), labelValues...)
		}
		loss := float64(metrics.PacketsLost) / float64(metrics.PacketsSent)
		ch <- prometheus.MustNewConstMetric(p.lossDesc, prometheus.GaugeValue, loss, labelValues...)
	}
}

func (p *Ping) Describe(ch chan<- *prometheus.Desc) {
	if p.trace != nil {
		p.trace.describe(ch)
	}
	p.dnsSuccess.Describe(ch)
	p.dnsLastSuccess.Describe(ch)
	p.dnsChanges.Describe(ch)
	ch <- p.bestDesc
	ch <- p.worstDesc
	ch <- p.meanDesc
	ch <- p.stdDevDesc
	ch <- p.lossDesc
}

func (p *Ping) init() {
	// base labels
	label := []string{"addr", "ip", "version"}
	if p.cfg.GlobalLabels != nil {
		p.globalKey = make([]string, 0, len(p.cfg.GlobalLabels))
		for k := range p.cfg.GlobalLabels {
			p.globalKey = append(p.globalKey, k)
		}
		sort.Strings(p.globalKey)
		label = append(label, p.globalKey...)
	}
	label = append(label, p.cl.Labels()...)
	p.bestDesc = newDesc("rtt_best", "best round trip time", label, nil)
	p.worstDesc = newDesc("rtt_worst", "worst round trip time", label, nil)
	p.meanDesc = newDesc("rtt_mean", "mean round trip time", label, nil)
	p.stdDevDesc = newDesc("rtt_std_dev", "standard deviation of round trip time", label, nil)
	p.lossDesc = newDesc("loss_ratio", "packets lost / packets sent", label, nil)
	dnsLabels := append([]string{"addr"}, p.cl.Labels()...)
	p.dnsSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ping_exporter_dns_lookup_success", Help: "Whether the latest DNS lookup succeeded (1 or 0).", ConstLabels: p.cfg.GlobalLabels,
	}, dnsLabels)
	p.dnsLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "ping_exporter_dns_last_success_timestamp_seconds", Help: "Unix timestamp of the last successful DNS lookup, or zero if none succeeded.", ConstLabels: p.cfg.GlobalLabels,
	}, dnsLabels)
	p.dnsChanges = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ping_exporter_dns_address_changes_total", Help: "Number of resolved address set changes after the first successful resolution.", ConstLabels: p.cfg.GlobalLabels,
	}, dnsLabels)
	for _, target := range p.cfg.Targets {
		if net.ParseIP(target.Addr) == nil {
			values := append([]string{target.Addr}, p.cl.Values(target)...)
			p.dnsSuccess.WithLabelValues(values...).Set(0)
			p.dnsLastSuccess.WithLabelValues(values...).Set(0)
			p.dnsChanges.WithLabelValues(values...).Add(0)
		}
	}
}

func (p *Ping) recordDNSLookup(addr string, success, changed bool) {
	values := append([]string{addr}, p.cl.Values(p.cfg.TargetConfigByAddr(addr))...)
	value := 0.0
	if success {
		value = 1
		p.dnsLastSuccess.WithLabelValues(values...).SetToCurrentTime()
		if changed {
			p.dnsChanges.WithLabelValues(values...).Inc()
		}
	}
	p.dnsSuccess.WithLabelValues(values...).Set(value)
}
func newDesc(name, help string, variableLabels []string, constLabels prometheus.Labels) *prometheus.Desc {
	return prometheus.NewDesc("ping_exporter_"+name, help, variableLabels, constLabels)
}
