package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lambdaHashOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func md5Of(content string) string {
	sum := md5.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}

func uploadScenario(values map[string]any, rules ...map[string]any) map[string]any {
	scenario := bucketScenario(rules...)
	resource := map[string]any{"address": "aws_lambda_function.hook", "values": values}
	if values["source"] != nil {
		resource["address"] = "aws_s3_object.hook"
	}
	scenario["resources"] = append(scenario["resources"].([]map[string]any), resource)
	return scenario
}

// A file that somebody replaces while Terraform plans is not the one that the
// plan has the hash of.
func TestPlanRefusesAnUploadReplacedWhileItWasMade(t *testing.T) {
	const path = "../../build/hook.bin"
	for name, values := range map[string]map[string]any{
		"lambda":       {"filename": path, "source_code_hash": lambdaHashOf("built")},
		"etag":         {"source": path, "etag": md5Of("built")},
		"source_hash":  {"source": path, "source_hash": lambdaHashOf("built")},
		"in a watched": {"filename": "../../custom/one/hook.zip", "source_code_hash": lambdaHashOf("built")},
	} {
		t.Run(name, func(t *testing.T) {
			file := strings.TrimPrefix(fmt.Sprint(values["filename"]), "../../")
			if values["source"] != nil {
				file = "build/hook.bin"
			}
			p := newJobsProject(t, uploadScenario(values, map[string]any{"command": "plan", "nth": 1, "write_files": map[string]string{"../../" + file: "another"}}))
			p.write(file, "built")

			st := p.run(runRequest{Kind: runPlan})
			if st.Status != runFailed || st.Error.Code != codePlanStale || !strings.Contains(fmt.Sprint(st.Error.Details), file) {
				t.Fatalf("plan: %s %+v", st.Status, st.Error)
			}
			p.write(file, "built")
			p.plan(stageMain)
		})
	}
}

// A module can keep a checksum of its sources where the hash of the content
// belongs. Its file is as it was before Terraform started.
func TestPlanAcceptsAHashOfSomethingElse(t *testing.T) {
	for _, file := range []string{"build/hook.bin", "custom/one/hook.zip"} {
		p := newJobsProject(t, uploadScenario(map[string]any{"filename": "../../" + file, "source_code_hash": lambdaHashOf("the sources")}))
		p.write(file, "built")
		hourAgo := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(p.root, file), hourAgo, hourAgo); err != nil {
			t.Fatal(err)
		}
		plan, _ := p.plan(stageMain)
		p.deployed(plan)
	}
}

func TestPlanRefusesAnUploadThatIsNotThere(t *testing.T) {
	p := newJobsProject(t, uploadScenario(map[string]any{"filename": "../../build/hook.bin"}))
	st := p.run(runRequest{Kind: runPlan})
	if st.Status != runFailed || st.Error.Code != codeValidationFailed {
		t.Fatalf("plan: %s %+v", st.Status, st.Error)
	}
	for _, want := range []string{"filename of aws_lambda_function.hook", "build/hook.bin"} {
		if !strings.Contains(st.Error.Message, want) {
			t.Errorf("the message does not have %q: %s", want, st.Error.Message)
		}
	}

	// The apply writes it.
	scenario := uploadScenario(map[string]any{"filename": "../../build/hook.bin"})
	scenario["resources"] = append(scenario["resources"].([]map[string]any),
		map[string]any{"address": "local_file.hook", "values": map[string]any{"filename": "./../../build/hook.bin"}})
	p.terraform.setScenario(t, scenario)
	p.plan(stageMain)
}

func TestSensitiveUploadPathIsNotShown(t *testing.T) {
	const path = "build/planted-customer.bin"
	scenario := uploadScenario(map[string]any{"filename": "../../" + path, "source_code_hash": lambdaHashOf("built")})
	resources := scenario["resources"].([]map[string]any)
	resources[len(resources)-1]["sensitive"] = []string{"filename"}
	p := newJobsProject(t, scenario)

	shows := func(st runState) {
		t.Helper()
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "planted-customer") || strings.Contains(p.log(st.ID), "planted-customer") {
			t.Errorf("the path is shown: %s", data)
		}
		if st.Error == nil || !strings.Contains(string(data), "aws_lambda_function.hook") {
			t.Errorf("the resource is not named: %s", data)
		}
	}
	missing := p.run(runRequest{Kind: runPlan})
	if missing.Error == nil || missing.Error.Code != codeValidationFailed {
		t.Fatalf("plan without the file: %+v", missing.Error)
	}
	shows(missing)

	p.write(path, "built")
	plan, _ := p.plan(stageMain)
	p.write(path, "another")
	st := p.deploy(plan)
	p.refused(st, plan, codePlanStale)
	shows(st)
}

func TestUploadsOfPlan(t *testing.T) {
	const lambda = `{"address":"module.ci.aws_lambda_function.deploy[0]","module_address":"module.ci","mode":"managed","type":"aws_lambda_function","name":"deploy",
		"change":{"actions":["%s"],"before":%s,"after":{"filename":".build/dev/ci.zip","source_code_hash":%q,"memory_size":256}}}`
	const before = `{"filename":".build/dev/ci.zip","source_code_hash":"old","memory_size":128}`
	build := func(actions, provisioners string) string {
		return `{"resource_changes":[%s,{"address":"module.ci.null_resource.build[\"a.b\"]","module_address":"module.ci","mode":"managed","type":"null_resource","name":"build",
			"change":{"actions":` + actions + `,"after":{"triggers":{}}}}],
			"configuration":{"root_module":{"module_calls":{"ci":{"module":{"resources":[{"mode":"managed","type":"null_resource","name":"build","provisioners":` + provisioners + `}]}}}}}}`
	}
	const external = `{"resource_changes":[%s,{"address":"data.external.build","mode":"data","type":"external","name":"build","change":{"actions":["read"],"after":{}}}]}`
	hash := lambdaHashOf("content")
	created := fmt.Sprintf(lambda, "create", "null", hash)
	for name, test := range map[string]struct {
		plan              string
		sent, built, hash bool
		none              bool
	}{
		"built by a provisioner":            {plan: fmt.Sprintf(build(`["create"]`, `[{"type":"local-exec"}]`), created), sent: true, built: true, hash: true},
		"the provisioner does not run":      {plan: fmt.Sprintf(build(`["no-op"]`, `[{"type":"local-exec"}]`), created), sent: true, hash: true},
		"a resource without a provisioner":  {plan: fmt.Sprintf(build(`["create"]`, "[]"), created), sent: true, hash: true},
		"built by a program that runs late": {plan: fmt.Sprintf(external, created), sent: true, built: true, hash: true},
		"an update of the code":             {plan: `{"resource_changes":[` + fmt.Sprintf(lambda, "update", before, hash) + `]}`, sent: true, hash: true},
		"an update of another setting":      {plan: `{"resource_changes":[` + fmt.Sprintf(lambda, "update", before, "old") + `]}`},
		"a checksum of the sources":         {plan: `{"resource_changes":[` + fmt.Sprintf(lambda, "create", "null", strings.Repeat("ab", 20)) + `]}`, sent: true},
		"no change":                         {plan: `{"resource_changes":[` + fmt.Sprintf(lambda, "no-op", before, hash) + `]}`, none: true},
	} {
		uploads, err := uploadsOfPlan("/example/env/dev", []byte(test.plan))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if test.none {
			if len(uploads) != 0 {
				t.Errorf("%s: %+v", name, uploads)
			}
			continue
		}
		if len(uploads) != 1 {
			t.Errorf("%s: %+v", name, uploads)
			continue
		}
		u := uploads[0]
		if u.Sent != test.sent || u.Built != test.built || (u.Hash != nil) != test.hash || u.Path != "/example/env/dev/.build/dev/ci.zip" {
			t.Errorf("%s: %+v", name, u)
		}
	}
}
