package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"mordor/internal/model"
)

var pveshPath, _ = exec.LookPath("pvesh")

type pveRes struct {
	VMID      int     `json:"vmid"`
	Name      string  `json:"name"`
	Type      string  `json:"type"`
	Node      string  `json:"node"`
	Status    string  `json:"status"`
	CPU       float64 `json:"cpu"`
	MaxCPU    float64 `json:"maxcpu"`
	Mem       uint64  `json:"mem"`
	MaxMem    uint64  `json:"maxmem"`
	Disk      uint64  `json:"disk"`
	MaxDisk   uint64  `json:"maxdisk"`
	NetIn     uint64  `json:"netin"`
	NetOut    uint64  `json:"netout"`
	DiskRead  uint64  `json:"diskread"`
	DiskWrite uint64  `json:"diskwrite"`
	Uptime    uint64  `json:"uptime"`
}

var (
	pvePrev  map[int]pveRes
	pvePrevT time.Time
)

func collectProxmox() *model.Proxmox {
	if pveshPath == "" {
		return nil
	}
	out, err := runCmd(15*time.Second, pveshPath, "get", "/cluster/resources", "--type", "vm", "--output-format", "json")
	if err != nil {
		return &model.Proxmox{Error: "pvesh: " + err.Error()}
	}
	var res []pveRes
	if err := json.Unmarshal(out, &res); err != nil {
		return &model.Proxmox{Error: "pvesh json: " + err.Error()}
	}
	node, _ := os.Hostname()
	if i := strings.IndexByte(node, '.'); i > 0 {
		node = node[:i]
	}
	local := 0
	for _, r := range res {
		if r.Node == node {
			local++
		}
	}

	now := time.Now()
	dt := now.Sub(pvePrevT).Seconds()
	next := map[int]pveRes{}
	p := &model.Proxmox{Node: node}
	for _, r := range res {
		next[r.VMID] = r
		if local > 0 && r.Node != node {
			continue // only this node's guests (other nodes run their own Nazgul)
		}
		g := model.Guest{VMID: r.VMID, Name: r.Name, Type: r.Type, Node: r.Node, Status: r.Status,
			CPU: round1(r.CPU * 100), MaxCPU: r.MaxCPU, Mem: r.Mem, MaxMem: r.MaxMem, Disk: r.Disk, MaxDisk: r.MaxDisk, Uptime: r.Uptime}
		if pr, ok := pvePrev[r.VMID]; ok && dt > 0 {
			g.NetInBps = rate(r.NetIn, pr.NetIn, dt)
			g.NetOutBps = rate(r.NetOut, pr.NetOut, dt)
			g.DiskReadBps = rate(r.DiskRead, pr.DiskRead, dt)
			g.DiskWriteBps = rate(r.DiskWrite, pr.DiskWrite, dt)
		}
		p.Guests = append(p.Guests, g)
	}
	pvePrev, pvePrevT = next, now
	sort.Slice(p.Guests, func(i, j int) bool { return p.Guests[i].VMID < p.Guests[j].VMID })
	return p
}
