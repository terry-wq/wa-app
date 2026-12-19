package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Embebe la base IANA dentro del binario (crítico en Android/Termux sin CGo)

	"github.com/joho/godotenv"
)

type Config struct {
	TelegramBotToken         string
	AdminChatID              int64
	StatusGroupID            int64
	ProfileGroupID           int64
	MessagesGroupID          int64
	ProjectDir               string
	DataDir                  string
	MediaDir                 string
	StatusDir                string
	ProfileDir               string
	SessionDBPath            string
	HistoryDBPath            string
	PM2WorkerName            string
	Timezone                 string
	BatteryLowThreshold      int
	BatteryCriticalThreshold int
	BatteryCheckIntervalMin  int
	ProfileSyncIntervalHours int
}

func Load() (*Config, error) {
	// Carga .env si existe; si las variables ya vienen del entorno (PM2), no falla.
	_ = godotenv.Load()

	tzName := strings.TrimSpace(os.Getenv("TIMEZONE"))
	if tzName == "" {
		tzName = strings.TrimSpace(os.Getenv("TZ"))
	}
	if tzName == "" {
		tzName = "America/Mexico_City"
	}

	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.FixedZone("America/Mexico_City", -6*3600)
		tzName = "America/Mexico_City"
	}
	time.Local = loc

	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if token == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN es obligatorio")
	}

	adminStr := strings.TrimSpace(os.Getenv("ADMIN_CHAT_ID"))
	if adminStr == "" {
		return nil, fmt.Errorf("ADMIN_CHAT_ID es obligatorio")
	}
	adminID, err := strconv.ParseInt(adminStr, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("ADMIN_CHAT_ID inválido (%q): %w", adminStr, err)
	}

	var statusGroupID int64
	if statusStr := strings.TrimSpace(os.Getenv("STATUS_GROUP_ID")); statusStr != "" {
		statusGroupID, err = strconv.ParseInt(statusStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("STATUS_GROUP_ID inválido (%q): %w", statusStr, err)
		}
	}

	var profileGroupID int64
	if profileStr := strings.TrimSpace(os.Getenv("PROFILE_GROUP_ID")); profileStr != "" {
		profileGroupID, err = strconv.ParseInt(profileStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("PROFILE_GROUP_ID inválido (%q): %w", profileStr, err)
		}
	}

	var messagesGroupID int64
	if messagesStr := strings.TrimSpace(os.Getenv("MESSAGES_GROUP_ID")); messagesStr != "" {
		messagesGroupID, err = strconv.ParseInt(messagesStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("MESSAGES_GROUP_ID inválido (%q): %w", messagesStr, err)
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("no se pudo obtener el directorio actual: %w", err)
	}

	dataDir := strings.TrimSpace(os.Getenv("DATA_DIR"))
	if dataDir == "" {
		dataDir = filepath.Join(cwd, "data")
	} else if !filepath.IsAbs(dataDir) {
		dataDir = filepath.Join(cwd, dataDir)
	}

	mediaDir := filepath.Join(dataDir, "media")
	statusDir := filepath.Join(mediaDir, "estados")
	profileDir := filepath.Join(mediaDir, "perfiles")
	if err := os.MkdirAll(statusDir, 0o750); err != nil {
		return nil, fmt.Errorf("no se pudo crear el directorio %s: %w", statusDir, err)
	}
	if err := os.MkdirAll(profileDir, 0o750); err != nil {
		return nil, fmt.Errorf("no se pudo crear el directorio %s: %w", profileDir, err)
	}

	workerName := strings.TrimSpace(os.Getenv("PM2_WORKER_NAME"))
	if workerName == "" {
		workerName = "wa-worker"
	}

	lowBat := parseIntEnv("BATTERY_LOW_THRESHOLD", 20)
	critBat := parseIntEnv("BATTERY_CRITICAL_THRESHOLD", 10)
	if critBat >= lowBat {
		critBat = lowBat / 2
	}
	checkMin := parseIntEnv("BATTERY_CHECK_INTERVAL_MIN", 5)
	if checkMin < 1 {
		checkMin = 5
	}
	profileSyncHours := parseIntEnv("PROFILE_SYNC_INTERVAL_HOURS", 6)
	if profileSyncHours < 1 {
		profileSyncHours = 6
	}

	return &Config{
		TelegramBotToken:         token,
		AdminChatID:              adminID,
		StatusGroupID:            statusGroupID,
		ProfileGroupID:           profileGroupID,
		MessagesGroupID:          messagesGroupID,
		ProjectDir:               cwd,
		DataDir:                  dataDir,
		MediaDir:                 mediaDir,
		StatusDir:                statusDir,
		ProfileDir:               profileDir,
		SessionDBPath:            filepath.Join(dataDir, "session.db"),
		HistoryDBPath:            filepath.Join(dataDir, "historial.db"),
		PM2WorkerName:            workerName,
		Timezone:                 tzName,
		BatteryLowThreshold:      lowBat,
		BatteryCriticalThreshold: critBat,
		BatteryCheckIntervalMin:  checkMin,
		ProfileSyncIntervalHours: profileSyncHours,
	}, nil
}

func parseIntEnv(key string, fallback int) int {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	n, err := strconv.Atoi(val)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}
