// Package server turns the PocketBase engine into a burrowDB cluster member: configuration from
// BURROW_* variables, process roles, cluster-wide cron leases, health and drain endpoints, metrics
// and the migrate step.
package server

import (
	"fmt"
	"os"
	"strings"
)

// envAliases maps each burrowDB variable to the engine variables it sets. A variable that is
// already set keeps its value, so the engine's own names keep working.
var envAliases = map[string][]string{
	"BURROW_POSTGRES_URL":          {"POSTGRES_URL", "PB_POSTGRES_URL"},
	"BURROW_POSTGRES_DIRECT_URL":   {"POSTGRES_DIRECT_URL", "PB_POSTGRES_DIRECT_URL"},
	"BURROW_DATA_DB":               {"POSTGRES_DATA_DB"},
	"BURROW_AUX_DB":                {"POSTGRES_AUX_DB"},
	"BURROW_DATA_DIR":              {"PB_DATA_DIR"},
	"BURROW_READ_RETRY_BUDGET":     {"PB_READ_RETRY_BUDGET"},
	"BURROW_SHUTDOWN_TIMEOUT":      {"PB_SHUTDOWN_TIMEOUT"},
	"BURROW_ALLOW_CREATE_DATABASE": {"PB_ALLOW_CREATE_DATABASE"},
	"BURROW_REALTIME_BRIDGE":       {"PB_REALTIME_BRIDGE"},
}

// Defaults used when nothing is configured: a local PostgreSQL with the databases burrowDB creates.
const (
	DefaultDataDB = "burrow_data"
	DefaultAuxDB  = "burrow_aux"
	// EncryptionEnv names the variable that holds the settings encryption key (32 characters).
	EncryptionEnv = "BURROW_ENCRYPTION_KEY"
)

// ApplyEnv copies BURROW_* settings onto the engine's variables. Call it before the engine is built.
func ApplyEnv() {
	for src, dsts := range envAliases {
		v, ok := os.LookupEnv(src)
		if !ok {
			continue
		}
		for _, dst := range dsts {
			if _, set := os.LookupEnv(dst); !set {
				os.Setenv(dst, v)
			}
		}
	}
	setDefault("POSTGRES_DATA_DB", DefaultDataDB)
	setDefault("POSTGRES_AUX_DB", DefaultAuxDB)
	if os.Getenv("POSTGRES_URL") != "" {
		setDefault("PB_POSTGRES_URL", os.Getenv("POSTGRES_URL"))
	}
	if os.Getenv("POSTGRES_DIRECT_URL") != "" {
		setDefault("PB_POSTGRES_DIRECT_URL", os.Getenv("POSTGRES_DIRECT_URL"))
	}
}

func setDefault(key, value string) {
	if _, ok := os.LookupEnv(key); !ok {
		os.Setenv(key, value)
	}
}

// boolEnv reads a boolean variable; unset or empty returns def.
func boolEnv(key string, def bool) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "":
		return def, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s=%q is not a boolean", key, os.Getenv(key))
	}
}
