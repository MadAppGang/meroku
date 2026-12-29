package main

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
)

// planAction is what a plan does to one object.
type planAction string

const (
	planNone    planAction = "" // no-op, or the read of a data source
	planCreate  planAction = "create"
	planUpdate  planAction = "update"
	planReplace planAction = "replace"
	planDelete  planAction = "delete"
	planImport  planAction = "import"
	planForget  planAction = "forget"
	planMove    planAction = "moved"
	// planOther is a combination this version of meroku does not know.
	planOther planAction = "other"
)

// classifyActions maps the action list of a planned change to one action.
//
// Terraform has no "replace" action: a replacement is ["delete", "create"], or
// ["create", "delete"] for a resource with create_before_destroy.
func classifyActions(actions []string) planAction {
	switch strings.Join(actions, ",") {
	case "", "no-op", "read":
		return planNone
	case "create":
		return planCreate
	case "update":
		return planUpdate
	case "delete":
		return planDelete
	case "forget":
		return planForget
	case "delete,create", "create,delete":
		return planReplace
	}
	return planOther
}

// planChangeLists lists every address of a plan by what happens to it. An address
// is in two lists when two things happen to it, such as a move and an update.
type planChangeLists struct {
	Create  []string `json:"create"`
	Update  []string `json:"update"`
	Replace []string `json:"replace"`
	Delete  []string `json:"delete"`
	Import  []string `json:"import"`
	Forget  []string `json:"forget"`
	// Outputs are names of root outputs whose value changes.
	Outputs []string `json:"outputs"`
	Moved   []string `json:"moved"`
	// Drift are objects that were changed outside Terraform.
	Drift []string `json:"drift"`
	Other []string `json:"other,omitempty"`
}

type planCounts struct {
	Create  int `json:"create"`
	Update  int `json:"update"`
	Replace int `json:"replace"`
	Delete  int `json:"delete"`
	Import  int `json:"import"`
	Forget  int `json:"forget"`
	Outputs int `json:"outputs"`
	Moved   int `json:"moved"`
	Drift   int `json:"drift"`
	Other   int `json:"other,omitempty"`
}

// planChangeDetail explains one change.
type planChangeDetail struct {
	Address string     `json:"address"`
	Action  planAction `json:"action"`
	// Changed are the top-level attributes an update or a replacement changes.
	Changed         []string `json:"changed,omitempty"`
	PreviousAddress string   `json:"previous_address,omitempty"`
	// Reason is Terraform's action_reason; ReplaceBecause are the attributes
	// that force the replacement.
	Reason         string   `json:"reason,omitempty"`
	ReplaceBecause []string `json:"replace_because,omitempty"`
}

// planReport is the complete summary of a plan. It holds no values.
type planReport struct {
	Counts  planCounts      `json:"counts"`
	Changes planChangeLists `json:"changes"`
	// Details has one entry for each change of a resource; the ones that
	// destroy or release something come first.
	Details []planChangeDetail `json:"details"`
	// NeedsConfirm is set when an object is replaced, deleted or released from
	// the state.
	NeedsConfirm bool `json:"needs_confirm"`
	// Empty is set when applying the plan would change nothing, outputs and
	// the state included.
	Empty bool `json:"empty"`
}

// summarizePlan reports every change of p. A plan from readPlan names changed
// attributes also when their values are sensitive.
func summarizePlan(p TerraformPlanVisual) planReport {
	r := planReport{
		Changes: planChangeLists{
			Create: []string{}, Update: []string{}, Replace: []string{}, Delete: []string{}, Import: []string{},
			Forget: []string{}, Outputs: []string{}, Moved: []string{}, Drift: []string{},
		},
		Details: []planChangeDetail{},
	}
	c := &r.Changes

	for _, rc := range p.ResourceChanges {
		address := planAddress(rc)
		action := classifyActions(rc.Change.Actions)
		switch action {
		case planCreate:
			c.Create = append(c.Create, address)
		case planUpdate:
			c.Update = append(c.Update, address)
		case planReplace:
			c.Replace = append(c.Replace, address)
		case planDelete:
			c.Delete = append(c.Delete, address)
		case planForget:
			c.Forget = append(c.Forget, address)
		case planOther:
			c.Other = append(c.Other, address)
		}
		moved := rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address
		if moved {
			c.Moved = append(c.Moved, address)
		}
		imported := rc.Change.Importing != nil
		if imported {
			c.Import = append(c.Import, address)
		}

		switch {
		case action != planNone:
		case imported:
			action = planImport
		case moved:
			action = planMove
		default:
			continue
		}
		d := planChangeDetail{Address: address, Action: action, Reason: rc.ActionReason}
		if moved {
			d.PreviousAddress = rc.PreviousAddress
		}
		if action == planUpdate || action == planReplace || action == planOther {
			d.Changed = rc.Change.Changed
			if d.Changed == nil {
				d.Changed = changedAttributes(rc)
			}
		}
		for _, path := range rc.Change.ReplacePaths {
			d.ReplaceBecause = append(d.ReplaceBecause, attributePath(path))
		}
		r.Details = append(r.Details, d)
	}
	for _, rc := range p.ResourceDrift {
		if classifyActions(rc.Change.Actions) != planNone {
			c.Drift = append(c.Drift, planAddress(rc))
		}
	}
	for name, change := range p.OutputChanges {
		if classifyActions(change.Actions) != planNone {
			c.Outputs = append(c.Outputs, name)
		}
	}
	sort.Strings(c.Outputs)

	slices.SortStableFunc(r.Details, func(a, b planChangeDetail) int {
		return detailRank(a.Action) - detailRank(b.Action)
	})
	r.Counts = planCounts{
		Create: len(c.Create), Update: len(c.Update), Replace: len(c.Replace), Delete: len(c.Delete), Import: len(c.Import),
		Forget: len(c.Forget), Outputs: len(c.Outputs), Moved: len(c.Moved), Drift: len(c.Drift), Other: len(c.Other),
	}
	r.NeedsConfirm = len(c.Replace)+len(c.Delete)+len(c.Forget)+len(c.Other) > 0
	if p.Applyable != nil {
		r.Empty = !*p.Applyable
	} else {
		// An older Terraform does not say.
		r.Empty = len(r.Details) == 0 && len(c.Outputs) == 0
	}
	return r
}

func detailRank(a planAction) int {
	switch a {
	case planReplace:
		return 0
	case planDelete:
		return 1
	case planForget, planOther:
		return 2
	}
	return 3
}

// planAddress is the address as Terraform prints it. An object left over from
// a replacement shares the address of its successor, so its key is added.
func planAddress(rc ResourceChange) string {
	if rc.Deposed != "" {
		return fmt.Sprintf("%s (deposed object %s)", rc.Address, rc.Deposed)
	}
	return rc.Address
}

// changedAttributes are the names of the top-level attributes that differ, or
// whose new value is known only after the apply.
func changedAttributes(rc ResourceChange) []string {
	names := map[string]bool{}
	for k, v := range rc.Change.Before {
		if after, ok := rc.Change.After[k]; !ok && v != nil || ok && !reflect.DeepEqual(v, after) {
			names[k] = true
		}
	}
	for k, v := range rc.Change.After {
		if _, ok := rc.Change.Before[k]; !ok && v != nil {
			names[k] = true
		}
	}
	for k, v := range rc.Change.AfterUnknown {
		if hasTrue(v) {
			names[k] = true
		}
	}
	out := make([]string, 0, len(names))
	for k := range names {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// hasTrue reports a true anywhere in a mask of the shape Terraform uses for
// unknown values.
func hasTrue(mask interface{}) bool {
	switch m := mask.(type) {
	case bool:
		return m
	case map[string]interface{}:
		for _, v := range m {
			if hasTrue(v) {
				return true
			}
		}
	case []interface{}:
		return slices.ContainsFunc(m, hasTrue)
	}
	return false
}

// attributePath writes a path of the plan JSON the way it is written in HCL:
// block[0].name.
func attributePath(path []interface{}) string {
	var b strings.Builder
	for _, step := range path {
		switch s := step.(type) {
		case string:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(s)
		default:
			fmt.Fprintf(&b, "[%v]", s)
		}
	}
	return b.String()
}
