//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestWebLoadersReadTheFileOnce serves dev.yaml from a pipe that a directory
// replaces while it is read, so a second search for the file ends at the one
// above the project.
func TestWebLoadersReadTheFileOnce(t *testing.T) {
	for name, load := range map[string]func() (string, error){
		"loadWebEnv": func() (string, error) {
			e, err := loadWebEnv("dev")
			return e.Project, err
		},
		"loadWebEnvMap": func() (string, error) {
			_, m, err := loadWebEnvMap("dev")
			project, _ := m["project"].(string)
			return project, err
		},
		"SES DNS": func() (string, error) {
			m, err := sesDNSAPILoadEnvMap("dev")
			project, _ := m["project"].(string)
			return project, err
		},
		"config warnings": func() (string, error) {
			report := collectEnvConfigWarnings("dev", webWarningInputs("dev"))
			if report.ConfigError != "" {
				return report.ConfigError, nil
			}
			return "acme", nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := servedProject(t)
			path := filepath.Join(root, "dev.yaml")
			text, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			above := "schema_version: 99999\nproject: above\nenv: dev\n"
			if name != "config warnings" {
				above = "project: above\nenv: dev\n"
			}
			if err := os.WriteFile(filepath.Join(root, "..", "dev.yaml"), []byte(above), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o644); err != nil {
				t.Skipf("no pipes here: %v", err)
			}
			replaced := make(chan error, 1)
			go func() {
				replaced <- func() error {
					pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
					if err != nil {
						return err
					}
					defer pipe.Close()
					if _, err := pipe.Write(text); err != nil {
						return err
					}
					if err := os.Remove(path); err != nil {
						return err
					}
					return os.Mkdir(path, 0o755)
				}()
			}()
			project, err := load()
			if err := <-replaced; err != nil {
				t.Fatal(err)
			}
			if err != nil || project != "acme" {
				t.Errorf("read %q, %v; want the environment of the project", project, err)
			}
		})
	}
}
