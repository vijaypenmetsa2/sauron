package main

import (
	"log"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	psnet "github.com/shirou/gopsutil/v4/net"

	"mordor/internal/model"
)

// idleAfter: if Sauron hasn't asked for data in this long, collect slowly.
const idleAfter = 60 * time.Second
const idleInterval = 15 * time.Second

type collector struct {
	intervalMs atomic.Int64 // current sampling interval; Sauron can change it per request
	lastReq    atomic.Int64

	mu  sync.RWMutex
	cur model.Stats

	// static
	cpuModel string
	cores    int
	threads  int
	baseMHz  float64

	prevNet   map[string]psnet.IOCountersStat
	prevDisk  map[string]disk.IOCountersStat
	prevIOT   time.Time
	addrCache map[string][]string
	addrT     time.Time
	partCache []model.Disk
	partT     time.Time

	// results of slow collectors (guarded by mu)
	nvidia  []model.GPU
	docker  *model.Docker
	proxmox *model.Proxmox
	drives  []model.Drive

	hostInfo model.Host
	hostT    time.Time
}

func newCollector(interval time.Duration) *collector {
	c := &collector{prevNet: map[string]psnet.IOCountersStat{}, prevDisk: map[string]disk.IOCountersStat{}}
	c.setInterval(interval)
	c.lastReq.Store(time.Now().UnixMilli())
	if infos, err := cpu.Info(); err == nil && len(infos) > 0 {
		c.cpuModel = strings.TrimSpace(infos[0].ModelName)
		c.baseMHz = infos[0].Mhz
	}
	c.cores, _ = cpu.Counts(false)
	c.threads, _ = cpu.Counts(true)
	cpu.Percent(0, false) // prime
	cpu.Percent(0, true)
	platformInit()
	return c
}

const minInterval = 500 * time.Millisecond
const maxInterval = 5 * time.Second

func (c *collector) setInterval(d time.Duration) {
	if d < minInterval {
		d = minInterval
	}
	if d > maxInterval {
		d = maxInterval
	}
	c.intervalMs.Store(d.Milliseconds())
}

func (c *collector) interval() time.Duration {
	return time.Duration(c.intervalMs.Load()) * time.Millisecond
}

func (c *collector) idle() bool {
	return time.Since(time.UnixMilli(c.lastReq.Load())) > idleAfter
}

func (c *collector) snapshot() model.Stats {
	c.lastReq.Store(time.Now().UnixMilli())
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cur
}

// every runs fn periodically in its own goroutine, slowing down when idle.
func (c *collector) every(period func() time.Duration, name string, fn func()) {
	go func() {
		for {
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("%s collector panic: %v", name, r)
					}
				}()
				fn()
			}()
			wait := period()
			if c.idle() && wait < 30*time.Second {
				wait = 30 * time.Second
			}
			time.Sleep(wait)
		}
	}()
}

func (c *collector) loop() {
	fixed := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }
	c.every(func() time.Duration { return maxDur(c.interval(), 2*time.Second) }, "nvidia", func() {
		g := collectNvidia()
		c.mu.Lock()
		c.nvidia = g
		c.mu.Unlock()
	})
	c.every(func() time.Duration { return maxDur(c.interval(), 5*time.Second) }, "docker", func() {
		d := collectDocker()
		c.mu.Lock()
		c.docker = d
		c.mu.Unlock()
	})
	c.every(fixed(10*time.Second), "proxmox", func() {
		p := collectProxmox()
		c.mu.Lock()
		c.proxmox = p
		c.mu.Unlock()
	})
	c.every(fixed(60*time.Second), "smart", func() {
		s := collectSmart()
		c.mu.Lock()
		c.drives = s
		c.mu.Unlock()
	})

	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("collect panic: %v", r)
				}
			}()
			c.collect()
		}()
		if c.idle() {
			time.Sleep(idleInterval)
		} else {
			time.Sleep(c.interval())
		}
	}
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func (c *collector) collect() {
	now := time.Now()
	s := model.Stats{Version: version, CollectedAt: now.UnixMilli()}

	// Host info is mostly static; refresh it every 30s and derive uptime.
	if c.hostT.IsZero() || now.Sub(c.hostT) > 30*time.Second {
		if hi, err := host.Info(); err == nil {
			c.hostInfo = model.Host{
				Hostname: hi.Hostname, OS: hi.OS, Platform: hi.Platform, PlatformVersion: hi.PlatformVersion,
				Kernel: hi.KernelVersion, Arch: runtime.GOARCH, BootTime: hi.BootTime, Procs: hi.Procs,
				Container: hostRoot != "",
				VM:        hi.VirtualizationRole == "guest",
			}
			hostExtras(&c.hostInfo)
		}
		c.hostT = now
	}
	s.Host = c.hostInfo
	if s.Host.BootTime > 0 {
		s.Host.Uptime = uint64(now.Unix()) - s.Host.BootTime
	}

	// CPU
	s.CPU.Model, s.CPU.Cores, s.CPU.Threads = c.cpuModel, c.cores, c.threads
	if p, err := cpu.Percent(0, false); err == nil && len(p) > 0 {
		s.CPU.Usage = round1(p[0])
	}
	if p, err := cpu.Percent(0, true); err == nil {
		for i := range p {
			p[i] = round1(p[i])
		}
		s.CPU.PerCore = p
	}
	if l, err := load.Avg(); err == nil && runtime.GOOS != "windows" {
		s.CPU.Load = []float64{l.Load1, l.Load5, l.Load15}
	}
	s.CPU.FreqMHz = c.baseMHz

	// Memory
	if vm, err := mem.VirtualMemory(); err == nil {
		s.Memory = model.Memory{Total: vm.Total, Used: vm.Used, Available: vm.Available, UsedPercent: round1(vm.UsedPercent)}
	}
	if sw, err := mem.SwapMemory(); err == nil {
		s.Memory.SwapTotal, s.Memory.SwapUsed = sw.Total, sw.Used
	}

	// Partitions change rarely; refresh every 30s.
	if c.partCache == nil || now.Sub(c.partT) > 30*time.Second {
		c.partCache = collectPartitions()
		c.partT = now
	}
	s.Disks = c.partCache

	dt := now.Sub(c.prevIOT).Seconds()
	first := c.prevIOT.IsZero()
	c.prevIOT = now

	// Disk IO
	if io, err := disk.IOCounters(); err == nil {
		for name, v := range io {
			if !wantDiskIO(name) {
				continue
			}
			d := model.DiskIO{Name: name}
			if p, ok := c.prevDisk[name]; ok && !first && dt > 0 {
				d.ReadBps = rate(v.ReadBytes, p.ReadBytes, dt)
				d.WriteBps = rate(v.WriteBytes, p.WriteBytes, dt)
			}
			s.DiskIO = append(s.DiskIO, d)
		}
		c.prevDisk = io
		sort.Slice(s.DiskIO, func(i, j int) bool { return s.DiskIO[i].Name < s.DiskIO[j].Name })
	}

	// Network
	if c.addrCache == nil || now.Sub(c.addrT) > 60*time.Second {
		c.addrCache = map[string][]string{}
		if ifs, err := psnet.Interfaces(); err == nil {
			for _, i := range ifs {
				for _, a := range i.Addrs {
					c.addrCache[i.Name] = append(c.addrCache[i.Name], a.Addr)
				}
			}
		}
		c.addrT = now
	}
	if nio, err := psnet.IOCounters(true); err == nil {
		next := map[string]psnet.IOCountersStat{}
		for _, v := range nio {
			next[v.Name] = v
			if skipNetIf(v.Name) || (v.BytesRecv == 0 && v.BytesSent == 0) {
				continue
			}
			n := model.NetIf{Name: v.Name, RxTotal: v.BytesRecv, TxTotal: v.BytesSent, Addrs: c.addrCache[v.Name], Virtual: virtualNetIf(v.Name)}
			if p, ok := c.prevNet[v.Name]; ok && !first && dt > 0 {
				n.RxBps = rate(v.BytesRecv, p.BytesRecv, dt)
				n.TxBps = rate(v.BytesSent, p.BytesSent, dt)
			}
			if !n.Virtual {
				s.NetTotal.RxBps += n.RxBps
				s.NetTotal.TxBps += n.TxBps
			}
			s.Net = append(s.Net, n)
		}
		c.prevNet = next
		sort.Slice(s.Net, func(i, j int) bool {
			if s.Net[i].Virtual != s.Net[j].Virtual {
				return !s.Net[i].Virtual
			}
			return s.Net[i].Name < s.Net[j].Name
		})
	}

	// Platform sensors (hwmon / LibreHardwareMonitor / powermetrics)
	pgpus := collectPlatform(&s)

	c.mu.RLock()
	nv, dk, px, drives := c.nvidia, c.docker, c.proxmox, c.drives
	c.mu.RUnlock()

	// GPUs: NVIDIA from nvidia-smi wins; add platform GPUs not covered.
	s.GPUs = append([]model.GPU{}, nv...)
	for _, g := range pgpus {
		if g.Vendor == "nvidia" && len(nv) > 0 {
			continue
		}
		g.Index = len(s.GPUs)
		s.GPUs = append(s.GPUs, g)
	}
	for i := range nv {
		addGPUSensors(&s, nv[i])
	}

	// Disk temps from SMART fill gaps.
	have := map[string]bool{}
	for _, t := range s.DiskTemps {
		have[t.Name] = true
	}
	s.Drives = drives
	for _, d := range drives {
		if d.TempC == nil {
			continue
		}
		label := d.Name
		if d.Model != "" {
			label = d.Name + " (" + d.Model + ")"
		}
		if have[d.Name] {
			continue // the kernel already reports this drive's temperature
		}
		s.Sensors = append(s.Sensors, model.Sensor{Chip: "Drives (SMART)", Label: label, Type: "temp", Value: *d.TempC, Unit: "°C"})
		s.DiskTemps = append(s.DiskTemps, model.DiskTemp{Name: d.Name, TempC: *d.TempC})
	}
	sort.Slice(s.DiskTemps, func(i, j int) bool { return s.DiskTemps[i].Name < s.DiskTemps[j].Name })
	for i := range s.DiskIO {
		for _, t := range s.DiskTemps {
			if strings.HasPrefix(s.DiskIO[i].Name, t.Name) {
				v := t.TempC
				s.DiskIO[i].TempC = &v
				break
			}
		}
	}

	s.Docker = dk
	s.Proxmox = px

	c.mu.Lock()
	c.cur = s
	c.mu.Unlock()
}

func addGPUSensors(s *model.Stats, g model.GPU) {
	chip := g.Name
	add := func(label, typ, unit string, v *float64) {
		if v != nil {
			s.Sensors = append(s.Sensors, model.Sensor{Chip: chip, Label: label, Type: typ, Value: *v, Unit: unit})
		}
	}
	add("GPU Core", "temp", "°C", g.TempC)
	add("GPU Hot Spot", "temp", "°C", g.HotspotC)
	add("GPU Core", "clock", "MHz", g.CoreClockMHz)
	add("GPU Memory", "clock", "MHz", g.MemClockMHz)
	add("GPU Power", "power", "W", g.PowerW)
	add("GPU Core", "load", "%", g.Usage)
	add("GPU Fan", "fan", "%", g.FanPercent)
}

func collectPartitions() []model.Disk {
	parts, err := disk.Partitions(false)
	if err != nil {
		return nil
	}
	var out []model.Disk
	seen := map[string]bool{}
	for _, p := range parts {
		if skipFS(p.Fstype) || skipMount(p.Mountpoint) {
			continue
		}
		u, err := disk.Usage(hostRoot + p.Mountpoint)
		if err != nil || u.Total == 0 {
			continue
		}
		key := p.Device
		if runtime.GOOS == "darwin" {
			key = p.Mountpoint
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, model.Disk{Device: p.Device, Mount: p.Mountpoint, FSType: p.Fstype, Total: u.Total, Used: u.Used, UsedPercent: round1(u.UsedPercent)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mount < out[j].Mount })
	return out
}

func skipFS(fs string) bool {
	switch strings.ToLower(fs) {
	case "squashfs", "overlay", "tmpfs", "devtmpfs", "autofs", "iso9660", "udf", "nullfs", "devfs", "proc", "sysfs", "ramfs", "fuse.lxcfs", "efivarfs":
		return true
	}
	return false
}

func skipMount(m string) bool {
	if strings.Contains(m, "/@") || strings.HasPrefix(m, "/host") { // Synology internal (@docker, @appstore…)
		return true
	}
	prefixes := []string{"/snap/", "/etc/", "/usr/", "/var/lib/docker/", "/run/", "/dev/", "/sys/", "/proc/", "/private/var/vm", "/System/Volumes/VM", "/System/Volumes/Preboot", "/System/Volumes/Update", "/System/Volumes/xarts", "/System/Volumes/iSCPreboot", "/System/Volumes/Hardware", "/Library/Developer/CoreSimulator"}
	for _, p := range prefixes {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

func skipNetIf(n string) bool {
	l := strings.ToLower(n)
	if l == "lo" || l == "lo0" || strings.HasPrefix(l, "loopback") {
		return true
	}
	for _, p := range []string{"veth", "tap", "fwbr", "fwpr", "fwln", "isatap", "teredo", "6to4", "gif", "stf", "anpi", "ap1", "awdl", "llw", "utun"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

func virtualNetIf(n string) bool {
	l := strings.ToLower(n)
	for _, p := range []string{"tailscale", "docker", "br-", "vmbr", "virbr", "wg", "tun", "zt", "vethernet", "vmnet", "vboxnet", "bond", "cni", "flannel", "cali", "lxc"} {
		if strings.HasPrefix(l, p) || strings.Contains(l, "virtual") || strings.Contains(l, "tailscale") {
			return true
		}
	}
	return false
}

func rate(cur, prev uint64, dt float64) float64 {
	if cur < prev || dt <= 0 {
		return 0
	}
	return float64(cur-prev) / dt
}

func round1(f float64) float64 {
	return float64(int64(f*10+0.5)) / 10
}

func fptr(f float64) *float64 { return &f }
