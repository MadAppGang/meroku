package main

// GET /api/config-warnings?env=<name>
//
// The body is ConfigWarningReport (config_warnings.go): every configuration
// warning for the env, computed from its YAML on disk at request time, so the
// next GET after a save reflects the edit. Read-only: it never writes or
// migrates the file, never prints, and never calls AWS or the network.
//
// Status codes follow api_vpc_cidr.go: 4xx only for the caller's own mistakes
// (no env, unknown env); a YAML generate would refuse is a 200 carrying
// configError.

import (
	"errors"
	"net/http"
	"os"
)

// configWarningsAPIInputs builds the inputs for the env-level sources. A seam
// for tests. The web report has no region_drift: the server's AWS_REGION is
// not the shell any deploy runs in.
var configWarningsAPIInputs = webWarningInputs

func getConfigWarnings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	envName := r.URL.Query().Get("env")
	if envName == "" {
		writeAPIError(w, http.StatusBadRequest, "env parameter is required")
		return
	}
	if !configWarningsEnvExists(envName) {
		writeAPIError(w, http.StatusBadRequest, "unknown environment: "+envName)
		return
	}

	writeJSON(w, http.StatusOK, collectEnvConfigWarnings(envName, configWarningsAPIInputs(envName)))
}

// configWarningsEnvExists reports whether envName is an environment of the
// served project. One whose file cannot be read or parsed is: that is what the
// report's configError is for.
func configWarningsEnvExists(envName string) bool {
	if validEnvName(envName) != nil {
		return false
	}
	_, err := readProjectEnvFile("", envName)
	return !errors.Is(err, os.ErrNotExist)
}
