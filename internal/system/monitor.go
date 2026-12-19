package system

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type BatteryInfo struct {
	Available   bool    `json:"available"`
	Health      string  `json:"health"`
	Percentage  int     `json:"percentage"`
	Plugged     string  `json:"plugged"`
	Status      string  `json:"status"`
	Temperature float64 `json:"temperature"`
	Current     int64   `json:"current"`
	Source      string  `json:"source"`
}

type DeviceStats struct {
	DeviceModel       string
	AndroidVersion    string
	Uptime            time.Duration
	CPUCores          int
	LoadAvg           string
	RAMTotalBytes     uint64
	RAMAvailableBytes uint64
	RAMUsedBytes      uint64
	DiskTotalBytes    uint64
	DiskFreeBytes     uint64
	DiskUsedBytes     uint64
	Battery           BatteryInfo
}

func GetBatteryInfo(ctx context.Context) BatteryInfo {
	if b, ok := readTermuxBattery(ctx); ok {
		return b
	}
	if b, ok := readSysfsBattery(); ok {
		return b
	}
	return BatteryInfo{Available: false}
}

func readTermuxBattery(ctx context.Context) (BatteryInfo, bool) {
	if _, err := exec.LookPath("termux-battery-status"); err != nil {
		return BatteryInfo{}, false
	}

	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	out, err := exec.CommandContext(cctx, "termux-battery-status").Output()
	if err != nil {
		return BatteryInfo{}, false
	}

	var b BatteryInfo
	if err := json.Unmarshal(out, &b); err != nil {
		return BatteryInfo{}, false
	}

	b.Available = true
	b.Source = "termux-api"
	return b, true
}

func readSysfsBattery() (BatteryInfo, bool) {
	base := "/sys/class/power_supply/battery"
	capRaw, err := os.ReadFile(filepath.Join(base, "capacity"))
	if err != nil {
		return BatteryInfo{}, false
	}
	pct, err := strconv.Atoi(strings.TrimSpace(string(capRaw)))
	if err != nil {
		return BatteryInfo{}, false
	}

	b := BatteryInfo{
		Available:  true,
		Percentage: pct,
		Status:     "UNKNOWN",
		Plugged:    "UNPLUGGED",
		Health:     "UNKNOWN",
		Source:     "sysfs",
	}

	if stRaw, err := os.ReadFile(filepath.Join(base, "status")); err == nil {
		b.Status = strings.ToUpper(strings.TrimSpace(string(stRaw)))
	}
	if b.Status == "CHARGING" || b.Status == "FULL" {
		b.Plugged = "PLUGGED_AC"
	}
	if hRaw, err := os.ReadFile(filepath.Join(base, "health")); err == nil {
		b.Health = strings.ToUpper(strings.TrimSpace(string(hRaw)))
	}
	if tRaw, err := os.ReadFile(filepath.Join(base, "temp")); err == nil {
		if tMilli, err := strconv.ParseFloat(strings.TrimSpace(string(tRaw)), 64); err == nil {
			b.Temperature = tMilli / 10.0
		}
	}

	return b, true
}

func GetDeviceStats(ctx context.Context, diskPath string) DeviceStats {
	stats := DeviceStats{
		CPUCores: runtime.NumCPU(),
		Battery:  GetBatteryInfo(ctx),
	}

	stats.DeviceModel = readAndroidProp(ctx, "ro.product.model")
	stats.AndroidVersion = readAndroidProp(ctx, "ro.build.version.release")
	stats.Uptime = readProcUptime()
	stats.LoadAvg = readProcLoadAvg()
	stats.RAMTotalBytes, stats.RAMAvailableBytes, stats.RAMUsedBytes = readProcMemInfo()
	stats.DiskTotalBytes, stats.DiskFreeBytes, stats.DiskUsedBytes = readDiskUsage(diskPath)

	return stats
}

func readAndroidProp(ctx context.Context, prop string) string {
	if _, err := exec.LookPath("getprop"); err != nil {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	out, err := exec.CommandContext(cctx, "getprop", prop).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readProcUptime() time.Duration {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return time.Duration(secs) * time.Second
}

func readProcLoadAvg() string {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return "N/D"
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return "N/D"
	}
	return fmt.Sprintf("%s / %s / %s", fields[0], fields[1], fields[2])
}

func readProcMemInfo() (total, available, used uint64) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, 0
	}

	var memFree, buffers, cached uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		valKB, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		valBytes := valKB * 1024

		switch fields[0] {
		case "MemTotal:":
			total = valBytes
		case "MemAvailable:":
			available = valBytes
		case "MemFree:":
			memFree = valBytes
		case "Buffers:":
			buffers = valBytes
		case "Cached:":
			cached = valBytes
		}
	}

	if available == 0 && memFree > 0 {
		available = memFree + buffers + cached
	}
	if total >= available {
		used = total - available
	}
	return total, available, used
}

func readDiskUsage(path string) (total, free, used uint64) {
	if path == "" {
		path = "."
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, 0
	}
	bsize := uint64(stat.Bsize)
	total = stat.Blocks * bsize
	free = stat.Bavail * bsize
	rawFree := stat.Bfree * bsize
	if total >= rawFree {
		used = total - rawFree
	}
	return total, free, used
}

func (b BatteryInfo) IsChargingOrPlugged() bool {
	if strings.EqualFold(b.Status, "CHARGING") || strings.EqualFold(b.Status, "FULL") {
		return true
	}
	return b.Plugged != "" && !strings.EqualFold(b.Plugged, "UNPLUGGED")
}

func FormatBatteryStatusES(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "CHARGING":
		return "Cargando"
	case "DISCHARGING":
		return "Descargando"
	case "FULL":
		return "Completa"
	case "NOT_CHARGING":
		return "No cargando"
	default:
		return "Desconocido"
	}
}

func FormatPluggedES(plugged string) string {
	switch strings.ToUpper(strings.TrimSpace(plugged)) {
	case "UNPLUGGED":
		return "Desconectado"
	case "PLUGGED_AC":
		return "Cargador de pared (AC)"
	case "PLUGGED_USB":
		return "Cable USB"
	case "PLUGGED_WIRELESS":
		return "Cargador inalámbrico"
	default:
		return "Desconocido"
	}
}

func FormatHealthES(health string) string {
	switch strings.ToUpper(strings.TrimSpace(health)) {
	case "GOOD":
		return "Buena"
	case "OVERHEAT":
		return "Sobrecalentada"
	case "DEAD":
		return "Dañada"
	case "OVER_VOLTAGE":
		return "Sobrevoltaje"
	case "COLD":
		return "Fría"
	default:
		return "Desconocida"
	}
}
