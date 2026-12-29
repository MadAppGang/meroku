package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestContainersOf(t *testing.T) {
	const api = `{"name":"api","image":"example/api:1","cpu":256,"environment":[{"name":"A","value":"1"},{"name":"B","value":"2"}],"secrets":[{"name":"S","valueFrom":"arn:one"},{"name":"T","valueFrom":"arn:two"}]}`
	const sidecar = `{"name":"sidecar","image":"example/sidecar:1","environment":[{"name":"PORT","value":"1"}],"secrets":[{"name":"KEY","valueFrom":"arn:key"}]}`
	for _, tt := range []struct {
		name          string
		before, after interface{}
		unknown       bool
		want          string // the JSON of the changes, or why there are none
	}{
		{name: "container added", before: "[" + api + "]", after: "[" + sidecar + "," + api + "]",
			want: `[{"name":"sidecar","action":"added","environment":{"added":["PORT"]},"secrets":{"added":["KEY"]}}]`},
		{name: "container removed", before: "[" + sidecar + "," + api + "]", after: "[" + api + "]",
			want: `[{"name":"sidecar","action":"removed","environment":{"removed":["PORT"]},"secrets":{"removed":["KEY"]}}]`},
		{name: "container renamed", before: `[{"name":"old"}]`, after: `[{"name":"new"}]`,
			want: `[{"name":"new","action":"added"},{"name":"old","action":"removed"}]`},
		{name: "created", after: "[" + sidecar + "]",
			want: `[{"name":"sidecar","action":"added","environment":{"added":["PORT"]},"secrets":{"added":["KEY"]}}]`},
		{name: "deleted", before: "[" + sidecar + "]",
			want: `[{"name":"sidecar","action":"removed","environment":{"removed":["PORT"]},"secrets":{"removed":["KEY"]}}]`},
		{name: "every kind of change", before: "[" + api + "]",
			after: `[{"name":"api","image":"example/api:2","cpu":512,"healthCheck":{"command":["true"]},"environment":[{"name":"C","value":"3"},{"name":"A","value":"changed"}],"secrets":[{"name":"U","valueFrom":"arn:three"},{"name":"S","valueFrom":"arn:other"}]}]`,
			want:  `[{"name":"api","action":"changed","environment":{"added":["C"],"removed":["B"],"changed":["A"]},"secrets":{"added":["U"],"removed":["T"],"changed":["S"]},"fields":["cpu","healthCheck","image"]}]`},
		{name: "only reordered", before: "[" + api + "," + sidecar + "]",
			after: `[` + sidecar + `,{"secrets":[{"valueFrom":"arn:two","name":"T"},{"name":"S","valueFrom":"arn:one"}],"environment":[{"name":"B","value":"2"},{"name":"A","value":"1"}],"cpu":256,"image":"example/api:1","name":"api"}]`,
			want:  `[]`},
		{name: "defaults that ECS writes", before: `[{"name":"api","cpu":0,"essential":true,"environment":[],"mountPoints":[],"systemControls":[]}]`, after: `[{"name":"api","environment":null}]`, want: `[]`},
		{name: "a list instead of a text", before: []interface{}{map[string]interface{}{"name": "api", "image": "a"}},
			after: []interface{}{map[string]interface{}{"name": "api", "image": "b"}}, want: `[{"name":"api","action":"changed","fields":["image"]}]`},
		{name: "new side unknown", before: "[" + api + "]", unknown: true, want: containersAfterUnknown},
		{name: "created with an unknown side", unknown: true, want: containersAfterUnknown},
		{name: "not JSON", before: "[" + api + "]", after: "fake-text", want: containersNotReadable},
		{name: "not JSON before", before: "[", after: "[" + api + "]", want: containersNotReadable},
		{name: "no list", before: `{"name":"api"}`, after: "[" + api + "]", want: containersNotReadable},
		{name: "no name", before: "[" + api + "]", after: `[{"image":"a"}]`, want: containersNotReadable},
		{name: "one name twice", before: "[" + api + "]", after: "[" + api + "," + api + "]", want: containersNotReadable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var rc ResourceChange
			rc.Change.Before = map[string]interface{}{"container_definitions": tt.before}
			rc.Change.After = map[string]interface{}{"container_definitions": tt.after}
			if tt.unknown {
				rc.Change.AfterUnknown = map[string]interface{}{"container_definitions": true}
			}
			c := containersOf(rc)
			if c == nil {
				t.Fatal("no comparison")
			}
			got := c.NotCompared
			if got == "" {
				data, err := json.Marshal(c.Changes)
				if err != nil {
					t.Fatal(err)
				}
				got = string(data)
			} else if c.Changes != nil {
				t.Errorf("changes beside %q: %+v", got, c.Changes)
			}
			if got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
	if c := containersOf(ResourceChange{}); c != nil {
		t.Errorf("a resource without containers: %+v", c)
	}
}

const taskAddress = "aws_ecs_task_definition.api"

// showContainers is what plan_show answers for container_definitions, and the
// whole answer.
func (p *jobsProject) showContainers(plan runState, summary runPlanSummary) (planAttributeValues, string) {
	p.t.Helper()
	answer, err := planShowAddress(plan.ID, taskAddress, summary)
	if err != nil {
		p.t.Fatal(err)
	}
	data, err := json.Marshal(answer)
	if err != nil {
		p.t.Fatal(err)
	}
	for _, a := range answer.(planShowResource).Attributes {
		if a.Name == containerDefinitionsAttribute {
			return a, string(data)
		}
	}
	p.t.Fatalf("no container_definitions in %s", data)
	return planAttributeValues{}, ""
}

func scenarioWithContainers(definitions string, unknown ...string) map[string]any {
	values := map[string]any{"family": "example"}
	if definitions != "" {
		values["container_definitions"] = definitions
	}
	return map[string]any{"resources": []map[string]any{
		{"address": taskAddress, "values": values, "unknown": unknown, "force_new": []string{"container_definitions"}},
	}}
}

// plan_show names what changes in the containers, for a deploy and for a
// destroy. No value reaches the answer, the summary or the log, and a name that
// is also the value of a secret variable is masked.
func TestPlanShowNamesWhatChangesInContainers(t *testing.T) {
	definitions := func(n string) string {
		return fmt.Sprintf(`[{"name":"api","image":"planted-image-%[1]s","cpu":%[2]d,"command":["planted-command-%[1]s"],
			"healthCheck":{"command":["planted-check-%[1]s"]},"dockerLabels":{"label":"planted-label-%[1]s"},
			"environment":[{"name":"KEPT","value":"planted-kept"},{"name":"TOKEN","value":"planted-env-%[1]s"},{"name":"API_TOKEN","value":"planted-name"},{"name":"planted-name","value":"planted-x-%[1]s"}],
			"secrets":[{"name":"PG_%[1]s","valueFrom":"planted-arn-%[1]s"},{"name":"KEY","valueFrom":"planted-key-arn-%[1]s"}]},
			{"name":"planted-name","image":"planted-image-%[1]s"}]`, n, 100+len(n))
	}
	p := newJobsProject(t, scenarioWithContainers(definitions("one")))
	check := func(plan runState, summary runPlanSummary, want string) {
		t.Helper()
		a, answer := p.showContainers(plan, summary)
		got, err := json.Marshal(a.Containers)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want || a.ContainersNotCompared != "" {
			t.Errorf("containers %s %s\nwant %s", got, a.ContainersNotCompared, want)
		}
		for _, side := range []interface{}{a.Before, a.After} {
			if side != nil && side != redactedMarker {
				t.Errorf("container_definitions shows %v", side)
			}
		}
		if strings.Contains(answer, "planted-") {
			t.Errorf("a value is in the answer: %s", answer)
		}
		p.noSecrets("planted-")
	}

	first, summary := p.plan(stageMain)
	check(first, summary, `[{"name":"api","action":"added","environment":{"added":["API_TOKEN","KEPT","TOKEN","[REDACTED]"]},"secrets":{"added":["KEY","PG_one"]}},`+
		`{"name":"[REDACTED]","action":"added"}]`)
	p.deployed(first)

	p.terraform.setScenario(t, scenarioWithContainers(definitions("three")))
	second, summary := p.plan(stageMain)
	check(second, summary, `[{"name":"api","action":"changed","environment":{"changed":["TOKEN","[REDACTED]"]},`+
		`"secrets":{"added":["PG_three"],"removed":["PG_one"],"changed":["KEY"]},"fields":["command","cpu","dockerLabels","healthCheck","image"]},`+
		`{"name":"[REDACTED]","action":"changed","fields":["image"]}]`)

	destroy, summary := p.plan(stageDestroy)
	check(destroy, summary, `[{"name":"api","action":"removed","environment":{"removed":["API_TOKEN","KEPT","TOKEN","[REDACTED]"]},"secrets":{"removed":["KEY","PG_one"]}},`+
		`{"name":"[REDACTED]","action":"removed"}]`)
}

// A definition that Terraform marks as sensitive is compared before it is
// masked.
func TestSensitiveContainersAreCompared(t *testing.T) {
	plan, err := decodePlan([]byte(`{"resource_changes":[{"address":"aws_ecs_task_definition.api","mode":"managed","type":"aws_ecs_task_definition","name":"api","change":{
		"actions":["delete","create"],"before_sensitive":{"container_definitions":true},"after_sensitive":{"container_definitions":true},
		"before":{"container_definitions":"[{\"name\":\"api\",\"image\":\"a\"}]"},"after":{"container_definitions":"[{\"name\":\"api\",\"image\":\"b\"}]"}}}]}`), "plan.tfplan")
	if err != nil {
		t.Fatal(err)
	}
	change := plan.ResourceChanges[0].Change
	if c := change.Containers; c == nil || len(c.Changes) != 1 || strings.Join(c.Changes[0].Fields, " ") != "image" {
		t.Errorf("containers: %+v", c)
	}
	if change.After["container_definitions"] != planSensitiveMarker {
		t.Errorf("after: %v", change.After)
	}
}

func TestPlanShowSaysWhyContainersAreNotCompared(t *testing.T) {
	const known = `[{"name":"api","environment":[{"name":"TOKEN","value":"planted-value"}]},{"name":"b"}]`
	for _, tt := range []struct {
		name  string
		after map[string]any
		want  string
	}{
		{"unknown", scenarioWithContainers("", "container_definitions"), `"containers_not_compared":"after_unknown"`},
		{"not JSON", scenarioWithContainers("planted-text"), `"containers_not_compared":"not_readable"`},
		{"reordered", scenarioWithContainers(`[{"name":"b"},{"environment":[{"value":"planted-value","name":"TOKEN"}],"name":"api"}]`), `"containers":[]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newJobsProject(t, scenarioWithContainers(known))
			first, _ := p.plan(stageMain)
			p.deployed(first)
			p.terraform.setScenario(t, tt.after)
			plan, summary := p.plan(stageMain)
			_, answer := p.showContainers(plan, summary)
			if !strings.Contains(answer, tt.want) || strings.Contains(answer, `"containers":`) != (tt.name == "reordered") {
				t.Errorf("want %s in %s", tt.want, answer)
			}
			if strings.Contains(answer, "planted-") {
				t.Errorf("a value is in the answer: %s", answer)
			}
			p.noSecrets("planted-")
		})
	}
}

func TestDefaultsOfPortMappingsAreNoChange(t *testing.T) {
	mappings := func(list string) string { return `[{"name":"api","portMappings":[` + list + `]}]` }
	const full = `{"containerPort":80,"hostPort":80,"protocol":"tcp"}`
	for _, tt := range []struct {
		name, mode, before, after string
		changed                   bool
	}{
		{"none written", "awsvpc", full, `{"containerPort":80}`, false},
		{"no protocol", "awsvpc", full, `{"containerPort":80,"hostPort":80}`, false},
		{"no host port", "awsvpc", full, `{"containerPort":80,"protocol":"tcp"}`, false},
		{"defaults only on the new side", "awsvpc", `{"containerPort":80,"hostPort":0,"protocol":null}`, full, false},
		{"a free host port", "bridge", `{"containerPort":80,"hostPort":0,"protocol":"tcp"}`, `{"containerPort":80}`, false},
		{"a fixed host port", "bridge", full, `{"containerPort":80,"hostPort":0,"protocol":"tcp"}`, true},
		{"another protocol", "awsvpc", full, `{"containerPort":80,"protocol":"udp"}`, true},
		{"another port", "awsvpc", full, `{"containerPort":81}`, true},
		{"one more port", "awsvpc", full, full + `,{"containerPort":81}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var rc ResourceChange
			rc.Change.Before = map[string]interface{}{"network_mode": tt.mode, "container_definitions": mappings(tt.before)}
			rc.Change.After = map[string]interface{}{"network_mode": tt.mode, "container_definitions": mappings(tt.after)}
			c := containersOf(rc)
			want := "[]"
			if tt.changed {
				want = `[{"name":"api","action":"changed","fields":["portMappings"]}]`
			}
			got, err := json.Marshal(c.Changes)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}
}

// The name of a setting is shown also when a secret is the same word. Every
// other name is masked.
func TestNamesOfSettingsAreNotSecrets(t *testing.T) {
	mask := newTextMask([]secretValue{{Name: "A", Value: "memory"}, {Name: "B", Value: "cpu"}, {Name: "C", Value: "healthCheck"}, {Name: "D", Value: "planted-field"}})
	same := func() *planNameChanges {
		return &planNameChanges{Added: []string{"memory"}, Removed: []string{"cpu"}, Changed: []string{"healthCheck"}}
	}
	c := &planContainers{Changes: []planContainerChange{{Name: "memory", Action: containerChanged, Environment: same(), Secrets: same(),
		Fields: []string{"cpu", "healthCheck", "memory", "planted-field", "unknownToECS"}}}}
	mask.containers(c)
	got, err := json.Marshal(c.Changes)
	if err != nil {
		t.Fatal(err)
	}
	const names = `{"added":["[REDACTED]"],"removed":["[REDACTED]"],"changed":["[REDACTED]"]}`
	want := `[{"name":"[REDACTED]","action":"changed","environment":` + names + `,"secrets":` + names +
		`,"fields":["cpu","healthCheck","memory","[REDACTED]","unknownToECS"]}]`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A container that alone is over the limit is counted, so the empty list does
// not say that nothing changes.
func TestContainerOverTheLimitIsCounted(t *testing.T) {
	var rc ResourceChange
	rc.Address = taskAddress
	rc.Change.After = map[string]interface{}{"container_definitions": `[{"name":"` + strings.Repeat("a", containerListChars) + `"}]`}
	rc.Change.Changed = []string{"container_definitions"}
	rc.Change.Containers = containersOf(rc)
	values := valuesOfPlan(TerraformPlanVisual{ResourceChanges: []ResourceChange{rc}}, []planChangeDetail{{Address: taskAddress}})
	text, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text), `"containers":[],"containers_total":1`) {
		t.Errorf("answer: %.300s", text)
	}
}

func TestLongListOfContainersIsCut(t *testing.T) {
	var rc ResourceChange
	rc.Address = taskAddress
	var list []map[string]string
	for i := range 1000 {
		list = append(list, map[string]string{"name": fmt.Sprintf("container-%04d", i)})
	}
	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	rc.Change.After = map[string]interface{}{"container_definitions": string(data)}
	rc.Change.Changed = []string{"container_definitions"}
	rc.Change.Containers = containersOf(rc)
	values := valuesOfPlan(TerraformPlanVisual{ResourceChanges: []ResourceChange{rc}}, []planChangeDetail{{Address: taskAddress}})
	a := values[0].Attributes[0]
	text, err := json.Marshal(a.Containers)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Containers) == 0 || len(text) > containerListChars || a.ContainersTotal != len(list) {
		t.Errorf("%d containers in %d characters, total %d", len(a.Containers), len(text), a.ContainersTotal)
	}
}
