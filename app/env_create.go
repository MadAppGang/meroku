package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v2"
)

// newEnvNamePattern is what the name of a new environment may look like. It
// goes into AWS resource names. An existing environment may have another name.
var newEnvNamePattern = regexp.MustCompile(`^[a-z]{2,}$`)

// validNewEnvName checks the name of an environment that is to be created.
func validNewEnvName(name string) error {
	if err := validEnvName(name); err != nil {
		return err
	}
	if !newEnvNamePattern.MatchString(name) {
		return fmt.Errorf("invalid environment name %q: use at least two letters, only a-z in lower case", name)
	}
	return nil
}

// envExistsError refuses to create an environment whose name is taken.
type envExistsError struct {
	Name string
	Path string
}

func (e *envExistsError) Error() string {
	return fmt.Sprintf("environment '%s' already exists: %s", e.Name, e.Path)
}

// existingEnvFile returns the YAML that already uses name in the project
// directory root: in the root or in project/, with either extension.
func existingEnvFile(root, name string) (path string, exists bool, err error) {
	for _, dir := range []string{root, filepath.Join(root, "project")} {
		for _, ext := range []string{".yaml", ".yml"} {
			path := filepath.Join(dir, name+ext)
			_, err := os.Lstat(path)
			if err == nil {
				return path, true, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return "", false, fmt.Errorf("checking for an existing environment: %w", err)
			}
		}
	}
	return "", false, nil
}

// createEnvironment writes the YAML of a new environment into the project
// directory root and returns its path. A name that is taken is an
// *envExistsError; an existing file is never replaced.
func createEnvironment(root string, e Env) (path string, err error) {
	if err := validNewEnvName(e.Env); err != nil {
		return "", err
	}
	taken, exists, err := existingEnvFile(root, e.Env)
	if err != nil {
		return "", err
	}
	if exists {
		return "", &envExistsError{Name: e.Env, Path: taken}
	}

	data, err := yaml.Marshal(e)
	if err != nil {
		return "", fmt.Errorf("writing environment '%s': %w", e.Env, err)
	}
	path = filepath.Join(root, e.Env+".yaml")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return "", &envExistsError{Name: e.Env, Path: path}
	}
	if err != nil {
		return "", fmt.Errorf("creating %s: %w", path, err)
	}
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// This call created the file, so a half-written one is its to remove.
		os.Remove(path)
		return "", fmt.Errorf("writing %s: %w", path, err)
	}
	return path, nil
}
