package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"mordor/internal/model"
)

func platformInit() {}

func wantDiskIO(name string) bool {
	// Physical disks only: dm-* (LVM/crypt) and md* (RAID) sit on top of real
	// disks and would double-count I/O.
	for _, p := range []string{"loop", "ram", "zram", "zd", "sr", "fd", "nbd", "dm-", "md", "rbd", "drbd"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	_, err := os.Stat("/sys/block/" + name) // whole disks only, not partitions
	return err == nil
}

func readStr(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readNum(p string) (float64, bool) {
	s := readStr(p)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

var hwmonFile = regexp.MustCompile(`^(temp|fan|in|power|curr|freq)(\d+)_(input|average)$`)

type hwSensor struct {
	model.Sensor
	key string
}

// readHwmon reads every sensor in one hwmon directory.
func readHwmon(dir, chip string) []model.Sensor {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []hwSensor
	// "_input" sorts before "_average" isn't guaranteed; process input first.
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Slice(names, func(i, j int) bool {
		ai, aj := strings.HasSuffix(names[i], "_input"), strings.HasSuffix(names[j], "_input")
		if ai != aj {
			return ai
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		m := hwmonFile.FindStringSubmatch(n)
		if m == nil {
			continue
		}
		key := m[1] + m[2]
		if seen[key] {
			continue
		}
		raw, ok := readNum(filepath.Join(dir, n))
		if !ok {
			continue
		}
		seen[key] = true
		label := readStr(filepath.Join(dir, key+"_label"))
		var s model.Sensor
		switch m[1] {
		case "temp":
			s = model.Sensor{Type: "temp", Value: raw / 1000, Unit: "°C"}
			if label == "" {
				label = "Temp " + m[2]
			}
			if s.Value <= -40 || s.Value >= 200 {
				continue
			}
		case "fan":
			s = model.Sensor{Type: "fan", Value: raw, Unit: "RPM"}
			if label == "" {
				label = "Fan " + m[2]
			}
		case "in":
			s = model.Sensor{Type: "voltage", Value: raw / 1000, Unit: "V"}
			if label == "" {
				label = "in" + m[2]
			}
		case "power":
			s = model.Sensor{Type: "power", Value: raw / 1e6, Unit: "W"}
			if label == "" {
				label = "Power " + m[2]
			}
		case "curr":
			s = model.Sensor{Type: "current", Value: raw / 1000, Unit: "A"}
			if label == "" {
				label = "Current " + m[2]
			}
		case "freq":
			s = model.Sensor{Type: "clock", Value: raw / 1e6, Unit: "MHz"}
			if label == "" {
				label = "Clock " + m[2]
			}
		}
		s.Chip, s.Label = chip, label
		s.Value = round2(s.Value)
		out = append(out, hwSensor{Sensor: s, key: key})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return natLess(out[i].key, out[j].key)
	})
	res := make([]model.Sensor, len(out))
	for i := range out {
		res[i] = out[i].Sensor
	}
	return res
}

var cpuChips = map[string]int{"coretemp": 1, "k10temp": 1, "zenpower": 1, "cpu_thermal": 2, "cpu-thermal": 2, "soc_thermal": 3, "acpitz": 4, "thinkpad": 5}

var (
	raplPrevE uint64
	raplPrevT time.Time
	raplMax   uint64
)

func collectPlatform(s *model.Stats) []model.GPU {
	var gpus []model.GPU
	chipCount := map[string]int{}
	bestCPURank := 99
	dirs, _ := filepath.Glob("/sys/class/hwmon/hwmon*")
	sort.Slice(dirs, func(i, j int) bool { return natLess(dirs[i], dirs[j]) })
	for _, d := range dirs {
		name := readStr(filepath.Join(d, "name"))
		if name == "" {
			continue
		}
		dev, _ := filepath.EvalSymlinks(filepath.Join(d, "device"))
		chip := name
		diskName := ""
		switch name {
		case "nvme":
			diskName = filepath.Base(dev) // nvme0
			chip = "NVMe " + diskName
		case "drivetemp":
			if b, _ := filepath.Glob(filepath.Join(d, "device", "block", "*")); len(b) > 0 {
				diskName = filepath.Base(b[0])
			}
			chip = "Drive " + diskName
		case "amdgpu":
			continue // handled with the GPU below
		}
		chipCount[chip]++
		if chipCount[chip] > 1 {
			chip = fmt.Sprintf("%s #%d", chip, chipCount[chip])
		}
		sens := readHwmon(d, chip)
		s.Sensors = append(s.Sensors, sens...)

		if diskName != "" {
			for _, x := range sens {
				if x.Type == "temp" {
					s.DiskTemps = append(s.DiskTemps, model.DiskTemp{Name: diskName, TempC: x.Value})
					break
				}
			}
		}
		if rank, ok := cpuChips[name]; ok && rank < bestCPURank {
			if t := pickCPUTemp(name, sens); t != nil {
				s.CPU.TempC = t
				bestCPURank = rank
			}
		}
	}

	// Per-core clocks
	freqs, _ := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/cpufreq/scaling_cur_freq")
	sort.Slice(freqs, func(i, j int) bool { return natLess(freqs[i], freqs[j]) })
	if len(freqs) > 0 {
		var sum float64
		for _, f := range freqs {
			if v, ok := readNum(f); ok {
				mhz := round1(v / 1000)
				s.CPU.PerCoreFreq = append(s.CPU.PerCoreFreq, mhz)
				sum += mhz
			}
		}
		if n := len(s.CPU.PerCoreFreq); n > 0 {
			s.CPU.FreqMHz = round1(sum / float64(n))
			for i, f := range s.CPU.PerCoreFreq {
				s.Sensors = append(s.Sensors, model.Sensor{Chip: "CPU", Label: fmt.Sprintf("Core #%d", i), Type: "clock", Value: f, Unit: "MHz"})
			}
		}
	}

	// CPU package power via RAPL (Intel, and AMD Zen on newer kernels)
	if e, ok := readNum("/sys/class/powercap/intel-rapl:0/energy_uj"); ok {
		now := time.Now()
		if raplMax == 0 {
			if m, ok := readNum("/sys/class/powercap/intel-rapl:0/max_energy_range_uj"); ok {
				raplMax = uint64(m)
			}
		}
		ue := uint64(e)
		if !raplPrevT.IsZero() {
			dt := now.Sub(raplPrevT).Seconds()
			de := ue - raplPrevE
			if ue < raplPrevE && raplMax > 0 {
				de = raplMax - raplPrevE + ue
			}
			if dt > 0 && (ue >= raplPrevE || raplMax > 0) {
				w := round1(float64(de) / 1e6 / dt)
				if w >= 0 && w < 2000 {
					s.CPU.PowerW = &w
					s.Sensors = append(s.Sensors, model.Sensor{Chip: "CPU", Label: "Package Power", Type: "power", Value: w, Unit: "W"})
				}
			}
		}
		raplPrevE, raplPrevT = ue, now
	}

	// AMD GPUs (amdgpu driver)
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/gpu_busy_percent")
	sort.Strings(cards)
	for i, busy := range cards {
		dev := filepath.Dir(busy)
		g := model.GPU{Index: i, Vendor: "amd", Name: "AMD GPU"}
		if v, ok := readNum(busy); ok {
			g.Usage = &v
		}
		if v, ok := readNum(filepath.Join(dev, "mem_info_vram_used")); ok {
			u := uint64(v)
			g.MemUsed = &u
		}
		if v, ok := readNum(filepath.Join(dev, "mem_info_vram_total")); ok {
			u := uint64(v)
			g.MemTotal = &u
		}
		if pn := readStr(filepath.Join(dev, "product_name")); pn != "" {
			g.Name = pn
		}
		chip := fmt.Sprintf("%s (%s)", g.Name, filepath.Base(filepath.Dir(dev)))
		if hw, _ := filepath.Glob(filepath.Join(dev, "hwmon", "hwmon*")); len(hw) > 0 {
			sens := readHwmon(hw[0], chip)
			s.Sensors = append(s.Sensors, sens...)
			for _, x := range sens {
				v := x.Value
				l := strings.ToLower(x.Label)
				switch {
				case x.Type == "temp" && l == "edge":
					g.TempC = &v
				case x.Type == "temp" && l == "junction":
					g.HotspotC = &v
				case x.Type == "temp" && g.TempC == nil:
					g.TempC = &v
				case x.Type == "power" && g.PowerW == nil:
					g.PowerW = &v
				case x.Type == "clock" && l == "sclk":
					g.CoreClockMHz = &v
				case x.Type == "clock" && l == "mclk":
					g.MemClockMHz = &v
				}
			}
			if cap, ok := readNum(filepath.Join(hw[0], "power1_cap")); ok && cap > 0 {
				w := round1(cap / 1e6)
				g.PowerLimitW = &w
			}
			if pwm, ok := readNum(filepath.Join(hw[0], "pwm1")); ok {
				p := round1(pwm / 255 * 100)
				g.FanPercent = &p
			}
		}
		if g.Usage != nil {
			u := *g.Usage
			s.Sensors = append(s.Sensors, model.Sensor{Chip: chip, Label: "GPU Core", Type: "load", Value: u, Unit: "%"})
		}
		gpus = append(gpus, g)
	}
	return gpus
}

func pickCPUTemp(chip string, sens []model.Sensor) *float64 {
	pref := []string{"package id 0", "tdie", "tctl", "cpu", "temp 1", "temp1"}
	for _, p := range pref {
		for _, x := range sens {
			if x.Type == "temp" && strings.ToLower(x.Label) == p {
				v := x.Value
				return &v
			}
		}
	}
	var max *float64
	for _, x := range sens {
		if x.Type == "temp" && (max == nil || x.Value > *max) {
			v := x.Value
			max = &v
		}
	}
	return max
}
