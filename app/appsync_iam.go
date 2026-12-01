package main

import "strings"

// appsyncIAMDocsPath is the module README section the warning links to.
const appsyncIAMDocsPath = "modules/appsync/README.md#aws_iam"

// appsyncIAMBundledSchemaWarning is the warning for an AppSync API that gets
// an AWS_IAM provider while it serves the bundled schema, which marks no field
// @aws_iam, so every SigV4 caller is refused.
//
// When AWS_IAM is the API's first additional type, the detail also names what
// existing callers lose: with an additional type attached, a field that
// carries directives accepts only the modes it names, and the bundled schema
// gives publishCustomerUpdate @aws_api_key only and CustomerUpdate
// @aws_api_key @aws_lambda. Those directives are restated here, so a change to
// modules/appsync/schema.graphql has to be carried into this text.
//
// The OIDC iss advisory sits in the same detail. On the custom-schema path,
// where this warning does not fire, the module README and
// docs/ENVIRONMENT_CONFIGURATION.md carry it.
//
// Each predicate uses isTruthy, the truthiness of the template's {{#if}}, so
// the warning fires exactly when env/main.hbs renders iam_auth_enabled = true
// without a schema_file: an empty list or map under schema still selects the
// bundled schema there, and a truthy non-bool enabled still turns AppSync on.
func appsyncIAMBundledSchemaWarning(envMap map[string]interface{}) (ConfigWarning, bool) {
	appsync, ok := yamlSubMap(envMap, "pubsub_appsync")
	if !ok {
		return ConfigWarning{}, false
	}
	if !isTruthy(appsync["enabled"]) ||
		!isTruthy(appsync["iam_auth_enabled"]) ||
		isTruthy(appsync["schema"]) {
		return ConfigWarning{}, false
	}

	var b strings.Builder
	b.WriteString("The bundled schema marks no field @aws_iam, so IAM callers get no field access:\n")
	b.WriteString("every SigV4 request is refused. Supply a custom schema (pubsub_appsync.schema: true,\n")
	b.WriteString("custom/appsync/schema.graphql) that marks the fields @aws_iam, or turn the key off.")

	if !appsyncAPIKeyOn(appsync["api_key_enabled"]) {
		mode := appsyncAuthModeOf(appsync)
		b.WriteString("\n\nIt can also change access for existing callers. With a second authorization type,\n")
		b.WriteString("a field that carries directives accepts only the modes it names, so " + mode + " callers\n")
		if mode == AppSyncAuthLambda {
			b.WriteString("cannot call publishCustomerUpdate (@aws_api_key only).")
		} else {
			b.WriteString("cannot call publishCustomerUpdate, getCustomerUpdate or\n")
			b.WriteString("subscribeToCustomerUpdates (CustomerUpdate is @aws_api_key @aws_lambda).")
		}
		if mode == AppSyncAuthOIDC {
			b.WriteString("\n\nAppSync also starts comparing each token's iss claim with oidc_issuer, so\n")
			b.WriteString("subscribers whose tokens carry a different iss are rejected from this deploy on.\n")
			b.WriteString("Check the iss your provider mints before enabling.")
		}
	}

	return ConfigWarning{
		Code:   warnCodeAppSyncIAMBundledSchema,
		Item:   envItem(),
		Title:  "pubsub_appsync.iam_auth_enabled is on but the bundled schema has no @aws_iam field",
		Detail: b.String(),
		Docs:   docsLink(appsyncIAMDocsPath),
	}, true
}

// appsyncAuthModeOf is the primary mode the template renders: auth_mode, or
// lambda when it is absent or not a string.
func appsyncAuthModeOf(appsync map[string]interface{}) string {
	if mode, ok := appsync["auth_mode"].(string); ok && mode != "" {
		return mode
	}
	return AppSyncAuthLambda
}

// appsyncAPIKeyOn mirrors how Terraform reads the rendered
// api_key_enabled = <value>: a bool, or a string Terraform converts to one.
// An API with a key is multi-mode already, so attaching AWS_IAM changes
// nothing for its existing callers.
func appsyncAPIKeyOn(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	default:
		return false
	}
}
