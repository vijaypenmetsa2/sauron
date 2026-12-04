package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/yusufpapurcu/wmi"

	"mordor/internal/model"
)

func platformInit() {}

func wantDiskIO(name string) bool { return true }

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

func dialDocker(ctx context.Context) (net.Conn, error) {
	return winio.DialPipeContext(ctx, `\\.\pipe\docker_engine`)
}

// reading is one sensor from LibreHardwareMonitor (web JSON or WMI).
type reading struct {
	hw, kind, typ, label, unit string
	value                      float64
}

// ---- source detection (re-checked every 60s) ----

const (
	srcNone = iota
	srcLHMWeb
	srcLHMWMI
	srcOHMWMI
)

var (
	lhmSrc     = -1
	lhmChecked time.Time
	lhmHTTP    = &http.Client{Timeout: 1500 * time.Millisecond}
	fb         model.Stats // cached WMI fallback readings
	fbT        time.Time
)

func collectPlatform(s *model.Stats) []model.GPU {
	if lhmSrc <= srcNone && time.Since(lhmChecked) > 60*time.Second {
		lhmChecked = time.Now()
		lhmSrc = srcNone
		if r := lhmFromWeb(); r != nil {
			lhmSrc = srcLHMWeb
		} else if r := lhmFromWMI(`root\LibreHardwareMonitor`); r != nil {
			lhmSrc = srcLHMWMI
		} else if r := lhmFromWMI(`root\OpenHardwareMonitor`); r != nil {
			lhmSrc = srcOHMWMI
		}
	}
	var rs []reading
	switch lhmSrc {
	case srcLHMWeb:
		rs = lhmFromWeb()
	case srcLHMWMI:
		rs = lhmFromWMI(`root\LibreHardwareMonitor`)
	case srcOHMWMI:
		rs = lhmFromWMI(`root\OpenHardwareMonitor`)
	}
	if lhmSrc > srcNone && rs == nil {
		lhmSrc = srcNone // it went away; fall back and re-detect later
	}
	if rs == nil {
		// WMI is expensive (it wakes WmiPrvSE); sample it at most every 3s.
		if time.Since(fbT) > 3*time.Second {
			fb = model.Stats{}
			windowsFallback(&fb)
			fbT = time.Now()
		}
		s.Sensors = append(s.Sensors, fb.Sensors...)
		if fb.CPU.FreqMHz > 0 {
			s.CPU.FreqMHz = fb.CPU.FreqMHz
		}
		s.CPU.TempC = fb.CPU.TempC
		s.Notes = append(s.Notes, "Limited sensors on Windows: run LibreHardwareMonitor (with 'Remote Web Server' enabled) for full temps, clocks, fans and power.")
		return nil
	}
	return applyReadings(s, rs)
}

// ---- LibreHardwareMonitor web server: http://127.0.0.1:8085/data.json ----

type lhmNode struct {
	Text     string    `json:"Text"`
	Value    string    `json:"Value"`
	ImageURL string    `json:"ImageURL"`
	Type     string    `json:"Type"`
	Children []lhmNode `json:"Children"`
}

func lhmFromWeb() []reading {
	resp, err := lhmHTTP.Get("http://127.0.0.1:8085/data.json")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var root lhmNode
	if json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&root) != nil {
		return nil
	}
	var out []reading
	var walk func(n *lhmNode, parents []*lhmNode)
	walk = func(n *lhmNode, parents []*lhmNode) {
		if len(n.Children) == 0 {
			if n.Value == "" || len(parents) < 2 {
				return
			}
			cat, hw := parents[len(parents)-1], parents[len(parents)-2]
			v, unit, ok := parseValue(n.Value)
			if !ok {
				return
			}
			typ := typeFromCategory(cat.Text)
			if n.Type != "" {
				typ = typeFromSensorType(n.Type)
			}
			out = append(out, reading{hw: hw.Text, kind: kindFromImage(hw.ImageURL), typ: typ, label: n.Text, value: v, unit: unit})
			return
		}
		ps := append(parents, n)
		for i := range n.Children {
			walk(&n.Children[i], ps[:len(ps):len(ps)])
		}
	}
	walk(&root, nil)
	if len(out) == 0 {
		return nil
	}
	return out
}

var valueRe = regexp.MustCompile(`^\s*(-?[0-9]+(?:[.,][0-9]+)?)\s*(.*)$`)

func parseValue(s string) (float64, string, bool) {
	m := valueRe.FindStringSubmatch(s)
	if m == nil {
		return 0, "", false
	}
	v, err := strconv.ParseFloat(strings.Replace(m[1], ",", ".", 1), 64)
	if err != nil {
		return 0, "", false
	}
	return v, strings.TrimSpace(m[2]), true
}

func typeFromCategory(c string) string {
	c = strings.ToLower(c)
	switch {
	case strings.HasPrefix(c, "temp"):
		return "temp"
	case strings.HasPrefix(c, "fan"):
		return "fan"
	case strings.HasPrefix(c, "volt"):
		return "voltage"
	case strings.HasPrefix(c, "power"):
		return "power"
	case strings.HasPrefix(c, "current"):
		return "current"
	case strings.HasPrefix(c, "clock"), strings.HasPrefix(c, "freq"):
		return "clock"
	case strings.HasPrefix(c, "load"), strings.HasPrefix(c, "control"), strings.HasPrefix(c, "level"):
		return "load"
	case strings.HasPrefix(c, "data"), strings.HasPrefix(c, "smalldata"):
		return "data"
	}
	return "other"
}

func typeFromSensorType(t string) string {
	switch strings.ToLower(t) {
	case "temperature":
		return "temp"
	case "fan":
		return "fan"
	case "voltage":
		return "voltage"
	case "power":
		return "power"
	case "current":
		return "current"
	case "clock", "frequency":
		return "clock"
	case "load", "control", "level":
		return "load"
	case "data", "smalldata":
		return "data"
	}
	return "other"
}

func kindFromImage(u string) string {
	u = strings.ToLower(u)
	switch {
	case strings.Contains(u, "cpu"):
		return "cpu"
	case strings.Contains(u, "nvidia"):
		return "gpu-nvidia"
	case strings.Contains(u, "ati"), strings.Contains(u, "amd"):
		return "gpu-amd"
	case strings.Contains(u, "intel"):
		return "gpu-intel"
	case strings.Contains(u, "hdd"), strings.Contains(u, "nvme"), strings.Contains(u, "ssd"):
		return "storage"
	case strings.Contains(u, "ram"):
		return "memory"
	}
	return "other"
}

// ---- LibreHardwareMonitor / OpenHardwareMonitor WMI ----

type wmiHardware struct {
	Name         string
	Identifier   string
	HardwareType string
}

type wmiSensor struct {
	Name       string
	SensorType string
	Parent     string
	Value      float32
}

func lhmFromWMI(ns string) []reading {
	var hws []wmiHardware
	if err := wmi.QueryNamespace("SELECT Name, Identifier, HardwareType FROM Hardware", &hws, ns); err != nil || len(hws) == 0 {
		return nil
	}
	var ss []wmiSensor
	if err := wmi.QueryNamespace("SELECT Name, SensorType, Parent, Value FROM Sensor", &ss, ns); err != nil {
		return nil
	}
	hwBy := map[string]wmiHardware{}
	for _, h := range hws {
		hwBy[h.Identifier] = h
	}
	units := map[string]string{"temp": "°C", "fan": "RPM", "voltage": "V", "power": "W", "current": "A", "clock": "MHz", "load": "%"}
	var out []reading
	for _, s := range ss {
		h := hwBy[s.Parent]
		typ := typeFromSensorType(s.SensorType)
		unit := units[typ]
		if typ == "data" {
			unit = "GB"
			if strings.EqualFold(s.SensorType, "SmallData") {
				unit = "MB"
			}
		}
		kind := "other"
		ht := strings.ToLower(h.HardwareType)
		switch {
		case strings.Contains(ht, "cpu"):
			kind = "cpu"
		case strings.Contains(ht, "nvidia"):
			kind = "gpu-nvidia"
		case strings.Contains(ht, "amd") || strings.Contains(ht, "ati"):
			kind = "gpu-amd"
		case strings.Contains(ht, "gpuintel"):
			kind = "gpu-intel"
		case strings.Contains(ht, "storage") || strings.Contains(ht, "hdd"):
			kind = "storage"
		case strings.Contains(ht, "memory") || strings.Contains(ht, "ram"):
			kind = "memory"
		}
		name := h.Name
		if name == "" {
			name = s.Parent
		}
		out = append(out, reading{hw: name, kind: kind, typ: typ, label: s.Name, value: float64(s.Value), unit: unit})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var coreClockRe = regexp.MustCompile(`(?i)core #\d+$`)

// applyReadings turns LHM readings into sensors + summary fields.
func applyReadings(s *model.Stats, rs []reading) []model.GPU {
	gpuIdx := map[string]int{}
	var gpus []model.GPU
	var cpuTemp, cpuPower *float64
	cpuTempRank := 99
	var coreFreqs []float64

	for _, r := range rs {
		v := round2(r.value)
		s.Sensors = append(s.Sensors, model.Sensor{Chip: r.hw, Label: r.label, Type: r.typ, Value: v, Unit: r.unit})
		l := strings.ToLower(r.label)
		switch {
		case r.kind == "cpu":
			if r.typ == "temp" {
				for rank, want := range []string{"cpu package", "core (tctl/tdie)", "core (tdie)", "core (tctl)", "core max", "core average", "cpu cores"} {
					if l == want && rank < cpuTempRank {
						vv := v
						cpuTemp, cpuTempRank = &vv, rank
					}
				}
			}
			if r.typ == "power" && (l == "cpu package" || l == "package") && cpuPower == nil {
				vv := v
				cpuPower = &vv
			}
			if r.typ == "clock" && coreClockRe.MatchString(r.label) {
				coreFreqs = append(coreFreqs, round1(v))
			}
		case strings.HasPrefix(r.kind, "gpu-"):
			i, ok := gpuIdx[r.hw]
			if !ok {
				i = len(gpus)
				gpuIdx[r.hw] = i
				gpus = append(gpus, model.GPU{Index: i, Name: r.hw, Vendor: strings.TrimPrefix(r.kind, "gpu-")})
			}
			g := &gpus[i]
			vv := v
			switch {
			case r.typ == "temp" && l == "gpu core":
				g.TempC = &vv
			case r.typ == "temp" && strings.Contains(l, "hot spot"):
				g.HotspotC = &vv
			case r.typ == "temp" && g.TempC == nil:
				g.TempC = &vv
			case r.typ == "load" && l == "gpu core":
				g.Usage = &vv
			case r.typ == "clock" && l == "gpu core":
				g.CoreClockMHz = &vv
			case r.typ == "clock" && l == "gpu memory":
				g.MemClockMHz = &vv
			case r.typ == "power" && (strings.Contains(l, "package") || l == "gpu power" || g.PowerW == nil):
				g.PowerW = &vv
			case r.typ == "load" && l == "gpu fan":
				g.FanPercent = &vv
			case r.typ == "data" && strings.Contains(l, "memory used"):
				u := toBytes(v, r.unit)
				g.MemUsed = &u
			case r.typ == "data" && strings.Contains(l, "memory total"):
				u := toBytes(v, r.unit)
				g.MemTotal = &u
			}
		case r.kind == "storage":
			if r.typ == "temp" {
				found := false
				for _, d := range s.DiskTemps {
					if d.Name == r.hw {
						found = true
					}
				}
				if !found {
					s.DiskTemps = append(s.DiskTemps, model.DiskTemp{Name: r.hw, TempC: v})
				}
			}
		}
	}
	s.CPU.TempC, s.CPU.PowerW = cpuTemp, cpuPower
	if len(coreFreqs) > 0 {
		var sum float64
		for _, f := range coreFreqs {
			sum += f
		}
		s.CPU.PerCoreFreq = coreFreqs
		s.CPU.FreqMHz = round1(sum / float64(len(coreFreqs)))
	}
	return gpus
}

func toBytes(v float64, unit string) uint64 {
	switch strings.ToUpper(unit) {
	case "GB":
		return uint64(v * (1 << 30))
	case "MB":
		return uint64(v * (1 << 20))
	case "KB":
		return uint64(v * (1 << 10))
	}
	return uint64(v)
}

// ---- built-in fallback without LibreHardwareMonitor ----

type thermalZone struct {
	InstanceName       string
	CurrentTemperature uint32
}

type procPerf struct {
	Name                        string
	PercentProcessorPerformance uint64
	ProcessorFrequency          uint64
}

func windowsFallback(s *model.Stats) {
	var pp []procPerf
	if wmi.Query("SELECT Name, PercentProcessorPerformance, ProcessorFrequency FROM Win32_PerfFormattedData_Counters_ProcessorInformation WHERE Name='_Total'", &pp) == nil && len(pp) > 0 {
		f := round1(float64(pp[0].ProcessorFrequency) * float64(pp[0].PercentProcessorPerformance) / 100)
		if f > 0 {
			s.CPU.FreqMHz = f
			s.Sensors = append(s.Sensors, model.Sensor{Chip: "CPU", Label: "Effective Clock", Type: "clock", Value: f, Unit: "MHz"})
		}
	}
	var tz []thermalZone
	if wmi.QueryNamespace("SELECT InstanceName, CurrentTemperature FROM MSAcpi_ThermalZoneTemperature", &tz, `root\wmi`) == nil {
		for i, z := range tz {
			c := round1(float64(z.CurrentTemperature)/10 - 273.15)
			if c <= 0 || c > 150 {
				continue
			}
			label := "Zone " + strconv.Itoa(i)
			if p := strings.LastIndex(z.InstanceName, "\\"); p >= 0 {
				label = z.InstanceName[p+1:]
			}
			s.Sensors = append(s.Sensors, model.Sensor{Chip: "ACPI Thermal", Label: label, Type: "temp", Value: c, Unit: "°C"})
			if s.CPU.TempC == nil || c > *s.CPU.TempC {
				cc := c
				s.CPU.TempC = &cc
			}
		}
	}
}
