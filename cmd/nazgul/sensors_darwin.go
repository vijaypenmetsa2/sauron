package main

import (
	"fmt"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mordor/internal/model"
)

// macOS: hardware sensors come from `powermetrics` (needs root, which the
// launchd daemon has). It is sampled every 10s in the background.

var (
	pmMu     sync.Mutex
	pmValues map[string]model.Sensor
	pmOrder  []string
)

func wantDiskIO(name string) bool { return true }

func platformInit() {
	go func() {
		for {
			readPowermetrics()
			time.Sleep(10 * time.Second)
		}
	}()
}

var pmLine = regexp.MustCompile(`^\s*([A-Za-z][A-Za-z0-9 ()+\-_/]*?):\s+(-?[0-9.]+)\s*(mW|W|MHz|C|rpm|%)`)

func readPowermetrics() {
	samplers := "cpu_power,gpu_power,thermal"
	if runtime.GOARCH == "amd64" {
		samplers += ",smc"
	}
	out, err := runCmd(8*time.Second, "/usr/bin/powermetrics", "-n", "1", "-i", "1000", "--samplers", samplers)
	if err != nil && len(out) == 0 {
		return
	}
	vals := map[string]model.Sensor{}
	var order []string
	for _, line := range strings.Split(string(out), "\n") {
		m := pmLine.FindStringSubmatch(line)
		if m == nil || strings.Contains(strings.ToLower(m[1]), "idle") {
			continue
		}
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			continue
		}
		label := strings.TrimSpace(m[1])
		var s model.Sensor
		switch m[3] {
		case "mW":
			s = model.Sensor{Type: "power", Value: round2(v / 1000), Unit: "W"}
		case "W":
			s = model.Sensor{Type: "power", Value: round2(v), Unit: "W"}
		case "MHz":
			s = model.Sensor{Type: "clock", Value: v, Unit: "MHz"}
		case "C":
			s = model.Sensor{Type: "temp", Value: v, Unit: "°C"}
		case "rpm":
			s = model.Sensor{Type: "fan", Value: v, Unit: "RPM"}
		case "%":
			if !strings.Contains(strings.ToLower(label), "residency") {
				continue
			}
			s = model.Sensor{Type: "load", Value: v, Unit: "%"}
		}
		s.Label = label
		s.Chip = "SoC"
		ll := strings.ToLower(label)
		switch {
		case strings.HasPrefix(ll, "gpu"):
			s.Chip = "GPU"
		case strings.HasPrefix(ll, "cpu") || strings.Contains(ll, "cluster") || strings.Contains(ll, "package"):
			s.Chip = "CPU"
		case strings.HasPrefix(ll, "fan"):
			s.Chip = "Fans"
		}
		if _, dup := vals[label]; !dup {
			order = append(order, label)
		}
		vals[label] = s
	}
	pmMu.Lock()
	pmValues, pmOrder = vals, order
	pmMu.Unlock()
}

var cpuNFreq = regexp.MustCompile(`^CPU (\d+) frequency$`)

func collectPlatform(s *model.Stats) []model.GPU {
	pmMu.Lock()
	vals, order := pmValues, pmOrder
	pmMu.Unlock()
	if vals == nil {
		s.Notes = append(s.Notes, "Waiting for powermetrics (requires the agent to run as root).")
		return nil
	}
	get := func(labels ...string) *float64 {
		for _, l := range labels {
			if v, ok := vals[l]; ok {
				x := v.Value
				return &x
			}
		}
		return nil
	}
	type core struct {
		n int
		f float64
	}
	var cores []core
	for _, l := range order {
		x := vals[l]
		if m := cpuNFreq.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[1])
			cores = append(cores, core{n, x.Value})
			continue // summarised below instead of one sensor per core
		}
		s.Sensors = append(s.Sensors, x)
	}
	if len(cores) > 0 {
		sort.Slice(cores, func(i, j int) bool { return cores[i].n < cores[j].n })
		var sum float64
		for _, c := range cores {
			s.CPU.PerCoreFreq = append(s.CPU.PerCoreFreq, c.f)
			s.Sensors = append(s.Sensors, model.Sensor{Chip: "CPU", Label: fmt.Sprintf("Core #%d", c.n), Type: "clock", Value: c.f, Unit: "MHz"})
			sum += c.f
		}
		s.CPU.FreqMHz = round1(sum / float64(len(cores)))
	} else if f := get("P-Cluster HW active frequency", "P0-Cluster HW active frequency"); f != nil {
		s.CPU.FreqMHz = *f
	}
	s.CPU.PowerW = get("CPU Power", "Intel energy model derived package power (CPUs+GT+SA)", "Package Power")
	s.CPU.TempC = get("CPU die temperature")

	g := model.GPU{Name: "Apple GPU", Vendor: "apple"}
	if runtime.GOARCH == "amd64" {
		g.Name, g.Vendor = "Integrated GPU", "intel"
	}
	g.Usage = get("GPU HW active residency", "GPU active residency")
	g.PowerW = get("GPU Power")
	g.CoreClockMHz = get("GPU HW active frequency", "GPU active frequency")
	g.TempC = get("GPU die temperature")
	if g.Usage == nil && g.PowerW == nil && g.CoreClockMHz == nil {
		return nil
	}
	return []model.GPU{g}
}
