package main

import (
	"os"
	"strconv"
	"strings"
)

type AppConfig struct {
	ListenAddr             string
	RefreshIntervalSeconds int
	ViewPasscode           string
	CPAMPBaseURL           string
	CPAMPAdminKeyEnv       string
	CPAMPAdminKeyFile      string
	CPAAuthsDir            string
	CPAPriorityDir         string
	CPALamplighterDir      string
	CPAContainerAuthDir    string
	CPAHistoryGroupsFile   string
	AISBaseURL             string
	AISEnvFile             string
	QuotasFile             string
}

const defaultRefreshIntervalSeconds = 15

func loadConfig() AppConfig {
	interval := defaultRefreshIntervalSeconds
	if raw := strings.TrimSpace(os.Getenv("REFRESH_INTERVAL_SECONDS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 15 && n <= 3600 {
			interval = n
		}
	}
	return AppConfig{
		ListenAddr:             envOrDefault("LISTEN_ADDR", ":8080"),
		RefreshIntervalSeconds: interval,
		ViewPasscode:           strings.TrimSpace(os.Getenv("VIEW_PASSCODE")),
		CPAMPBaseURL:           envOrDefault("CPAMP_BASE_URL", "http://cpa-manager-plus:18317"),
		CPAMPAdminKeyEnv:       strings.TrimSpace(os.Getenv("CPAMP_ADMIN_KEY")),
		CPAMPAdminKeyFile:      envOrDefault("CPAMP_ADMIN_KEY_FILE", "/mnt/secrets/cpamp_admin_key"),
		CPAAuthsDir:            envOrDefault("CPA_AUTHS_DIR", "/mnt/cpa/auths"),
		CPAPriorityDir:         envOrDefault("CPA_PRIORITY_DIR", "/mnt/cpa/priority"),
		CPALamplighterDir:      envOrDefault("CPA_LAMPLIGHTER_DIR", "/mnt/cpa/lamplighter"),
		CPAContainerAuthDir:    envOrDefault("CPA_CONTAINER_AUTH_DIR", "/root/.cli-proxy-api"),
		CPAHistoryGroupsFile:   envOrDefault("CPA_HISTORY_GROUPS_FILE", "/mnt/secrets/history_groups.json"),
		AISBaseURL:             envOrDefault("AIS_BASE_URL", "http://aistudio2api:2048"),
		AISEnvFile:             envOrDefault("AIS_ENV_FILE", "/mnt/ais/.env"),
		QuotasFile:             envOrDefault("QUOTAS_FILE", "/app/quotas.json"),
	}
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
