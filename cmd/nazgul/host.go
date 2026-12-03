package main

import (
	"os"
	"strings"

	"mordor/internal/model"
)

// hostRoot is where the host's / is mounted when Nazgul runs in a container
// (e.g. on a Synology NAS): docker run -v /:/host:ro -e NAZGUL_HOST_ROOT=/host
var hostRoot = strings.TrimRight(os.Getenv("NAZGUL_HOST_ROOT"), "/")

func readKV(p string) map[string]string {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(l, "=")
		if ok {
			m[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return m
}

// hostExtras fills in NAS / appliance details gopsutil doesn't know about.
func hostExtras(h *model.Host) {
	if v := readKV(hostRoot + "/etc.defaults/VERSION"); v != nil && v["productversion"] != "" {
		h.Platform = "Synology DSM"
		h.PlatformVersion = v["productversion"]
		if b := v["buildnumber"]; b != "" {
			h.PlatformVersion += "-" + b
		}
		if b, err := os.ReadFile("/proc/sys/kernel/syno_hw_version"); err == nil {
			h.Model = "Synology " + strings.TrimSpace(string(b))
		}
	}
	if hostRoot != "" {
		if b, err := os.ReadFile(hostRoot + "/etc/hostname"); err == nil && strings.TrimSpace(string(b)) != "" {
			h.Hostname = strings.TrimSpace(string(b))
		}
	}
}
