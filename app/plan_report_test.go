package main

import (
	"encoding/json"
	"testing"
)

// The id is the only thing that tells which existing object an import takes
// over: the address and the attributes are those of the configuration.
func TestPlanReportHasTheIDOfAnImport(t *testing.T) {
	const doc = `{"resource_changes":[
		{"address":"aws_route53_zone.main","mode":"managed","type":"aws_route53_zone","name":"main",
			"change":{"actions":["no-op"],"before":{"id":"ZEXAMPLE"},"after":{"id":"ZEXAMPLE"},"importing":{"id":"ZEXAMPLE"}}},
		{"address":"aws_s3_bucket.data","mode":"managed","type":"aws_s3_bucket","name":"data",
			"change":{"actions":["update"],"before":{"tags":null},"after":{"tags":{"a":"b"}},"importing":{"id":"shop-data-dev"}}},
		{"address":"aws_s3_object.one","mode":"managed","type":"aws_s3_object","name":"one",
			"change":{"actions":["no-op"],"before":{},"after":{},"importing":{"identity":{"bucket":"shop-data-dev","key":"one"}}}},
		{"address":"aws_s3_bucket.logs","mode":"managed","type":"aws_s3_bucket","name":"logs",
			"change":{"actions":["create"],"before":null,"after":{"bucket":"shop-logs-dev"}}}]}`
	plan, err := decodePlan([]byte(doc), "plan.tfplan")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"aws_route53_zone.main": "ZEXAMPLE",
		"aws_s3_bucket.data":    "shop-data-dev",
		"aws_s3_object.one":     `{"identity":{"bucket":"shop-data-dev","key":"one"}}`,
		"aws_s3_bucket.logs":    "",
	}
	details := summarizePlan(plan).Details
	if len(details) != len(want) {
		t.Fatalf("details: %+v", details)
	}
	for _, d := range details {
		if id, known := want[d.Address]; !known || d.ImportID != id {
			t.Errorf("%s: import id %q, want %q", d.Address, d.ImportID, id)
		}
	}
	// plan_show answers with the same fields.
	data, err := json.Marshal(planShowResource{planChangeDetail: planChangeDetail{Address: "a", ImportID: "ZEXAMPLE"}})
	if err != nil {
		t.Fatal(err)
	}
	var shown map[string]any
	if err := json.Unmarshal(data, &shown); err != nil || shown["import_id"] != "ZEXAMPLE" {
		t.Errorf("plan_show: %s", data)
	}
}
