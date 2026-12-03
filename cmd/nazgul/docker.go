package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"mordor/internal/model"
)

var dockerClient = &http.Client{
	Timeout: 6 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialDocker(ctx)
		},
		MaxIdleConns:    2,
		IdleConnTimeout: 30 * time.Second,
	},
}

type dockerPrev struct {
	t                  time.Time
	cpuTotal, sysTotal uint64
	rx, tx, rd, wr     uint64
}

var (
	dockerPrevMu sync.Mutex
	dockerPrevs  = map[string]dockerPrev{}
	dockerSeen   bool // a docker daemon has answered at least once
)

func dockerGet(path string, v any) error {
	resp, err := dockerClient.Get("http://docker" + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("docker %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

type dockerStats struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage  uint64   `json:"total_usage"`
			PercpuUsage []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     int    `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
	BlkioStats struct {
		IOServiceBytesRecursive []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
}

func collectDocker() *model.Docker {
	var list []struct {
		ID     string   `json:"Id"`
		Names  []string `json:"Names"`
		Image  string   `json:"Image"`
		State  string   `json:"State"`
		Status string   `json:"Status"`
	}
	if err := dockerGet("/containers/json?all=1", &list); err != nil {
		if dockerSeen {
			return &model.Docker{Error: err.Error()}
		}
		return nil // no docker on this machine
	}
	dockerSeen = true

	out := make([]model.Container, len(list))
	var wg sync.WaitGroup
	for i, c := range list {
		name := c.ID[:12]
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out[i] = model.Container{ID: c.ID[:12], Name: name, Image: c.Image, State: c.State, Status: c.Status}
		if c.State != "running" {
			continue
		}
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			var st dockerStats
			if dockerGet("/containers/"+id+"/stats?stream=false&one-shot=true", &st) != nil {
				return
			}
			fillContainer(&out[i], id, &st)
		}(i, c.ID)
	}
	wg.Wait()

	// forget containers that are gone
	dockerPrevMu.Lock()
	live := map[string]bool{}
	for _, c := range list {
		live[c.ID] = true
	}
	for id := range dockerPrevs {
		if !live[id] {
			delete(dockerPrevs, id)
		}
	}
	dockerPrevMu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if (out[i].State == "running") != (out[j].State == "running") {
			return out[i].State == "running"
		}
		return out[i].Name < out[j].Name
	})
	return &model.Docker{Containers: out}
}

func fillContainer(c *model.Container, id string, st *dockerStats) {
	now := time.Now()
	mu := st.MemoryStats.Usage
	// Match `docker stats`: subtract page cache.
	if v, ok := st.MemoryStats.Stats["inactive_file"]; ok && v < mu {
		mu -= v
	} else if v, ok := st.MemoryStats.Stats["total_inactive_file"]; ok && v < mu {
		mu -= v
	}
	c.MemUsed, c.MemLimit = mu, st.MemoryStats.Limit

	var rx, tx, rd, wr uint64
	for _, n := range st.Networks {
		rx += n.RxBytes
		tx += n.TxBytes
	}
	for _, b := range st.BlkioStats.IOServiceBytesRecursive {
		switch strings.ToLower(b.Op) {
		case "read":
			rd += b.Value
		case "write":
			wr += b.Value
		}
	}
	cur := dockerPrev{t: now, cpuTotal: st.CPUStats.CPUUsage.TotalUsage, sysTotal: st.CPUStats.SystemCPUUsage, rx: rx, tx: tx, rd: rd, wr: wr}

	dockerPrevMu.Lock()
	prev, ok := dockerPrevs[id]
	dockerPrevs[id] = cur
	dockerPrevMu.Unlock()
	if !ok {
		return
	}
	cpus := st.CPUStats.OnlineCPUs
	if cpus == 0 {
		cpus = len(st.CPUStats.CPUUsage.PercpuUsage)
	}
	if cpus == 0 {
		cpus = 1
	}
	if cur.sysTotal > prev.sysTotal && cur.cpuTotal >= prev.cpuTotal {
		c.CPU = round1(float64(cur.cpuTotal-prev.cpuTotal) / float64(cur.sysTotal-prev.sysTotal) * float64(cpus) * 100)
	}
	dt := now.Sub(prev.t).Seconds()
	c.NetRxBps = rate(rx, prev.rx, dt)
	c.NetTxBps = rate(tx, prev.tx, dt)
	c.BlkReadBps = rate(rd, prev.rd, dt)
	c.BlkWriteBps = rate(wr, prev.wr, dt)
}
