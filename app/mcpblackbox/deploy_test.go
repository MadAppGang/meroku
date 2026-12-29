package mcpblackbox

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"madappgang.com/meroku/testdata/mcp/lab"
)

const (
	filesAddress = "aws_s3_bucket.files"
	oldAddress   = "aws_s3_bucket.old"
)

func filesBucket(name string) lab.Resource {
	return lab.Resource{Address: filesAddress, Values: Args{"bucket": name}, ForceNew: []string{"bucket"}}
}

func oldBucket() lab.Resource {
	return lab.Resource{Address: oldAddress, Values: Args{"bucket": "shop-old"}}
}

func planAction(t *testing.T, plan Args, action string, addresses ...string) {
	t.Helper()
	equal(t, "counts."+action, fieldAt(t, plan, "counts", action), float64(len(addresses)))
	got := array(t, fieldAt(t, plan, "changes", action))
	equal(t, action+" address count", len(got), len(addresses))
	for _, address := range addresses {
		if !slices.Contains(got, any(address)) {
			t.Errorf("%s addresses %v do not include %s", action, got, address)
		}
	}
}

// REQ-6, REQ-7, REQ-9, REQ-15, REQ-16: dry planning, state bootstrap, saved plan
// across a process restart, exactly one apply, and convergence.
func TestReadOnlyPlanSurvivesServerRestartAndCanBeDeployedOnlyOnce(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files")}})
	beforeYAML := w.Read("dev.yaml")
	equal(t, "migration_pending", w.OK("config_get", Args{"env": "dev"})["migration_pending"], false)

	before := snapshot(t, w)
	backend := makePlan(t, w, "dev", false)
	equal(t, "bootstrap stage", backend["stage"], "state_backend")
	equal(t, "bootstrap more_stages", backend["more_stages"], true)
	equal(t, "bootstrap needs_confirm", backend["needs_confirm"], false)
	entry(t, backend["items"], "name", fixtureBucket("dev"))
	cloudUnchanged(t, w, before)
	sameYAML(t, w, "dev.yaml", beforeYAML)
	applyPlan(t, w, backend, false)
	before = snapshot(t, w)
	if _, ok := before[fixtureBucket("dev")+"/"]; !ok {
		t.Fatal("bootstrap deploy did not create the state bucket")
	}

	plan := makePlan(t, w, "dev", false)
	equal(t, "stage", plan["stage"], "main")
	equal(t, "empty", plan["empty"], false)
	equal(t, "needs_confirm", plan["needs_confirm"], false)
	planAction(t, plan, "create", filesAddress)
	id := nonempty(t, plan, "plan_id")

	page := w.OK("plan_show", Args{"plan_id": id})
	equal(t, "total details", page["total"], float64(1))
	equal(t, "shown action", entry(t, page["details"], "address", filesAddress)["action"], "create")
	field := w.OK("plan_show", Args{"plan_id": id, "address": filesAddress})
	equal(t, "planned bucket", entry(t, field["attributes"], "name", "bucket")["after"], "shop-files")
	w.Refused("unknown_address", "plan_show", Args{"plan_id": id, "address": "aws_s3_bucket.not_in_plan"})
	w.Refused("plan_not_found", "deploy", Args{"plan_id": plan["run_id"]})
	w.Refused("wrong_plan_kind", "destroy", Args{"plan_id": id, "confirm": true})
	cloudUnchanged(t, w, before)
	sameYAML(t, w, "dev.yaml", beforeYAML)

	w.StopServer()
	w.StartServer()
	latest := w.OK("run_status", Args{"env": "dev"})
	equal(t, "persisted plan", latest["plan_id"], id)
	applied := applyPlan(t, w, plan, false)
	equal(t, "created count", fieldAt(t, applied, "applied", "created"), float64(1))
	afterApply := snapshot(t, w)
	if _, ok := afterApply[fixtureBucket("dev")+"/"+fixtureState]; !ok {
		t.Fatal("deploy did not save synthetic state")
	}
	status := w.OK("env_status", Args{"env": "dev"})
	equal(t, "deployment state", fieldAt(t, status, "deployed", "state"), "deployed")
	nonempty(t, object(t, status["deployed"]), "terraform_version")

	w.Refused("plan_used", "deploy", Args{"plan_id": id})
	kept := w.OK("plan_show", Args{"plan_id": id, "address": filesAddress})
	equal(t, "retained plan action", kept["action"], "create")
	empty := makePlan(t, w, "dev", false)
	equal(t, "next plan empty", empty["empty"], true)
	applyPlan(t, w, empty, false)
	cloudUnchanged(t, w, afterApply)
	sameYAML(t, w, "dev.yaml", beforeYAML)

	updated := filesBucket("shop-files")
	updated.Values["tags"] = Args{"owner": "example"}
	setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{updated}})
	update := makePlan(t, w, "dev", false)
	planAction(t, update, "update", filesAddress)
	equal(t, "in-place update needs no confirmation", update["needs_confirm"], false)
	details := w.OK("plan_show", Args{"plan_id": update["plan_id"], "address": filesAddress})
	equal(t, "updated tag", fieldAt(t, entry(t, details["attributes"], "name", "tags"), "after", "owner"), "example")
	cloudUnchanged(t, w, afterApply)
}

// REQ-6, REQ-18: summaries keep all addresses even when detail pages have a hard cap.
func TestPlanSummaryKeepsAllAddressesAndPlanShowPaginatesDetails(t *testing.T) {
	t.Parallel()
	w := seededWorld(t, "dev", false)
	seedBucket(t, w, "dev")
	var resources []lab.Resource
	var addresses []string
	for i := range 201 {
		address := fmt.Sprintf("aws_s3_bucket.example_%03d", i)
		addresses = append(addresses, address)
		resources = append(resources, lab.Resource{Address: address, Values: Args{"bucket": fmt.Sprintf("shop-example-%03d", i)}})
	}
	setTerraform(t, w, lab.Terraform{Resources: resources})
	plan := makePlan(t, w, "dev", false)
	planAction(t, plan, "create", addresses...)
	equal(t, "summary detail count", len(array(t, plan["details"])), 200)
	equal(t, "omitted detail count", plan["details_omitted"], float64(1))

	for _, offset := range []int{0, 200} {
		page := w.OK("plan_show", Args{"plan_id": plan["plan_id"], "offset": offset})
		equal(t, "total details", page["total"], float64(len(addresses)))
		details := array(t, page["details"])
		equal(t, "page length", len(details), min(200, len(addresses)-offset))
		for _, v := range details {
			detail := object(t, v)
			equal(t, "detail action", detail["action"], "create")
			address := nonempty(t, detail, "address")
			i := slices.Index(addresses, address)
			if i < 0 {
				t.Fatalf("unexpected or duplicate paged address %q", address)
			}
			addresses[i] = ""
		}
	}
}

// REQ-6, REQ-7, REQ-8: separate replacement and deletion addresses are named in the
// refusal, in both production and development; only an approved destroy changes state.
func TestDestructiveChangesNeedConfirmationInDevelopmentAndProduction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		env  string
		prod bool
	}{{"dev", false}, {"prod", true}} {
		t.Run(tc.env, func(t *testing.T) {
			t.Parallel()
			w := seededWorld(t, tc.env, tc.prod)
			seedBucket(t, w, tc.env)
			setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files"), oldBucket()}})
			beforeYAML := w.Read(tc.env + ".yaml")
			initial := makePlan(t, w, tc.env, false)
			equal(t, "initial needs_confirm", initial["needs_confirm"], false)
			applyPlan(t, w, initial, false)

			before := snapshot(t, w)
			setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files-new")}})
			plan := makePlan(t, w, tc.env, false)
			equal(t, "needs_confirm", plan["needs_confirm"], true)
			planAction(t, plan, "replace", filesAddress)
			planAction(t, plan, "delete", oldAddress)
			replacement := entry(t, plan["details"], "address", filesAddress)
			equal(t, "replacement action", replacement["action"], "replace")
			if !slices.Contains(array(t, replacement["replace_because"]), any("bucket")) {
				t.Errorf("replacement did not name the changed bucket attribute: %v", replacement)
			}
			reason := w.Refused("confirmation_required", "deploy", Args{"plan_id": plan["plan_id"], "wait_seconds": 20})
			equal(t, "refusal replacement", entry(t, reason.Details["resources"], "address", filesAddress)["action"], "replace")
			equal(t, "refusal deletion", entry(t, reason.Details["resources"], "address", oldAddress)["action"], "delete")
			cloudUnchanged(t, w, before)
			applyPlan(t, w, plan, true)

			beforeDestroy := snapshot(t, w)
			destroy := makePlan(t, w, tc.env, true)
			equal(t, "destroy flag", destroy["destroy"], true)
			equal(t, "destroy needs_confirm", destroy["needs_confirm"], true)
			planAction(t, destroy, "delete", filesAddress)
			w.Refused("wrong_plan_kind", "deploy", Args{"plan_id": destroy["plan_id"], "confirm": true})
			reason = w.Refused("confirmation_required", "destroy", Args{"plan_id": destroy["plan_id"], "confirm": false, "wait_seconds": 20})
			equal(t, "destroy refusal deletion", entry(t, reason.Details["resources"], "address", filesAddress)["action"], "delete")
			cloudUnchanged(t, w, beforeDestroy)
			applied := applyPlan(t, w, destroy, true)
			equal(t, "destroyed count", fieldAt(t, applied, "applied", "deleted"), float64(1))
			sameYAML(t, w, tc.env+".yaml", beforeYAML)
			postDestroy := snapshot(t, w)
			if _, exists := postDestroy[fixtureBucket(tc.env)+"/"]; !exists {
				t.Fatal("destroy removed the state bucket")
			}
			state := decodeObject(t, postDestroy[fixtureBucket(tc.env)+"/"+fixtureState])
			equal(t, "state resources remaining after destroy", len(array(t, state["resources"])), 0)
		})
	}
}

func decodeObject(t *testing.T, data string) Args {
	t.Helper()
	var out Args
	must(t, json.Unmarshal([]byte(data), &out))
	return out
}

// REQ-7: isolate each stale reason and verify refusal before the next backend mutation.
func TestRefusesPlansMadeStaleByEachInput(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"yaml", "generated", "infrastructure", "state"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := seededWorld(t, "dev", false)
			seedBucket(t, w, "dev")
			setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files")}})
			applyPlan(t, w, makePlan(t, w, "dev", false), false)
			setTerraform(t, w, lab.Terraform{Resources: []lab.Resource{filesBucket("shop-files"), oldBucket()}})
			plan := makePlan(t, w, "dev", false)
			planAction(t, plan, "create", oldAddress)

			switch kind {
			case "yaml":
				w.Write("dev.yaml", w.Read("dev.yaml")+"log_retention_days: 14\n")
			case "generated":
				file := "env/dev/main.tf"
				w.Write(file, w.Read(file)+"\n# Synthetic edit after the preview\n")
			case "infrastructure":
				w.Write("infrastructure/modules/vpc/qa_stale.tf", "# Synthetic edit after the preview\n")
			case "state":
				stateName := fixtureBucket("dev") + "/" + fixtureState
				state := decodeObject(t, snapshot(t, w)[stateName])
				serial, ok := state["serial"].(float64)
				if !ok {
					t.Fatal("synthetic state has no serial")
				}
				state["serial"] = serial + 1
				must(t, os.WriteFile(filepath.Join(w.Cloud.Dir, stateName), []byte(jsonText(t, state)), 0o600))
			}
			before := snapshot(t, w)
			refusal := w.Refused("plan_stale", "deploy", Args{"plan_id": plan["plan_id"], "wait_seconds": 20})
			if !slices.Contains(array(t, refusal.Details["changed"]), any(kind)) {
				t.Fatalf("stale details did not name %s: %+v", kind, refusal.Details)
			}
			cloudUnchanged(t, w, before)
		})
	}
}
