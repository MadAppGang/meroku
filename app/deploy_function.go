package main

import (
	"fmt"
	"strings"
)

// validateDeployFunctionConfigMap checks remove_deploy_function and, when it is
// true, refuses every setting that only the deploy function reads. It collects
// every problem and returns them together.
//
// It runs in preprocessEnvMap after filterDisabledItems, so a disabled service
// or task does not block the key.
func validateDeployFunctionConfigMap(envMap map[string]interface{}) error {
	raw, present := envMap["remove_deploy_function"]
	if !present || raw == nil {
		return nil
	}

	var problems []string
	if remove, isBool := raw.(bool); !isBool {
		problems = append(problems, fmt.Sprintf("remove_deploy_function is %v; it must be true or false", raw))
	} else if remove {
		problems = deployFunctionProblems(envMap)
	}

	if len(problems) > 0 {
		return fmt.Errorf("invalid deploy function settings:\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

// deployFunctionProblems lists the settings that need the deploy function.
func deployFunctionProblems(envMap map[string]interface{}) []string {
	var problems []string
	refuseTrue := func(path string, value interface{}) {
		if yamlTrue(value) {
			problems = append(problems, fmt.Sprintf(
				"%s is true, but it needs the deploy function, which remove_deploy_function: true leaves out. Set %s: false, or remove remove_deploy_function",
				path, path))
		}
	}

	refuseTrue("auto_deploy", envMap["auto_deploy"])
	refuseTrue("ecr_image_events", envMap["ecr_image_events"])

	workload, _ := yamlSubMap(envMap, "workload")
	refuseTrue("workload.backend_auto_deploy", workload["backend_auto_deploy"])
	// The value is a secret, so the message names only the key.
	if scalarText(workload["slack_webhook"]) != "" {
		problems = append(problems,
			"workload.slack_webhook is set, but only the deploy function sends messages to it, and remove_deploy_function: true leaves the function out. Remove workload.slack_webhook, or remove remove_deploy_function")
	}

	for _, list := range []string{"services", "scheduled_tasks"} {
		entries, _ := envMap[list].([]interface{})
		for i, raw := range entries {
			entry, ok := computeNodeMap(raw)
			if !ok {
				continue
			}
			name := computeStringField(entry, "name")
			if name == "" {
				name = fmt.Sprintf("#%d", i+1)
			}
			refuseTrue(fmt.Sprintf("%s[%s].auto_deploy", list, name), entry["auto_deploy"])
		}
	}

	return problems
}
