package main

import (
	"encoding/json"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"mordor/internal/model"
)

var smartctlPath = func() string {
	if p, err := exec.LookPath("smartctl"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/sbin/smartctl", "/usr/bin/smartctl", "/usr/local/sbin/smartctl", "/opt/homebrew/bin/smartctl", `C:\Program Files\smartmontools\bin\smartctl.exe`} {
		if _, err := exec.LookPath(p); err == nil {
			return p
		}
	}
	return ""
}()

// last good reading per drive, so drives in standby keep showing their data
var (
	smartMu   sync.Mutex
	smartLast = map[string]model.Drive{}
)

type smartDev struct{ name, typ string }

func smartDevices() []smartDev {
	out, _ := runCmd(10*time.Second, smartctlPath, "--scan", "-j")
	var scan struct {
		Devices []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"devices"`
	}
	json.Unmarshal(out, &scan)
	var devs []smartDev
	seen := map[string]bool{}
	for _, d := range scan.Devices {
		devs = append(devs, smartDev{d.Name, d.Type})
		seen[d.Name] = true
	}
	// Synology DSM 7 names SATA disks /dev/sataN, which smartctl --scan misses.
	if runtime.GOOS == "linux" {
		ms, _ := filepath.Glob("/dev/sata[0-9]*")
		for _, m := range ms {
			b := path.Base(m)
			if strings.ContainsAny(b[4:], "p") || seen[m] { // skip partitions like sata1p1
				continue
			}
			devs = append(devs, smartDev{m, "sat"})
		}
	}
	return devs
}

type smartJSON struct {
	Smartctl struct {
		Messages []struct {
			String string `json:"string"`
		} `json:"messages"`
	} `json:"smartctl"`
	ModelName    string `json:"model_name"`
	ModelFamily  string `json:"model_family"`
	SerialNumber string `json:"serial_number"`
	SCSIModel    string `json:"scsi_model_name"`
	SCSIVendor   string `json:"scsi_vendor"`
	SCSIProduct  string `json:"scsi_product"`
	Firmware     string `json:"firmware_version"`
	RotationRate *int   `json:"rotation_rate"`
	UserCapacity struct {
		Bytes uint64 `json:"bytes"`
	} `json:"user_capacity"`
	NVMeTotalCapacity uint64 `json:"nvme_total_capacity"`
	Device            struct {
		Protocol string `json:"protocol"`
	} `json:"device"`
	SmartStatus *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature struct {
		Current *float64 `json:"current"`
	} `json:"temperature"`
	PowerOnTime struct {
		Hours *uint64 `json:"hours"`
	} `json:"power_on_time"`
	PowerCycleCount *uint64 `json:"power_cycle_count"`
	ATA             struct {
		Table []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
			Raw  struct {
				Value uint64 `json:"value"`
			} `json:"raw"`
			Value int `json:"value"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		PercentageUsed   *float64 `json:"percentage_used"`
		DataUnitsWritten *uint64  `json:"data_units_written"`
		DataUnitsRead    *uint64  `json:"data_units_read"`
		MediaErrors      *uint64  `json:"media_errors"`
		UnsafeShutdowns  *uint64  `json:"unsafe_shutdowns"`
	} `json:"nvme_smart_health_information_log"`
}

func u64(v uint64) *uint64 { return &v }

// smartMode remembers which -d type worked for each device, so we don't
// probe twice every cycle.
var smartMode = map[string]string{}

func inStandby(r *smartJSON) bool {
	for _, m := range r.Smartctl.Messages {
		if strings.Contains(strings.ToUpper(m.String), "STANDBY") {
			return true
		}
	}
	return false
}

func querySmart(dev, typ string) (smartJSON, bool) {
	args := []string{"-a", "-j", "-n", "standby"}
	if typ != "" {
		args = append(args, "-d", typ)
	}
	args = append(args, dev)
	out, _ := runCmd(15*time.Second, smartctlPath, args...) // non-zero exit is normal for smartctl
	var r smartJSON
	return r, json.Unmarshal(out, &r) == nil
}

// querySmartBest reads a device's SMART data. SATA disks behind a SCSI layer
// (Synology, many HBAs and USB bridges) are reported by `smartctl --scan` as
// "scsi", which only returns basic SCSI info. ATA pass-through ("sat")
// exposes the full attribute table, so try that first.
func querySmartBest(d smartDev) (smartJSON, bool) {
	smartMu.Lock()
	mode, known := smartMode[d.name]
	smartMu.Unlock()
	if known {
		return querySmart(d.name, mode)
	}
	if runtime.GOOS == "linux" && (d.typ == "scsi" || d.typ == "") {
		r, ok := querySmart(d.name, "sat")
		if ok && (len(r.ATA.Table) > 0 || r.ModelName != "") {
			smartMu.Lock()
			smartMode[d.name] = "sat"
			smartMu.Unlock()
			return r, true
		}
		if ok && inStandby(&r) {
			return r, true // asleep: don't wake it with another probe; decide next cycle
		}
	}
	r, ok := querySmart(d.name, d.typ)
	if ok && (r.ModelName != "" || r.SerialNumber != "") { // remember only a real answer, not standby
		smartMu.Lock()
		smartMode[d.name] = d.typ
		smartMu.Unlock()
	}
	return r, ok
}

// collectSmart reads drive health via smartctl if installed.
// Drives in standby are not woken up (-n standby); their last data is kept.
func collectSmart() []model.Drive {
	if smartctlPath == "" {
		return nil
	}
	var drives []model.Drive
	for _, d := range smartDevices() {
		name := path.Base(d.name)
		r, ok := querySmartBest(d)
		if !ok {
			continue
		}
		if r.ModelName == "" && r.SerialNumber == "" {
			if inStandby(&r) {
				smartMu.Lock()
				prev, ok := smartLast[name]
				smartMu.Unlock()
				if !ok {
					prev = model.Drive{Name: name}
				}
				prev.Standby = true
				prev.TempC = nil
				drives = append(drives, prev)
			}
			continue
		}
		drives = append(drives, parseSmart(name, &r))
	}
	smartMu.Lock()
	for _, d := range drives {
		if !d.Standby {
			smartLast[d.Name] = d
		}
	}
	smartMu.Unlock()
	return drives
}

func parseSmart(name string, r *smartJSON) model.Drive {
	d := model.Drive{Name: name, Model: r.ModelName, Serial: r.SerialNumber, Firmware: r.Firmware,
		Capacity: r.UserCapacity.Bytes, UpdatedAt: time.Now().UnixMilli()}
	if d.Model == "" {
		d.Model = r.ModelFamily
	}
	if d.Model == "" {
		d.Model = strings.TrimSpace(r.SCSIModel)
	}
	if d.Model == "" {
		d.Model = strings.TrimSpace(r.SCSIVendor + " " + r.SCSIProduct)
	}
	if d.Capacity == 0 {
		d.Capacity = r.NVMeTotalCapacity
	}
	switch {
	case strings.EqualFold(r.Device.Protocol, "NVMe"):
		d.Kind = "NVMe"
	case r.RotationRate != nil && *r.RotationRate > 0:
		d.Kind, d.RPM = "HDD", *r.RotationRate
	case r.RotationRate != nil:
		d.Kind = "SSD"
	}
	if r.SmartStatus != nil {
		d.Health = "PASSED"
		if !r.SmartStatus.Passed {
			d.Health = "FAILED"
		}
	}
	if t := r.Temperature.Current; t != nil && *t > 0 {
		v := *t
		d.TempC = &v
	}
	d.PowerOnHours = r.PowerOnTime.Hours
	d.PowerCycles = r.PowerCycleCount
	for _, a := range r.ATA.Table {
		raw := a.Raw.Value
		switch a.ID {
		case 5:
			d.Reallocated = u64(raw)
		case 197:
			d.Pending = u64(raw)
		case 198:
			d.Uncorrectable = u64(raw)
		case 192:
			d.UnsafeShutdowns = u64(raw)
		case 241: // Total_LBAs_Written
			if strings.Contains(strings.ToLower(a.Name), "lba") {
				d.DataWritten = u64(raw * 512)
			}
		case 242:
			if strings.Contains(strings.ToLower(a.Name), "lba") {
				d.DataRead = u64(raw * 512)
			}
		case 231, 233, 177, 202: // SSD life/wear indicators (normalised value counts down from 100)
			if d.Kind == "SSD" && d.PercentUsed == nil && a.Value > 0 && a.Value <= 100 {
				used := float64(100 - a.Value)
				d.PercentUsed = &used
			}
		}
	}
	if n := r.NVMe; n != nil {
		d.PercentUsed = n.PercentageUsed
		d.MediaErrors = n.MediaErrors
		d.UnsafeShutdowns = n.UnsafeShutdowns
		if n.DataUnitsWritten != nil {
			d.DataWritten = u64(*n.DataUnitsWritten * 512000)
		}
		if n.DataUnitsRead != nil {
			d.DataRead = u64(*n.DataUnitsRead * 512000)
		}
	}
	return d
}
