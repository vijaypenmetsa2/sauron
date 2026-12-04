package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mordor/internal/model"
)

type Node struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"` // host:port
	AddedAt int64  `json:"addedAt"`
	// A Nazgul inside a VM/container points at the machine it runs on, so
	// its RAM/CPU/network aren't counted twice in totals.
	ParentID string `json:"parentId,omitempty"`
	VMID     int    `json:"vmid,omitempty"` // Proxmox guest ID on the parent, if known
}

// Point is one history sample (short keys keep payloads small).
type Point struct {
	T        int64    `json:"t"`
	CPU      float64  `json:"c"`
	Mem      float64  `json:"m"`
	CPUTemp  *float64 `json:"ct,omitempty"`
	GPUTemp  *float64 `json:"gt,omitempty"`
	GPUUsage *float64 `json:"gu,omitempty"`
	CPUPower *float64 `json:"cp,omitempty"`
	GPUPower *float64 `json:"gp,omitempty"`
	Rx       float64  `json:"rx"`
	Tx       float64  `json:"tx"`
	DiskR    float64  `json:"dr"`
	DiskW    float64  `json:"dw"`
	DiskTemp *float64 `json:"dt,omitempty"`
	Wall     *float64 `json:"wp,omitempty"` // wall power from a linked smart plug
}

type MinMax struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

type nodeState struct {
	Node
	mu        sync.RWMutex
	stats     *model.Stats
	online    bool
	lastSeen  int64
	lastErr   string
	latencyMs int64
	hist      []Point
	minmax    map[string]MinMax
	cancel    context.CancelFunc
}

type store struct {
	onStats func(n Node, st *model.Stats) // alert rules; called with no locks held
	wall    func(nodeID string) *float64  // set when smart plugs are configured
	cfg     config
	pollMs  atomic.Int64
	wake    chan struct{} // closed & replaced when the interval changes
	wakeMu  sync.Mutex
	mu      sync.RWMutex
	nodes   []*nodeState
	client  *http.Client
}

func newStore(cfg config) *store {
	s := &store{cfg: cfg, client: &http.Client{Timeout: 5 * time.Second}, wake: make(chan struct{})}
	s.pollMs.Store(cfg.PollInterval.Milliseconds())
	var set struct {
		PollMs int64 `json:"pollMs"`
	}
	if b, err := os.ReadFile(filepath.Join(cfg.DataDir, "settings.json")); err == nil && json.Unmarshal(b, &set) == nil && set.PollMs > 0 {
		s.pollMs.Store(clampPoll(time.Duration(set.PollMs) * time.Millisecond).Milliseconds())
	}
	return s
}

func (s *store) interval() time.Duration { return time.Duration(s.pollMs.Load()) * time.Millisecond }

func (s *store) setInterval(d time.Duration) time.Duration {
	d = clampPoll(d)
	s.pollMs.Store(d.Milliseconds())
	b, _ := json.Marshal(map[string]int64{"pollMs": d.Milliseconds()})
	os.WriteFile(filepath.Join(s.cfg.DataDir, "settings.json"), b, 0o644)
	s.wakeMu.Lock()
	close(s.wake) // wake every poller so the new rate applies immediately
	s.wake = make(chan struct{})
	s.wakeMu.Unlock()
	return d
}

func (s *store) wakeCh() chan struct{} {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wake
}

func (s *store) path() string { return filepath.Join(s.cfg.DataDir, "nodes.json") }

func (s *store) load() {
	b, err := os.ReadFile(s.path())
	if err != nil {
		return
	}
	var ns []Node
	if err := json.Unmarshal(b, &ns); err != nil {
		log.Printf("nodes.json: %v", err)
		return
	}
	for _, n := range ns {
		s.nodes = append(s.nodes, &nodeState{Node: n, minmax: map[string]MinMax{}})
	}
}

func (s *store) saveLocked() {
	ns := make([]Node, len(s.nodes))
	for i, n := range s.nodes {
		ns[i] = n.Node
	}
	b, _ := json.MarshalIndent(ns, "", "  ")
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		os.Rename(tmp, s.path())
	}
}

func (s *store) startAll() {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, n := range s.nodes {
		s.start(n)
	}
}

func (s *store) list() []*nodeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]*nodeState{}, s.nodes...)
}

func (s *store) get(id string) *nodeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, n := range s.nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func (s *store) findByAddress(addr string) *nodeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, n := range s.nodes {
		if n.Address == addr {
			return n
		}
	}
	return nil
}

// findByName returns the node with this name (case-insensitive) and whether it's online.
func (s *store) findByName(name string) (*nodeState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, n := range s.nodes {
		n.mu.RLock()
		match, online := strings.EqualFold(n.Name, name), n.online
		n.mu.RUnlock()
		if match {
			return n, online
		}
	}
	return nil, false
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *store) add(name, addr string) *nodeState {
	n := &nodeState{Node: Node{ID: newID(), Name: name, Address: addr, AddedAt: time.Now().UnixMilli()}, minmax: map[string]MinMax{}}
	s.mu.Lock()
	s.nodes = append(s.nodes, n)
	s.saveLocked()
	s.mu.Unlock()
	s.start(n)
	return n
}

func (s *store) update(id, name, addr string) *nodeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		if n.ID != id {
			continue
		}
		n.mu.Lock()
		if name != "" {
			n.Name = name
		}
		restart := addr != "" && addr != n.Address
		if restart {
			n.Address = addr
			n.hist = nil
			n.minmax = map[string]MinMax{}
			n.stats = nil
			n.online = false
		}
		n.mu.Unlock()
		s.saveLocked()
		if restart {
			n.cancel()
			s.start(n)
		}
		return n
	}
	return nil
}

// setParent marks a node as a guest running on parentID ("" = a physical machine).
func (s *store) setParent(id, parentID string, vmid int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	byID := map[string]*nodeState{}
	for _, n := range s.nodes {
		byID[n.ID] = n
	}
	n := byID[id]
	if n == nil {
		return fmt.Errorf("not found")
	}
	if parentID != "" {
		if parentID == id {
			return fmt.Errorf("A machine can't run on itself.")
		}
		p := byID[parentID]
		if p == nil {
			return fmt.Errorf("Host not found.")
		}
		if p.ParentID != "" {
			return fmt.Errorf("%s is itself a VM; pick the physical host.", p.Name)
		}
		for _, c := range s.nodes {
			if c.ParentID == id {
				return fmt.Errorf("%s has VMs linked to it, so it can't be a VM itself.", n.Name)
			}
		}
	} else {
		vmid = 0
	}
	n.mu.Lock()
	n.ParentID, n.VMID = parentID, vmid
	n.mu.Unlock()
	s.saveLocked()
	return nil
}

func (s *store) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, n := range s.nodes {
		if n.ID == id {
			if n.cancel != nil {
				n.cancel()
			}
			s.nodes = append(s.nodes[:i], s.nodes[i+1:]...)
			for _, c := range s.nodes { // its VMs become standalone machines
				if c.ParentID == id {
					c.mu.Lock()
					c.ParentID, c.VMID = "", 0
					c.mu.Unlock()
				}
			}
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *store) reorder(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pos := map[string]int{}
	for i, id := range ids {
		pos[id] = i
	}
	var ordered, rest []*nodeState
	ordered = make([]*nodeState, len(ids))
	for _, n := range s.nodes {
		if p, ok := pos[n.ID]; ok {
			ordered[p] = n
		} else {
			rest = append(rest, n)
		}
	}
	var out []*nodeState
	for _, n := range ordered {
		if n != nil {
			out = append(out, n)
		}
	}
	s.nodes = append(out, rest...)
	s.saveLocked()
}

func (s *store) start(n *nodeState) {
	ctx, cancel := context.WithCancel(context.Background())
	n.cancel = cancel
	go func() {
		next := time.Now()
		for {
			s.poll(ctx, n)
			iv := s.interval()
			next = next.Add(iv)
			if wait := time.Until(next); wait < 0 { // fell behind (slow agent): don't burst
				next = time.Now()
			}
			t := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-s.wakeCh():
				t.Stop()
				next = time.Now()
			case <-t.C:
			}
		}
	}()
}

func (s *store) poll(ctx context.Context, n *nodeState) {
	n.mu.RLock()
	addr := n.Address
	n.mu.RUnlock()

	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://%s/api/v1/stats?interval=%d", addr, s.pollMs.Load()), nil)
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	resp, err := s.client.Do(req)
	var st model.Stats
	if err == nil {
		if resp.StatusCode == http.StatusUnauthorized {
			err = fmt.Errorf("agent rejected token (reinstall with this Sauron's token)")
		} else if resp.StatusCode != 200 {
			err = fmt.Errorf("agent returned %s", resp.Status)
		} else {
			// Cap the reply so a misbehaving/compromised agent can't exhaust Sauron's memory.
			err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&st)
		}
		resp.Body.Close()
	}
	if ctx.Err() != nil {
		return
	}

	// Run the alert rules after the node lock is released (defers run in reverse).
	var notify func()
	defer func() {
		if notify != nil {
			notify()
		}
	}()
	n.mu.Lock()
	defer n.mu.Unlock()
	if err != nil {
		n.online = false
		n.lastErr = err.Error()
		return
	}
	n.online = true
	n.lastErr = ""
	n.lastSeen = time.Now().UnixMilli()
	n.latencyMs = time.Since(start).Milliseconds()
	n.stats = &st
	if s.onStats != nil {
		node, stp := n.Node, &st
		notify = func() { s.onStats(node, stp) }
	}

	p := Point{T: n.lastSeen, CPU: st.CPU.Usage, Mem: st.Memory.UsedPercent, CPUTemp: st.CPU.TempC, CPUPower: st.CPU.PowerW,
		Rx: st.NetTotal.RxBps, Tx: st.NetTotal.TxBps}
	for _, d := range st.DiskIO {
		p.DiskR += d.ReadBps
		p.DiskW += d.WriteBps
	}
	for _, d := range st.DiskTemps {
		v := d.TempC
		if p.DiskTemp == nil || v > *p.DiskTemp {
			p.DiskTemp = &v
		}
	}
	if len(st.GPUs) > 0 {
		g := st.GPUs[0]
		p.GPUTemp, p.GPUUsage, p.GPUPower = g.TempC, g.Usage, g.PowerW
	}
	if s.wall != nil {
		p.Wall = s.wall(n.ID)
	}
	n.hist = append(n.hist, p)
	cut := p.T - int64(s.cfg.HistoryMin)*60_000
	i := 0
	for i < len(n.hist) && n.hist[i].T < cut {
		i++
	}
	if i > 0 && i > len(n.hist)/8 { // trim in batches to avoid copying every poll
		n.hist = append(make([]Point, 0, len(n.hist)), n.hist[i:]...)
	}

	for _, x := range st.Sensors {
		k := x.Chip + "|" + x.Type + "|" + x.Label
		mm, ok := n.minmax[k]
		if !ok {
			mm = MinMax{x.Value, x.Value}
		}
		if x.Value < mm.Min {
			mm.Min = x.Value
		}
		if x.Value > mm.Max {
			mm.Max = x.Value
		}
		n.minmax[k] = mm
	}
}
