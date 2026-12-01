package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const logRetentionDocsPath = "ai_docs/LOG_RETENTION.md"

// cloudWatchRetentionDays lists, ascending, the retention periods in days that
// CloudWatch Logs accepts for a log group. The hashicorp/aws provider also
// accepts 0, its spelling of "never expire", which is not offered here.
var cloudWatchRetentionDays = []int{1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400,
	545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653}

// validateLogRetentionMap refuses a log retention key whose value CloudWatch
// Logs would not accept. The keys are the environment-wide log_retention_days
// and the per-workload overrides: workload.backend_log_retention_days and
// log_retention_days on each services, scheduled_tasks and
// event_processor_tasks entry. The template renders a value as written, so a
// wrong one would otherwise fail only at terraform plan.
//
// Disabled entries are checked too: the value is still in the file. An absent
// or null key is valid.
func validateLogRetentionMap(envMap map[string]interface{}) error {
	if err := logRetentionKey("log_retention_days", envMap["log_retention_days"]); err != nil {
		return err
	}

	if workload, ok := yamlSubMap(envMap, "workload"); ok {
		if workload["log_retention_days"] != nil {
			return fmt.Errorf("workload.log_retention_days is not a known setting; the backend's log retention is "+
				"workload.backend_log_retention_days, and the environment-wide key is log_retention_days at the top level.\n\n"+
				"See %s.", logRetentionDocsPath)
		}
		if err := logRetentionKey("workload.backend_log_retention_days", workload["backend_log_retention_days"]); err != nil {
			return err
		}
	}

	for _, list := range []string{"services", "scheduled_tasks", "event_processor_tasks"} {
		for _, item := range computeMapList(envMap, list) {
			key := fmt.Sprintf("%s[%q].log_retention_days", list, computeStringField(item, "name"))
			if err := logRetentionKey(key, item["log_retention_days"]); err != nil {
				return err
			}
		}
	}
	return nil
}

// logRetentionKey checks one value: absent (nil), or a YAML integer in
// cloudWatchRetentionDays. A float, a quoted number or a boolean is refused,
// because the template would render it as written.
func logRetentionKey(key string, value interface{}) error {
	if value == nil {
		return nil
	}

	var days int64
	switch n := value.(type) {
	case int:
		days = int64(n)
	case int64:
		days = n
	case uint64:
		// Only a value above the int64 range decodes as uint64; none is valid.
		return logRetentionOutOfSet(key, strconv.FormatUint(n, 10))
	default:
		return fmt.Errorf("%s must be a whole number of days, got %#v (%T); write it unquoted. "+
			"The retention periods CloudWatch Logs accepts, in days: %s.\n\nSee %s.",
			key, value, value, logRetentionDaysList(), logRetentionDocsPath)
	}

	if !slices.ContainsFunc(cloudWatchRetentionDays, func(d int) bool { return int64(d) == days }) {
		return logRetentionOutOfSet(key, strconv.FormatInt(days, 10))
	}
	return nil
}

// logRetentionOutOfSet is the error for a whole number outside
// cloudWatchRetentionDays.
func logRetentionOutOfSet(key, days string) error {
	return fmt.Errorf("%s is %s; it must be one of the retention periods CloudWatch Logs accepts, in days: %s.\n\nSee %s.",
		key, days, logRetentionDaysList(), logRetentionDocsPath)
}

// logRetentionDaysList is cloudWatchRetentionDays joined with ", ".
func logRetentionDaysList() string {
	parts := make([]string, len(cloudWatchRetentionDays))
	for i, d := range cloudWatchRetentionDays {
		parts[i] = strconv.Itoa(d)
	}
	return strings.Join(parts, ", ")
}
