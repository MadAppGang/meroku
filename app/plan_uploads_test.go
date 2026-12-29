package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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
		"no hash":      {"source": path},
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
// belongs. Its file is as it was before Terraform started, also when it was built
// a moment before.
func TestPlanAcceptsAHashOfSomethingElse(t *testing.T) {
	for _, file := range []string{"build/hook.bin", "custom/one/hook.zip"} {
		p := newJobsProject(t, uploadScenario(map[string]any{"filename": "../../" + file, "source_code_hash": lambdaHashOf("the sources")}))
		p.write(file, "built")
		plan, _ := p.plan(stageMain)
		p.deployed(plan)
	}
}

func TestWrittenSince(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
	for name, test := range map[string]struct {
		modified time.Time
		want     bool
	}{
		"before":                              {at.Add(-time.Nanosecond), false},
		"at the same time":                    {at, true},
		"later":                               {at.Add(time.Minute), true},
		"in the same second, in whole ones":   {at.Truncate(time.Second), true},
		"in the second before, in whole ones": {at.Truncate(time.Second).Add(-time.Second), false},
	} {
		if got := writtenSince(test.modified, at); got != test.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// What a data source of the plan writes, or a resource will write, is new after
// the plan and nobody has replaced it.
func TestUploadsThatThePlanWrites(t *testing.T) {
	const upload = `{"address":"aws_lambda_function.hook","mode":"managed","type":"aws_lambda_function","name":"hook","change":{"actions":["create"],"after":{"filename":"hook.zip"%s}}}`
	const sources = `,"source_code_hash":"%s"`
	prior := func(resource string) string {
		return `"prior_state":{"values":{"root_module":{"child_modules":[{"resources":[` + resource + `]}]}}}`
	}
	archive := func(content string) string {
		return prior(fmt.Sprintf(`{"mode":"data","type":"archive_file","values":{"output_path":"./hook.zip","output_base64sha256":%q}}`, lambdaHashOf(content)))
	}
	withHash := fmt.Sprintf(upload, fmt.Sprintf(sources, lambdaHashOf("the sources")))
	noHash := fmt.Sprintf(upload, "")
	for name, test := range map[string]struct {
		plan     string
		replaced bool
	}{
		"an archive":                       {`{"resource_changes":[` + noHash + `],` + archive("built") + "}", false},
		"an archive, the hash of sources":  {`{"resource_changes":[` + withHash + `],` + archive("built") + "}", false},
		"an archive that was replaced":     {`{"resource_changes":[` + noHash + `],` + archive("another") + "}", true},
		"an archive in the planned values": {`{"resource_changes":[` + noHash + `],` + strings.Replace(strings.Replace(archive("built"), "prior_state\":{\"values", "planned_values", 1), "}}}", "}}", 1) + "}", false},
		"a resource that builds it": {`{"resource_changes":[` + noHash +
			`,{"address":"local_file.a","mode":"managed","type":"local_file","name":"a","change":{"actions":["create"],"after":{"filename":"hook.zip"}}}]}`, false},
		"nothing": {`{"resource_changes":[` + noHash + "]}", true},
		"a provisioner of something else": {`{"resource_changes":[` + noHash +
			`,{"address":"null_resource.a","mode":"managed","type":"null_resource","name":"a","change":{"actions":["create"],"after":{}}}],
			"configuration":{"root_module":{"resources":[{"mode":"managed","type":"null_resource","name":"a","provisioners":[{"type":"local-exec"}]}]}}}`, true},
		"a program that runs late": {`{"resource_changes":[` + noHash +
			`,{"address":"data.external.a","mode":"data","type":"external","name":"a","change":{"actions":["read"],"after":{}}}]}`, true},
	} {
		dir := t.TempDir()
		since := time.Now().Add(-time.Minute)
		if err := os.WriteFile(filepath.Join(dir, "hook.zip"), []byte("built"), 0o644); err != nil {
			t.Fatal(err)
		}
		uploads, err := uploadsOfPlan(dir, []byte(test.plan))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		in := planInputs{Archives: fileSums{}}
		replaced, err := in.addUploads(dir, uploads, planInputs{}, since)
		if err != nil || (len(replaced) > 0) != test.replaced {
			t.Errorf("%s: replaced %v, %v", name, replaced, err)
		}
	}
}

// Two paths can lead to one file. The upload is recorded under its own, so that
// another target of the link is noticed.
func TestUploadThroughALink(t *testing.T) {
	const upload = `{"address":"aws_s3_object.hook","mode":"managed","type":"aws_s3_object","name":"hook","change":{"actions":["create"],"after":{"source":"publish/hook.zip"}}}`
	for name, plan := range map[string]string{
		"an archive": `{"resource_changes":[` + upload + `],"prior_state":{"values":{"root_module":{"resources":[
			{"mode":"data","type":"archive_file","values":{"output_path":"build/hook.zip","output_base64sha256":"` + lambdaHashOf("built") + `"}}]}}}}`,
		"a resource": `{"resource_changes":[` + upload + `,{"address":"local_file.a","mode":"managed","type":"local_file","name":"a","change":{"actions":["create"],"after":{"filename":"build/hook.zip"}}}]}`,
	} {
		dir := t.TempDir()
		for _, sub := range []string{"build", "other"} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, sub, "hook.zip"), []byte(map[string]string{"build": "built", "other": "another"}[sub]), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		link := filepath.Join(dir, "publish")
		if err := os.Symlink("build", link); err != nil {
			t.Skip(err)
		}
		uploads, err := uploadsOfPlan(dir, []byte(plan))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		record := func() planInputs {
			in := planInputs{Archives: fileSums{}}
			replaced, err := in.addUploads(dir, uploads, planInputs{}, time.Now().Add(-time.Minute))
			if err != nil || len(replaced) > 0 {
				t.Errorf("%s: replaced %v, %v", name, replaced, err)
			}
			return in
		}
		first := record()
		if first.Archives["publish/hook.zip"] == "" {
			t.Errorf("%s: recorded as %v", name, first.Archives)
		}
		if name != "a resource" {
			continue // the archive has another hash then
		}
		if err := errors.Join(os.Remove(link), os.Symlink("other", link)); err != nil {
			t.Fatal(err)
		}
		if again := record(); again.Archives["publish/hook.zip"] == first.Archives["publish/hook.zip"] {
			t.Errorf("%s: another target is not noticed", name)
		}
	}
}

func TestPlanWarnsAboutAnUploadItCannotKnow(t *testing.T) {
	scenario := uploadScenario(map[string]any{"filename": ""})
	resources := scenario["resources"].([]map[string]any)
	resources[len(resources)-1]["unknown"] = []string{"filename"}
	p := newJobsProject(t, scenario)
	plan, summary := p.plan(stageMain)
	found := false
	for _, w := range summary.Warnings {
		found = found || w.Code == "not_checked" && strings.Contains(w.Detail, "filename of aws_lambda_function.hook")
	}
	if !found {
		t.Errorf("no warning names the resource: %+v", summary.Warnings)
	}
	p.deployed(plan)
}

// The AWS provider reads ~ as the home directory.
func TestUploadFromTheHomeDirectory(t *testing.T) {
	p := newJobsProject(t, uploadScenario(map[string]any{"filename": "~/build/hook.bin"}))
	home := filepath.Join(p.root, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if st := p.run(runRequest{Kind: runPlan}); st.Status != runFailed || st.Error.Code != codeValidationFailed {
		t.Fatalf("plan without the file: %s %+v", st.Status, st.Error)
	}
	p.write("home/build/hook.bin", "built")
	plan, _ := p.plan(stageMain)
	p.write("home/build/hook.bin", "another")
	p.refused(p.deploy(plan), plan, codePlanStale)

	builds := plannedUploadChange{Type: "local_file"}
	builds.Change.Actions, builds.Change.After = []string{"create"}, map[string]interface{}{"filename": "~/build/hook.bin"}
	if !builds.names("/example/env/dev", filepath.Join(home, "build", "hook.bin")) {
		t.Error("a resource that writes the file is not found")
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
