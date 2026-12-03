package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"mordor/internal/model"
)

var nvidiaSmiPath = func() string {
	if p, err := exec.LookPath("nvidia-smi"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		for _, p := range []string{`C:\Windows\System32\nvidia-smi.exe`, `C:\Program Files\NVIDIA Corporation\NVSMI\nvidia-smi.exe`} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}()

const nvFields = "index,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw,power.limit,clocks.gr,clocks.mem,fan.speed"

// runCmd runs a command with a timeout and returns stdout.
func runCmd(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	return cmd.Output()
}

func collectNvidia() []model.GPU {
	if nvidiaSmiPath == "" {
		return nil
	}
	out, err := runCmd(8*time.Second, nvidiaSmiPath, "--query-gpu="+nvFields, "--format=csv,noheader,nounits")
	if err != nil {
		return nil
	}
	var gpus []model.GPU
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 11 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		idx, _ := strconv.Atoi(f[0])
		g := model.GPU{Index: idx, Name: f[1], Vendor: "nvidia"}
		g.Usage = pf(f[2])
		if v := pf(f[3]); v != nil {
			u := uint64(*v) * 1024 * 1024
			g.MemUsed = &u
		}
		if v := pf(f[4]); v != nil {
			u := uint64(*v) * 1024 * 1024
			g.MemTotal = &u
		}
		g.TempC = pf(f[5])
		g.PowerW = pf(f[6])
		g.PowerLimitW = pf(f[7])
		g.CoreClockMHz = pf(f[8])
		g.MemClockMHz = pf(f[9])
		g.FanPercent = pf(f[10])
		gpus = append(gpus, g)
	}
	return gpus
}

// pf parses a float, returning nil for "[N/A]" and friends.
func pf(s string) *float64 {
	s = strings.TrimSpace(s)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}
