// Package metrics is a tiny dependency-free Prometheus text-format exporter:
// labelled counters, histograms, process gauges and scrape-time collectors.
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

// Default is the process-wide registry used by the engine's instrumentation.
var Default = New()

var httpBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5}

type histogram struct {
	counts []uint64 // cumulative-on-write: counts[i] = observations <= buckets[i]
	sum    float64
	n      uint64
}

type Registry struct {
	mu         sync.Mutex
	counters   map[string]float64
	gauges     map[string]float64
	hists      map[string]*histogram
	help       map[string]string
	collectors []func(w io.Writer)
}

func New() *Registry {
	return &Registry{counters: map[string]float64{}, gauges: map[string]float64{},
		hists: map[string]*histogram{}, help: map[string]string{}}
}

// Help registers a HELP line for a metric family.
func (r *Registry) Help(name, text string) {
	r.mu.Lock()
	r.help[name] = text
	r.mu.Unlock()
}

func key(name string, kv []string) string {
	if len(kv) == 0 {
		return name
	}
	var b strings.Builder
	b.WriteString(name + "{")
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, kv[i], escape(kv[i+1]))
	}
	b.WriteByte('}')
	return b.String()
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// Inc adds 1 to a counter. kv is alternating label names and values.
func (r *Registry) Inc(name string, kv ...string) { r.Add(name, 1, kv...) }

func (r *Registry) Add(name string, v float64, kv ...string) {
	r.mu.Lock()
	r.counters[key(name, kv)] += v
	r.mu.Unlock()
}

// SetGauge sets a process-level gauge.
func (r *Registry) SetGauge(name string, v float64, kv ...string) {
	r.mu.Lock()
	r.gauges[key(name, kv)] = v
	r.mu.Unlock()
}

// Observe records a histogram observation (seconds).
func (r *Registry) Observe(name string, v float64, kv ...string) {
	k := key(name, kv)
	r.mu.Lock()
	h := r.hists[k]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(httpBuckets))}
		r.hists[k] = h
	}
	for i, ub := range httpBuckets {
		if v <= ub {
			h.counts[i]++
		}
	}
	h.sum += v
	h.n++
	r.mu.Unlock()
}

// AddCollector registers a function that writes extra gauge lines at scrape time.
func (r *Registry) AddCollector(f func(w io.Writer)) {
	r.mu.Lock()
	r.collectors = append(r.collectors, f)
	r.mu.Unlock()
}

func family(k string) string {
	if i := strings.IndexByte(k, '{'); i >= 0 {
		return k[:i]
	}
	return k
}

// Write renders every metric in Prometheus exposition format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	type line struct {
		k string
		v float64
	}
	dump := func(m map[string]float64, typ string) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		seen := map[string]bool{}
		for _, k := range keys {
			f := family(k)
			if !seen[f] {
				seen[f] = true
				if h := r.help[f]; h != "" {
					fmt.Fprintf(w, "# HELP %s %s\n", f, h)
				}
				fmt.Fprintf(w, "# TYPE %s %s\n", f, typ)
			}
			fmt.Fprintf(w, "%s %g\n", k, m[k])
		}
	}
	dump(r.counters, "counter")
	dump(r.gauges, "gauge")

	hkeys := make([]string, 0, len(r.hists))
	for k := range r.hists {
		hkeys = append(hkeys, k)
	}
	sort.Strings(hkeys)
	seen := map[string]bool{}
	for _, k := range hkeys {
		h := r.hists[k]
		f := family(k)
		labels := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(k, f), "{"), "}")
		if !seen[f] {
			seen[f] = true
			if t := r.help[f]; t != "" {
				fmt.Fprintf(w, "# HELP %s %s\n", f, t)
			}
			fmt.Fprintf(w, "# TYPE %s histogram\n", f)
		}
		sep := ""
		if labels != "" {
			sep = ","
		}
		for i, ub := range httpBuckets {
			fmt.Fprintf(w, "%s_bucket{%s%sle=\"%g\"} %d\n", f, labels, sep, ub, h.counts[i])
		}
		fmt.Fprintf(w, "%s_bucket{%s%sle=\"+Inf\"} %d\n", f, labels, sep, h.n)
		if labels != "" {
			labels = "{" + labels + "}"
		}
		fmt.Fprintf(w, "%s_sum%s %g\n%s_count%s %d\n", f, labels, h.sum, f, labels, h.n)
	}
	cs := append([]func(io.Writer){}, r.collectors...)
	r.mu.Unlock()
	for _, c := range cs {
		c(w)
	}
}
