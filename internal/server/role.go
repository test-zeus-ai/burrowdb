package server

import (
	"fmt"
	"os"
	"strings"
)

// Role is which part of the work a process does. One image serves all three.
type Role string

const (
	// RoleAll serves the API and runs crons. The default, for one-process installs.
	RoleAll Role = "all"
	// RoleAPI serves HTTP and realtime and never runs crons, so any number can run.
	RoleAPI Role = "api"
	// RoleWorker runs crons and background work and serves only health endpoints.
	RoleWorker Role = "worker"
)

// ParseRole reads a role name; empty is RoleAll. Anything else is an error, so a typo does not
// start a process that both serves traffic and runs every cron.
func ParseRole(v string) (Role, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "all":
		return RoleAll, nil
	case "api":
		return RoleAPI, nil
	case "worker":
		return RoleWorker, nil
	}
	return "", fmt.Errorf("invalid BURROW_ROLE %q: want all, api or worker", v)
}

// RoleFromEnv reads BURROW_ROLE.
func RoleFromEnv() (Role, error) { return ParseRole(os.Getenv("BURROW_ROLE")) }

// ServesAPI reports whether the process serves the REST and realtime API.
func (r Role) ServesAPI() bool { return r != RoleWorker }

// RunsCrons reports whether the process may run cron jobs (still once per cluster, via leases).
func (r Role) RunsCrons() bool { return r != RoleAPI }
