package main

// terraform_state_version.go reads the Terraform version stamped in an
// environment's state, straight from the S3 object, before any Terraform runs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// stateVersionRead is what the state object says about its writer.
type stateVersionRead struct {
	Exists  bool
	Empty   bool
	Version string
	Serial  int64
	Lineage string
	URL     string
}

// readTerraformStateVersion reads e's state object for the workspace in
// TF_WORKSPACE through eventsRemoteStateReader and decodes only version,
// terraform_version, serial and lineage. No object is no state; a zero-byte
// object is an empty state; anything else that is not a version 4 state with
// a terraform_version is unreadable, as is a failed read. A variable so tests
// can replace it.
var readTerraformStateVersion = func(ctx context.Context, e Env) (stateVersionRead, error) {
	return decodeTerraformStateVersion(ctx, e, eventsRemoteStateReader)
}

// decodeTerraformStateVersion reads e's state object with read and decodes
// it by the rules of readTerraformStateVersion.
func decodeTerraformStateVersion(ctx context.Context, e Env, read func(context.Context, Env) ([]byte, error)) (stateVersionRead, error) {
	backend, err := terraformBackendFor(e, os.Getenv("TF_WORKSPACE"))
	if err != nil {
		return stateVersionRead{}, err
	}
	result := stateVersionRead{URL: backend.URL()}
	unreadable := func(kind terraformStateUnreadableKind, err error) (stateVersionRead, error) {
		return stateVersionRead{}, &terraformStateUnreadableError{
			Kind: kind, EnvName: e.Env, URL: backend.URL(), Profile: e.AWSProfile, Region: e.Region, Err: err,
		}
	}
	data, err := read(ctx, e)
	if errors.Is(err, errRemoteStateAbsent) {
		return result, nil
	}
	if err != nil {
		return unreadable(stateUnreadableAccess, err)
	}
	result.Exists = true
	if len(data) == 0 {
		result.Empty = true
		return result, nil
	}
	var doc struct {
		Version          *int    `json:"version"`
		TerraformVersion *string `json:"terraform_version"`
		Serial           int64   `json:"serial"`
		Lineage          string  `json:"lineage"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return unreadable(stateUnreadableInvalid, fmt.Errorf("not a JSON document: %w", err))
	}
	if doc.Version == nil || *doc.Version != 4 {
		return unreadable(stateUnreadableInvalid, errors.New("not a version 4 state"))
	}
	if doc.TerraformVersion == nil || *doc.TerraformVersion == "" {
		return unreadable(stateUnreadableInvalid, errors.New("it has no terraform_version"))
	}
	if _, err := parseTerraformSemver(*doc.TerraformVersion); err != nil {
		return unreadable(stateUnreadableInvalid, fmt.Errorf("terraform_version %q is not a version", *doc.TerraformVersion))
	}
	result.Version = *doc.TerraformVersion
	result.Serial = doc.Serial
	result.Lineage = doc.Lineage
	return result, nil
}
