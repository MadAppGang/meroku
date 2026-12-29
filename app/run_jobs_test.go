package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests run the real jobs of a run in this process, with the fake
// terraform and a local server in place of AWS.

const (
	jobsYAMLSecret  = "planted-yaml-token"
	jobsNewPassword = "fake-password" // what the fake terraform makes up for an unknown password
)

const jobsYAML = `schema_version: 33
project: shop
env: dev
region: eu-central-1
account_id: "000000000000"
aws_profile: example-dev
state_bucket: shop-state-dev
state_file: state.tfstate
state_lock_table: shop-locks
workload:
  backend_env_variables:
    API_TOKEN: planted-yaml-token
`

// fakeAWS answers for STS, and lists the buckets and tables that exist.
type fakeAWS struct {
	*httptest.Server
	mu       sync.Mutex
	accounts map[string]string // by access key
	buckets  []string
	tables   []string
	calls    []string
	// create answers CreateTable, and called hears of every table call.
	create func(w http.ResponseWriter, table string)
	called func(operation string)
}

var reAccessKey = regexp.MustCompile(`Credential=([^/]+)/`)

func newFakeAWS(t testing.TB) *fakeAWS {
	t.Helper()
	a := &fakeAWS{accounts: map[string]string{}}
	a.Server = httptest.NewServer(a)
	t.Cleanup(a.Close)
	return a
}

func (a *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	key := ""
	if m := reAccessKey.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		key = m[1]
	}
	target := r.Header.Get("X-Amz-Target")
	if _, operation, ok := strings.Cut(target, "."); ok && a.called != nil {
		a.called(operation)
	}
	switch {
	case strings.Contains(string(body), "Action=GetCallerIdentity"):
		a.calls = append(a.calls, "GetCallerIdentity "+key)
		account := a.accounts[key]
		if account == "" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<ErrorResponse><Error><Code>InvalidClientTokenId</Code><Message>unknown key</Message></Error></ErrorResponse>`)
			return
		}
		fmt.Fprintf(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, account)
	case strings.HasSuffix(target, ".DescribeTable"):
		var in struct{ TableName string }
		_ = json.Unmarshal(body, &in)
		if !slices.Contains(a.tables, in.TableName) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException","message":"no table"}`)
			return
		}
		fmt.Fprintf(w, `{"Table":{"TableName":%q,"TableStatus":"ACTIVE"}}`, in.TableName)
	case strings.HasSuffix(target, ".CreateTable") && a.create != nil:
		var in struct{ TableName string }
		_ = json.Unmarshal(body, &in)
		a.create(w, in.TableName)
	case r.Method == http.MethodGet && r.URL.Path == "/":
		var list strings.Builder
		for _, b := range a.buckets {
			fmt.Fprintf(&list, "<Bucket><Name>%s</Name></Bucket>", b)
		}
		fmt.Fprintf(w, "<ListAllMyBucketsResult><Buckets>%s</Buckets></ListAllMyBucketsResult>", list.String())
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
	}
}

// useAWSConfig makes config the AWS config of this process, and a the AWS it
// talks to. Nothing of this machine's AWS settings is left.
func (a *fakeAWS) useAWSConfig(t *testing.T, config string) {
	t.Helper()
	dir := t.TempDir()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "AWS_") || strings.HasPrefix(name, "TF_") {
			t.Setenv(name, "")
			os.Unsetenv(name)
		}
	}
	// The worker of a run sets and unsets these.
	for _, name := range slices.Concat(awsEnvYieldingToProfile, []string{"AWS_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION"}) {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", path)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "none"))
	t.Setenv("AWS_ENDPOINT_URL", a.URL)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

// jobsProject is a synthetic project whose runs happen in this process.
type jobsProject struct {
	t         *testing.T
	root      string
	aws       *fakeAWS
	terraform *fakeTerraform
	store     *runStore
}

func newJobsProject(t *testing.T, scenario map[string]any) *jobsProject {
	t.Helper()
	if !applySurvivesWorker {
		t.Skip("runs do not deploy on this system")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &jobsProject{t: t, root: root, aws: newFakeAWS(t), terraform: newFakeTerraform(t, scenario), store: newRunStore(root)}
	p.aws.accounts["PROFILEKEY"] = "000000000000"
	p.aws.buckets, p.aws.tables = []string{"shop-state-dev"}, []string{"shop-locks"}
	p.aws.useAWSConfig(t, "[profile example-dev]\nregion = eu-central-1\naws_access_key_id = PROFILEKEY\naws_secret_access_key = example\n")

	p.write("dev.yaml", jobsYAML)
	p.write("infrastructure/env/main.hbs", "terraform {\n  backend \"s3\" {\n    bucket = \"{{state_bucket}}\"\n    key    = \"{{state_file}}\"\n    region = \"{{region}}\"\n  }\n}\n")
	p.write("infrastructure/modules/one/main.tf", "# a module\n")
	p.write("custom/one/main.tf", "# a custom module\n")
	t.Chdir(root)

	// A run takes over the process that it is in.
	stdout, stderr, lazy, env := os.Stdout, os.Stderr, terraformLazyOutput, selectedEnvironment
	profile, region := selectedAWSProfile, selectedAWSRegion
	restore := func() {
		os.Stdout, os.Stderr, terraformLazyOutput = stdout, stderr, lazy
		log.SetOutput(stderr)
	}
	readState, readVersion := eventsRemoteStateReader, readTerraformStateVersion
	t.Cleanup(func() {
		restore()
		selectedEnvironment, selectedAWSProfile, selectedAWSRegion = env, profile, region
		eventsRemoteStateReader, readTerraformStateVersion = readState, readVersion
		beginTerraformOperation()
	})
	eventsRemoteStateReader = func(context.Context, Env) ([]byte, error) {
		data, err := os.ReadFile(p.stateFile())
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errRemoteStateAbsent
		}
		return data, err
	}
	readTerraformStateVersion = func(ctx context.Context, e Env) (stateVersionRead, error) {
		return decodeTerraformStateVersion(ctx, e, eventsRemoteStateReader)
	}
	p.store.launch = func(root, id string) (<-chan struct{}, error) {
		runWorker(p.store, id)
		restore()
		exited := make(chan struct{})
		close(exited)
		return exited, nil
	}
	return p
}

func (p *jobsProject) stateFile() string { return filepath.Join(p.terraform.Dir, "terraform.tfstate") }

func (p *jobsProject) write(name, content string) {
	p.t.Helper()
	path := filepath.Join(p.root, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *jobsProject) remove(name string) {
	p.t.Helper()
	if err := os.Remove(filepath.Join(p.root, name)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *jobsProject) run(req runRequest) runState {
	p.t.Helper()
	req.Env = "dev"
	st, err := p.store.start(p.t.Context(), req)
	if err != nil {
		p.t.Fatal(err)
	}
	return st
}

// plan makes a plan that must succeed.
func (p *jobsProject) plan(stage planStage) (runState, runPlanSummary) {
	p.t.Helper()
	st := p.run(runRequest{Kind: runPlan, Destroy: stage == stageDestroy})
	if st.Status != runSucceeded || st.Stage != stage {
		p.t.Fatalf("plan: %s at stage %q, want %q: %+v\n%s", st.Status, st.Stage, stage, st.Error, p.log(st.ID))
	}
	var summary runPlanSummary
	if _, err := p.store.summary(st.ID, &summary); err != nil {
		p.t.Fatal(err)
	}
	return st, summary
}

func (p *jobsProject) deploy(plan runState) runState {
	p.t.Helper()
	return p.run(runRequest{Kind: runDeploy, AppliesRun: plan.ID, Destroy: plan.Destroy, Confirmed: true})
}

// deployed is deploy for a plan that must succeed.
func (p *jobsProject) deployed(plan runState) {
	p.t.Helper()
	if st := p.deploy(plan); st.Status != runSucceeded {
		p.t.Fatalf("deploy: %s: %+v\n%s", st.Status, st.Error, p.log(st.ID))
	}
}

func (p *jobsProject) log(id string) string {
	data, _ := os.ReadFile(filepath.Join(p.store.runsDir(), id, runLogFile))
	return string(data)
}

// refused checks that st failed with code and left its plan unused.
func (p *jobsProject) refused(st, plan runState, code string) *toolError {
	p.t.Helper()
	if st.Status != runFailed || st.Error == nil || string(st.Error.Code) != code {
		p.t.Fatalf("run: %s with %+v, want %s\n%s", st.Status, st.Error, code, p.log(st.ID))
	}
	if st.Claimed || p.used(plan) {
		p.t.Fatalf("the run used up its plan: %+v", st.Error)
	}
	return st.Error
}

func (p *jobsProject) used(plan runState) bool {
	return runFileExists(filepath.Join(p.store.runsDir(), plan.ID), runConsumedFile)
}

func (p *jobsProject) applies() int {
	n := 0
	for _, c := range p.terraform.calls(p.t) {
		if c.Args[0] == "apply" {
			n++
		}
	}
	return n
}

// noSecrets checks every file of every run.
func (p *jobsProject) noSecrets(secrets ...string) {
	p.t.Helper()
	files := 0
	err := filepath.WalkDir(p.store.runsDir(), func(path string, d fs.DirEntry, err error) error {
		// A plan that can still be deployed has its secrets.
		if err != nil || d.IsDir() || d.Name() == runPlanFile {
			return err
		}
		data, err := os.ReadFile(path)
		files++
		for _, s := range secrets {
			if strings.Contains(string(data), s) {
				p.t.Errorf("%s has the secret %q:\n%s", filepath.Base(path), s, data)
			}
		}
		return err
	})
	if err != nil || files == 0 {
		p.t.Fatalf("looked at %d files: %v", files, err)
	}
}

func bucketScenario(rules ...map[string]any) map[string]any {
	return map[string]any{
		"resources": []map[string]any{{"address": "aws_s3_bucket.data", "values": map[string]any{"bucket": "shop-data-dev"}, "force_new": []string{"bucket"}}},
		"rules":     rules,
	}
}

func TestDeployAppliesAPlanOnce(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	plan, summary := p.plan(stageMain)
	if summary.Counts.Create != 1 || summary.NeedsConfirm {
		t.Fatalf("summary: %+v", summary)
	}
	p.deployed(plan)

	if st := p.deploy(plan); st.Status != runFailed || st.Error.Code != codePlanUsed {
		t.Fatalf("second deploy: %s %+v", st.Status, st.Error)
	}
	if n := p.applies(); n != 1 {
		t.Errorf("terraform applied %d times", n)
	}
	if _, summary := p.plan(stageMain); !summary.Empty {
		t.Errorf("the plan after the deploy is not empty: %+v", summary)
	}
	p.noSecrets(jobsYAMLSecret)
}

func TestDeployRefusesAPlanThatIsOutOfDate(t *testing.T) {
	withUpload := bucketScenario()
	withUpload["resources"] = append(withUpload["resources"].([]map[string]any),
		map[string]any{"address": "aws_lambda_function.hook", "values": map[string]any{"filename": "../../build/hook.bin"}})

	for _, test := range []struct {
		name    string
		changed string
		file    string // named in the error
		change  func(p *jobsProject, plan runState)
	}{
		{"the YAML", staleYAML, "dev.yaml", func(p *jobsProject, _ runState) { p.write("dev.yaml", jobsYAML+"# changed\n") }},
		{"a generated file", staleGenerated, "env/dev/main.tf", func(p *jobsProject, _ runState) { p.write("env/dev/main.tf", "# changed\n") }},
		{"a new Terraform file", staleGenerated, "env/dev/extra.tf", func(p *jobsProject, _ runState) { p.write("env/dev/extra.tf", "# new\n") }},
		{"the lock file", staleLockFile, "env/dev/.terraform.lock.hcl", func(p *jobsProject, _ runState) { p.write("env/dev/.terraform.lock.hcl", "# changed\n") }},
		{"a module", staleInfrastructure, "infrastructure/modules/one/main.tf", func(p *jobsProject, _ runState) {
			p.write("infrastructure/modules/one/main.tf", "# changed\n")
		}},
		{"a custom module", staleCustom, "custom/one/main.tf", func(p *jobsProject, _ runState) { p.write("custom/one/main.tf", "# changed\n") }},
		{"an archive of a module", staleArchives, "custom/one/hook.zip", func(p *jobsProject, _ runState) { p.write("custom/one/hook.zip", "changed") }},
		{"an archive in env", staleArchives, "env/dev/out/release.tar.gz", func(p *jobsProject, _ runState) { p.write("env/dev/out/release.tar.gz", "changed") }},
		{"an archive that is gone", staleArchives, "env/dev/release.jar", func(p *jobsProject, _ runState) { p.remove("env/dev/release.jar") }},
		{"a file that the plan uploads", staleArchives, "build/hook.bin", func(p *jobsProject, _ runState) { p.write("build/hook.bin", "changed") }},
		{"the saved plan", stalePlanFile, "", func(p *jobsProject, plan runState) {
			p.write(".meroku/runs/"+plan.ID+"/"+runPlanFile, "{}")
		}},
		{"the state", staleState, "", func(p *jobsProject, _ runState) { p.editState("serial", 9) }},
		{"another state", staleState, "", func(p *jobsProject, _ runState) { p.editState("lineage", "another") }},
		{"the version of the state", staleTerraformVersion, "", func(p *jobsProject, _ runState) { p.editState("terraform_version", "1.10.1") }},
		{"the endpoint", staleTarget, "", func(p *jobsProject, _ runState) { p.t.Setenv("AWS_ENDPOINT_URL_SNS", p.aws.URL) }},
		{"meroku", staleMerokuVersion, "", func(p *jobsProject, plan runState) {
			rec, err := p.store.read(plan.ID)
			if err != nil {
				p.t.Fatal(err)
			}
			rec.Fingerprint.MerokuVersion = "another"
			if err := p.store.write(rec); err != nil {
				p.t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newJobsProject(t, bucketScenario())
			first, _ := p.plan(stageMain)
			p.deployed(first) // so that there is a state
			p.write("custom/one/hook.zip", "built")
			p.write("env/dev/out/release.tar.gz", "built")
			p.write("env/dev/release.jar", "built")
			p.write("build/hook.bin", "built")
			p.terraform.setScenario(t, withUpload)

			plan, _ := p.plan(stageMain)
			test.change(p, plan)
			e := p.refused(p.deploy(plan), plan, codePlanStale)
			if got := fmt.Sprint(e.Details["changed"]); got != "["+test.changed+"]" {
				t.Errorf("changed: %s, want [%s]: %s", got, test.changed, e.Message)
			}
			if test.file != "" && fmt.Sprint(e.Details["files"]) != "["+test.file+"]" {
				t.Errorf("files: %v, want [%s]", e.Details["files"], test.file)
			}
			if n := p.applies(); n != 1 {
				t.Errorf("terraform applied %d times, want only the first deploy", n)
			}
		})
	}
}

// editState changes one field of the state.
func (p *jobsProject) editState(field string, value any) {
	p.t.Helper()
	data, err := os.ReadFile(p.stateFile())
	if err != nil {
		p.t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		p.t.Fatal(err)
	}
	doc[field] = value
	if data, err = json.Marshal(doc); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(p.stateFile(), data, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func TestDeployRefusesAStageThatIsOutOfDate(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	p.aws.buckets, p.aws.tables = nil, nil
	plan, summary := p.plan(stageStateBackend)
	if len(summary.Items) != 2 || !summary.MoreStages {
		t.Fatalf("summary: %+v", summary)
	}
	p.aws.buckets = []string{"shop-state-dev"}
	e := p.refused(p.deploy(plan), plan, codePlanStale)
	if got := fmt.Sprint(e.Details["changed"]); got != "["+staleStage+"]" {
		t.Errorf("changed: %s", got)
	}
}

// A YAML that somebody saves while the deploy makes its last checks is not
// deployed.
func TestDeployChecksTheYAMLUnderItsLock(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	plan, _ := p.plan(stageMain)

	inner, saved := readTerraformStateVersion, make(chan error, 1)
	var once sync.Once
	readTerraformStateVersion = func(ctx context.Context, e Env) (stateVersionRead, error) {
		if strings.Contains(string(debug.Stack()), ".deployJob.func") { // the claim
			once.Do(func() {
				locked := make(chan struct{})
				go func() {
					saved <- withEnvYAMLLock(p.root, func() error {
						close(locked)
						time.Sleep(300 * time.Millisecond) // time to claim the plan, for a deploy that does not wait
						return os.WriteFile(filepath.Join(p.root, "dev.yaml"), []byte(jobsYAML+"# saved\n"), 0o644)
					})
				}()
				<-locked
			})
		}
		return inner(ctx, e)
	}
	st := p.deploy(plan)
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the YAML was not saved during the deploy")
	}
	p.refused(st, plan, codePlanStale)
	if n := p.applies(); n != 0 {
		t.Errorf("terraform applied %d times", n)
	}
}

func TestDeployWaitsForNoWriterForever(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	plan, _ := p.plan(stageMain)
	err := withEnvYAMLLock(p.root, func() error {
		p.refused(p.deploy(plan), plan, codeFileBusy)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	p.deployed(plan)
}

// The worker does not rely on the tool to have asked for the confirmation.
func TestDeployWithoutConfirmation(t *testing.T) {
	p := newJobsProject(t, bucketScenario())
	first, _ := p.plan(stageMain)
	p.deployed(first)

	scenario := bucketScenario()
	scenario["resources"].([]map[string]any)[0]["values"] = map[string]any{"bucket": "shop-data2-dev"}
	p.terraform.setScenario(t, scenario)
	for _, stage := range []planStage{stageMain, stageDestroy} {
		plan, summary := p.plan(stage)
		if !summary.NeedsConfirm {
			t.Fatalf("%s: summary %+v", stage, summary)
		}
		st := p.run(runRequest{Kind: runDeploy, AppliesRun: plan.ID, Destroy: plan.Destroy})
		e := p.refused(st, plan, codeConfirmationRequired)
		if fmt.Sprint(e.Details["total"]) != "1" {
			t.Errorf("%s: details %v", stage, e.Details)
		}
	}
	if n := p.applies(); n != 1 {
		t.Errorf("terraform applied %d times, want only the first deploy", n)
	}
}

// A plan can be used again only when it is certain that nothing was changed.
func TestDeployGivesThePlanBack(t *testing.T) {
	exit := func(code int) *int { return &code }
	diagnostic := func(summary, detail string) []string {
		line, _ := json.Marshal(map[string]any{"@level": "error", "@message": "Error: " + summary, "type": "diagnostic",
			"diagnostic": map[string]any{"severity": "error", "summary": summary, "detail": detail}})
		return []string{string(line)}
	}
	for _, test := range []struct {
		name  string
		rule  map[string]any
		start error // of the apply
		code  string
		back  bool
	}{
		{"terraform did not start", nil, errors.New("no such program"), codeInternal, true},
		{"the state was locked", map[string]any{"command": "apply", "nth": 1, "exit": exit(1), "stdout": diagnostic("Error acquiring the state lock", "ID: example")}, nil, codeStateLocked, true},
		{"another error before the first change", map[string]any{"command": "apply", "nth": 1, "exit": exit(1), "stdout": diagnostic("Invalid provider", "example")}, nil, codeTerraformFailed, false},
		{"no message at all", map[string]any{"command": "apply", "nth": 1, "exit": exit(1)}, nil, codeTerraformFailed, false},
		{"a change failed", map[string]any{"command": "apply", "nth": 1, "fail_at": "aws_s3_bucket.data", "fail_summary": "Error acquiring the state lock"}, nil, codeStateLocked, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rules := []map[string]any{}
			if test.rule != nil {
				rules = append(rules, test.rule)
			}
			p := newJobsProject(t, bucketScenario(rules...))
			plan, _ := p.plan(stageMain)
			agreement := terraformBackendAgreement
			defer func() { terraformBackendAgreement = agreement }()
			terraformBackendAgreement = func(dir, verb string, e Env) error {
				if verb == "apply" && test.start != nil {
					return test.start
				}
				return agreement(dir, verb, e)
			}

			st := p.deploy(plan)
			if st.Status != runFailed || st.Error.Code != test.code {
				t.Fatalf("deploy: %s %+v", st.Status, st.Error)
			}
			if st.Claimed == test.back || p.used(plan) == test.back {
				t.Errorf("claimed %t and used %t, want the plan back: %t", st.Claimed, p.used(plan), test.back)
			}
			terraformBackendAgreement = agreement
			again := p.deploy(plan)
			if test.back && again.Status != runSucceeded {
				t.Errorf("the plan cannot be deployed again: %+v", again.Error)
			}
			if !test.back && (again.Status != runFailed || again.Error.Code != codePlanUsed) {
				t.Errorf("second deploy: %s %+v", again.Status, again.Error)
			}
		})
	}
}

// secretsScenario has an apply that makes a password, and a message that quotes
// it with secrets of the state.
func secretsScenario(rule map[string]any) map[string]any {
	rule["command"] = "apply"
	return map[string]any{
		"resources": []map[string]any{
			{"address": "aws_db_instance.main", "values": map[string]any{"password": "", "username": "shop"}, "unknown": []string{"password"}, "sensitive": []string{"password"}},
			{"address": "aws_ecs_service.api", "values": map[string]any{"name": "shop_service_dev"}},
		},
		"rules": []map[string]any{rule},
	}
}

func TestSecretsNeverReachTheFilesOfARun(t *testing.T) {
	detail := "password " + jobsNewPassword + ", token " + jobsYAMLSecret + ", variable planted-container-value, header planted-header-value"
	p := newJobsProject(t, secretsScenario(map[string]any{"fail_at": "aws_ecs_service.api", "fail_summary": "it failed", "fail_detail": detail}))
	state := map[string]any{"version": 4, "terraform_version": pinnedTerraformVersion, "serial": 3, "lineage": "example", "outputs": map[string]any{},
		"resources": []map[string]any{
			{"mode": "managed", "type": "aws_ecs_task_definition", "name": "old", "provider": `provider["registry.terraform.io/hashicorp/aws"]`,
				"instances": []map[string]any{{"attributes": map[string]any{"id": "example",
					"container_definitions": `[{"name":"api","environment":[{"name":"HINT","value":"planted-container-value"}]}]`}}}},
			{"mode": "managed", "type": "aws_cloudfront_distribution", "name": "old", "provider": `provider["registry.terraform.io/hashicorp/aws"]`,
				"instances": []map[string]any{{"attributes": map[string]any{"id": "example",
					"origin": []any{map[string]any{"custom_header": []any{map[string]any{"name": "X-Origin", "value": "planted-header-value"}}}}}}}},
		}}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.stateFile(), data, 0o600); err != nil {
		t.Fatal(err)
	}

	plan, _ := p.plan(stageMain)
	st := p.deploy(plan)
	if st.Status != runFailed || st.Error.Code != codeTerraformFailed || !strings.Contains(st.Error.Message, "password "+redactedMarker) {
		t.Fatalf("deploy: %s %+v", st.Status, st.Error)
	}
	p.noSecrets(jobsNewPassword, jobsYAMLSecret, "planted-container-value", "planted-header-value")
}

// When the state does not have what the apply made, nobody knows which part of
// a message is the new password.
func TestSecretsOfAnApplyWithoutItsState(t *testing.T) {
	const quoted = "planted-new-password"
	exit := 1
	events := []string{}
	for _, e := range []map[string]any{
		{"type": "apply_start", "@message": "aws_db_instance.main: Creating...", "hook": map[string]any{"resource": map[string]any{"addr": "aws_db_instance.main"}, "action": "create"}},
		{"type": "apply_complete", "@message": "aws_db_instance.main: made with " + quoted, "hook": map[string]any{"resource": map[string]any{"addr": "aws_db_instance.main"}, "action": "create"}},
		{"type": "diagnostic", "@message": "Error: Failed to save state", "diagnostic": map[string]any{"severity": "error", "summary": "Failed to save state", "detail": "it has " + quoted}},
	} {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, string(line))
	}
	for _, name := range []string{"no state", "the state from before"} {
		t.Run(name, func(t *testing.T) {
			p := newJobsProject(t, bucketScenario())
			if name != "no state" {
				first, _ := p.plan(stageMain)
				p.deployed(first)
			}
			p.terraform.setScenario(t, secretsScenario(map[string]any{"exit": exit, "stdout": events}))
			plan, _ := p.plan(stageMain)
			st := p.run(runRequest{Kind: runDeploy, AppliesRun: plan.ID, Confirmed: true})
			if st.Status != runFailed || st.Error.Code != codeStateNotSaved {
				t.Fatalf("deploy: %s %+v", st.Status, st.Error)
			}
			p.noSecrets(quoted)
		})
	}
}

func TestPlanShowsWhatItImports(t *testing.T) {
	scenario := bucketScenario()
	scenario["resources"].([]map[string]any)[0]["import_id"] = "shop-data-dev"
	p := newJobsProject(t, scenario)
	_, summary := p.plan(stageMain)
	if len(summary.Details) != 1 || summary.Details[0].ImportID != "shop-data-dev" {
		t.Errorf("details: %+v", summary.Details)
	}
}

func TestPlanWithABrokenCredentialProcess(t *testing.T) {
	const secret = "planted-secret-key"
	p := newJobsProject(t, bucketScenario())
	p.aws.useAWSConfig(t, brokenCredentialProcess(t, "Version: 1 SecretAccessKey: "+secret))
	st := p.run(runRequest{Kind: runPlan})
	if st.Status != runFailed || st.Error == nil || st.Error.Code != codeAWSError || !strings.Contains(st.Error.Message, "credential_process of profile example-dev") {
		t.Errorf("plan: %s with %+v", st.Status, st.Error)
	}
	p.noSecrets(secret)
}
