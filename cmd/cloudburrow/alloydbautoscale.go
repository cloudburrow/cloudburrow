package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// alloyDBAutoscaleSignals reads what a read pool's autoscaler acts on
// (#2278): its serving nodes' mean CPU utilization, from their pods' CPU
// time since the last reading over each node's vCPUs (as
// instance/cpu/average_utilization is read, monitoringalloydb.go), and
// its connections across them, every node's server's backends (as
// instance/postgres/total_connections).
type alloyDBAutoscaleSignals struct {
	cfg config.Config
	api func() *alloydb.Server

	mu   sync.Mutex
	last map[string]cpuReading
}

type cpuReading struct {
	seconds float64
	at      time.Time
}

func (a *alloyDBAutoscaleSignals) read(name string) (float64, int64, bool) {
	srv := a.api()
	if srv == nil {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), sqlMetricsTimeout)
	defer cancel()
	var mi *alloydb.MetricInstance
	for _, m := range srv.MetricInstances("") {
		if m.Name == name {
			m := m
			mi = &m
		}
	}
	if mi == nil || !mi.Serving {
		return 0, 0, false
	}
	pods := monitoringSQL{kubeconfig: a.cfg.KubeconfigPath(), namespace: a.cfg.Cluster.Namespace}.pods(ctx)
	now := time.Now()
	var conns int64
	var util float64
	nodes, read := 0, false
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last == nil {
		a.last = map[string]cpuReading{}
	}
	for i, server := range mi.Servers {
		st, err := srv.NodeStats(ctx, name, i)
		if err != nil {
			continue
		}
		read = true
		for _, n := range st.ByState {
			conns += n
		}
		cpu, found := 0.0, false
		for pod, ps := range pods {
			if rest, ok := strings.CutPrefix(pod, server+"-"); ok && strings.Count(rest, "-") == 1 {
				cpu, found = cpu+ps.cpuSeconds, true
			}
		}
		if !found {
			continue
		}
		prev, had := a.last[server]
		a.last[server] = cpuReading{seconds: cpu, at: now}
		if had && cpu >= prev.seconds && now.After(prev.at) && mi.CPUs > 0 {
			util += (cpu - prev.seconds) / now.Sub(prev.at).Seconds() / float64(mi.CPUs)
			nodes++
		}
	}
	if nodes > 0 {
		util /= float64(nodes)
	}
	return util, conns, read
}
