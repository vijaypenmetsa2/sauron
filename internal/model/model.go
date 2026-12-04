// Package model holds the JSON shapes shared by Nazgul (agent) and Sauron (server).
package model

// Version is shared by Sauron and Nazgul; Sauron flags agents running an older one.
const Version = "1.3.0"

// Stats is one full snapshot reported by a Nazgul agent.
type Stats struct {
	Version     string     `json:"version"`
	CollectedAt int64      `json:"collectedAt"` // unix ms
	Host        Host       `json:"host"`
	CPU         CPU        `json:"cpu"`
	Memory      Memory     `json:"memory"`
	GPUs        []GPU      `json:"gpus"`
	Disks       []Disk     `json:"disks"`
	DiskIO      []DiskIO   `json:"diskIO"`
	DiskTemps   []DiskTemp `json:"diskTemps"`
	Drives      []Drive    `json:"drives,omitempty"`
	Net         []NetIf    `json:"net"`
	NetTotal    NetRate    `json:"netTotal"`
	Sensors     []Sensor   `json:"sensors"`
	Docker      *Docker    `json:"docker,omitempty"`
	Proxmox     *Proxmox   `json:"proxmox,omitempty"`
	Notes       []string   `json:"notes,omitempty"`
}

type Host struct {
	Hostname        string `json:"hostname"`
	OS              string `json:"os"`
	Platform        string `json:"platform"`
	PlatformVersion string `json:"platformVersion"`
	Kernel          string `json:"kernel"`
	Arch            string `json:"arch"`
	Uptime          uint64 `json:"uptime"`
	BootTime        uint64 `json:"bootTime"`
	Procs           uint64 `json:"procs"`
	Model           string `json:"model,omitempty"`     // e.g. Synology DS920+
	Container       bool   `json:"container,omitempty"` // agent runs inside Docker
	VM              bool   `json:"vm,omitempty"`        // machine is a virtual machine (guest)
}

type CPU struct {
	Model       string    `json:"model"`
	Cores       int       `json:"cores"`
	Threads     int       `json:"threads"`
	Usage       float64   `json:"usage"`
	PerCore     []float64 `json:"perCore"`
	FreqMHz     float64   `json:"freqMHz"`
	PerCoreFreq []float64 `json:"perCoreFreq,omitempty"`
	TempC       *float64  `json:"tempC,omitempty"`
	PowerW      *float64  `json:"powerW,omitempty"`
	Load        []float64 `json:"load,omitempty"`
}

type Memory struct {
	Total       uint64  `json:"total"`
	Used        uint64  `json:"used"`
	Available   uint64  `json:"available"`
	UsedPercent float64 `json:"usedPercent"`
	SwapTotal   uint64  `json:"swapTotal"`
	SwapUsed    uint64  `json:"swapUsed"`
}

type GPU struct {
	Index        int      `json:"index"`
	Name         string   `json:"name"`
	Vendor       string   `json:"vendor"`
	Usage        *float64 `json:"usage,omitempty"`
	MemUsed      *uint64  `json:"memUsed,omitempty"`
	MemTotal     *uint64  `json:"memTotal,omitempty"`
	TempC        *float64 `json:"tempC,omitempty"`
	HotspotC     *float64 `json:"hotspotC,omitempty"`
	PowerW       *float64 `json:"powerW,omitempty"`
	PowerLimitW  *float64 `json:"powerLimitW,omitempty"`
	CoreClockMHz *float64 `json:"coreClockMHz,omitempty"`
	MemClockMHz  *float64 `json:"memClockMHz,omitempty"`
	FanPercent   *float64 `json:"fanPercent,omitempty"`
}

type Disk struct {
	Device      string  `json:"device"`
	Mount       string  `json:"mount"`
	FSType      string  `json:"fstype"`
	Total       uint64  `json:"total"`
	Used        uint64  `json:"used"`
	UsedPercent float64 `json:"usedPercent"`
}

type DiskIO struct {
	Name     string   `json:"name"`
	ReadBps  float64  `json:"readBps"`
	WriteBps float64  `json:"writeBps"`
	TempC    *float64 `json:"tempC,omitempty"`
}

type DiskTemp struct {
	Name  string  `json:"name"`
	TempC float64 `json:"tempC"`
}

type NetIf struct {
	Name    string   `json:"name"`
	RxBps   float64  `json:"rxBps"`
	TxBps   float64  `json:"txBps"`
	RxTotal uint64   `json:"rxTotal"`
	TxTotal uint64   `json:"txTotal"`
	Addrs   []string `json:"addrs,omitempty"`
	Virtual bool     `json:"virtual"`
}

type NetRate struct {
	RxBps float64 `json:"rxBps"`
	TxBps float64 `json:"txBps"`
}

// Sensor is one HWMonitor-style reading.
// Type is one of: temp, fan, voltage, power, current, clock, load, data, other.
type Sensor struct {
	Chip  string  `json:"chip"`
	Label string  `json:"label"`
	Type  string  `json:"type"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

type Docker struct {
	Containers []Container `json:"containers"`
	Error      string      `json:"error,omitempty"`
}

type Container struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Image       string  `json:"image"`
	State       string  `json:"state"`
	Status      string  `json:"status"`
	CPU         float64 `json:"cpu"`
	MemUsed     uint64  `json:"memUsed"`
	MemLimit    uint64  `json:"memLimit"`
	NetRxBps    float64 `json:"netRxBps"`
	NetTxBps    float64 `json:"netTxBps"`
	BlkReadBps  float64 `json:"blkReadBps"`
	BlkWriteBps float64 `json:"blkWriteBps"`
}

type Proxmox struct {
	Node   string  `json:"node"`
	Guests []Guest `json:"guests"`
	Error  string  `json:"error,omitempty"`
}

type Guest struct {
	VMID         int     `json:"vmid"`
	Name         string  `json:"name"`
	Type         string  `json:"type"` // qemu | lxc
	Node         string  `json:"node"`
	Status       string  `json:"status"`
	CPU          float64 `json:"cpu"` // percent of its allotted cores
	MaxCPU       float64 `json:"maxcpu"`
	Mem          uint64  `json:"mem"`
	MaxMem       uint64  `json:"maxmem"`
	Disk         uint64  `json:"disk"`
	MaxDisk      uint64  `json:"maxdisk"`
	NetInBps     float64 `json:"netInBps"`
	NetOutBps    float64 `json:"netOutBps"`
	DiskReadBps  float64 `json:"diskReadBps"`
	DiskWriteBps float64 `json:"diskWriteBps"`
	Uptime       uint64  `json:"uptime"`
}

// Drive is SMART health info for one physical disk.
type Drive struct {
	Name            string   `json:"name"`
	Model           string   `json:"model,omitempty"`
	Serial          string   `json:"serial,omitempty"`
	Firmware        string   `json:"firmware,omitempty"`
	Kind            string   `json:"kind,omitempty"` // HDD | SSD | NVMe
	RPM             int      `json:"rpm,omitempty"`
	Capacity        uint64   `json:"capacity,omitempty"`
	Health          string   `json:"health,omitempty"` // PASSED | FAILED
	Standby         bool     `json:"standby,omitempty"`
	TempC           *float64 `json:"tempC,omitempty"`
	PowerOnHours    *uint64  `json:"powerOnHours,omitempty"`
	PowerCycles     *uint64  `json:"powerCycles,omitempty"`
	Reallocated     *uint64  `json:"reallocated,omitempty"`
	Pending         *uint64  `json:"pending,omitempty"`
	Uncorrectable   *uint64  `json:"uncorrectable,omitempty"`
	MediaErrors     *uint64  `json:"mediaErrors,omitempty"`
	UnsafeShutdowns *uint64  `json:"unsafeShutdowns,omitempty"`
	PercentUsed     *float64 `json:"percentUsed,omitempty"` // SSD wear
	DataWritten     *uint64  `json:"dataWritten,omitempty"` // bytes
	DataRead        *uint64  `json:"dataRead,omitempty"`    // bytes
	UpdatedAt       int64    `json:"updatedAt"`
}
