package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// TargetsFile is the name of the file, at the root of the deployment zip, that
// carries the per-target maps.
//
// Lambda caps a function's environment at 4 KB in total, and these maps grow
// with every service: past a dozen services they no longer fit. They are
// therefore shipped inside the artifact, next to the bootstrap, as one JSON
// object of variable name -> the JSON string Load decodes.
const TargetsFile = "targets.json"

// Where the per-target maps came from, as reported by BundledGetenv.
const (
	TargetsSourceBundle      = "bundle"
	TargetsSourceEnvironment = "environment"
)

// BundledGetenv returns a getenv for Load that answers every name present in
// dir/targets.json from that file and every other name from the supplied
// getenv, together with where the maps came from.
//
// A missing file is not an error: the returned getenv is the supplied one and
// the source is "environment", which is how a function deployed before the maps
// moved into the zip still starts. A file that is present but unreadable or not
// a JSON object of strings is an error, because silently falling back would run
// the Lambda with empty maps — every event resolving to nothing, reported as
// "not ours".
func BundledGetenv(dir string, getenv func(string) string) (func(string) string, string, error) {
	if getenv == nil {
		return nil, "", errors.New("config: getenv must not be nil")
	}

	path := filepath.Join(dir, TargetsFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return getenv, TargetsSourceEnvironment, nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("config: reading %s: %w", path, err)
	}

	var bundled map[string]string
	if err := json.Unmarshal(raw, &bundled); err != nil {
		return nil, "", fmt.Errorf("config: %s is not a JSON object of strings: %w", path, err)
	}
	if bundled == nil {
		return nil, "", fmt.Errorf("config: %s is null, not a JSON object", path)
	}

	return func(name string) string {
		if v, ok := bundled[name]; ok {
			return v
		}
		return getenv(name)
	}, TargetsSourceBundle, nil
}
