package main

import (
	"context"
	"errors"
	"os"
	"testing"

	"madappgang.com/meroku/tfinstall"
)

// TestMain keeps the events state probe off AWS and Terraform. A render with
// no previous main.tf reads the env's S3 state, which is every render in a
// fresh test directory; without a backend to reach, the readers answer what
// a backend without the object answers: nothing deployed, and the bus has
// no subscriber of another account. Tests of the
// probe replace them with their own stubs.
func TestMain(m *testing.M) {
	eventsRemoteStateReader = func(context.Context, Env) ([]byte, error) { return nil, errRemoteStateAbsent }
	eventsStatePuller = func(context.Context, string, string, string) ([]byte, error) {
		return nil, errors.New("No state file was found")
	}
	eventBusSubscribersLister = func(context.Context, Env, string) ([]eventBusSubscriber, error) { return nil, nil }
	terraformResolver = func(context.Context, string, string) (terraformResolution, error) {
		return terraformResolution{
			Install: tfinstall.Result{Binary: tfinstall.Binary{Path: "terraform", Version: pinnedTerraformVersion}},
			Need:    terraformNeed{Version: pinnedTerraformVersion, Reason: terraformNeedNoState},
			Backend: terraformBackend{Workspace: "default"},
		}, nil
	}
	readTerraformStateVersion = func(context.Context, Env) (stateVersionRead, error) { return stateVersionRead{}, nil }
	terraformBackendAgreement = func(string, string, Env) error { return nil }
	terraformInstaller = func() (terraformBinaryInstaller, error) { return testTerraformInstaller{}, nil }
	os.Exit(m.Run())
}

// testTerraformInstaller answers every request with the bare name, as if the
// version were in the cache, and never downloads or runs anything.
type testTerraformInstaller struct{}

func (testTerraformInstaller) Ensure(_ context.Context, r tfinstall.Request) (tfinstall.Result, error) {
	return tfinstall.Result{Binary: tfinstall.Binary{Path: "terraform", Version: r.Version, Source: tfinstall.SourceCache}}, nil
}

func (testTerraformInstaller) Reprobe(context.Context, tfinstall.Binary, tfinstall.Request) error {
	return nil
}
