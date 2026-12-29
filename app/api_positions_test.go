package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The name of the environment is part of a file name, so it must not lead out
// of the directory of the positions.
func TestPositionsRefuseANameThatIsAPath(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "x-positions.json")
	if err := os.WriteFile(outside, []byte(`{"environment":"outside"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)

	read := httptest.NewRecorder()
	getNodePositions(read, httptest.NewRequest(http.MethodGet, "/api/positions?environment=../../x", nil))
	if read.Code != http.StatusBadRequest {
		t.Errorf("reading answered %d: %s", read.Code, read.Body)
	}
	save := httptest.NewRecorder()
	saveNodePositions(save, httptest.NewRequest(http.MethodPost, "/api/positions", strings.NewReader(`{"environment":"../../x","positions":[]}`)))
	if save.Code != http.StatusBadRequest {
		t.Errorf("saving answered %d: %s", save.Code, save.Body)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != `{"environment":"outside"}` {
		t.Errorf("the file outside is now %q, %v", data, err)
	}

	ok := httptest.NewRecorder()
	saveNodePositions(ok, httptest.NewRequest(http.MethodPost, "/api/positions", strings.NewReader(`{"environment":"dev","positions":[]}`)))
	if ok.Code != http.StatusOK {
		t.Errorf("saving dev answered %d: %s", ok.Code, ok.Body)
	}
}
