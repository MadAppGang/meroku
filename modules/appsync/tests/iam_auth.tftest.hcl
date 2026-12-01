# REQ-1, REQ-8
# The API's authorization providers under mock providers: no AWS account, no
# credentials. Every value is synthetic.
mock_provider "aws" {
  mock_data "aws_region" {
    defaults = { region = "us-east-1" }
  }
}
mock_provider "time" {}
mock_provider "null" {}
mock_provider "archive" {}

override_resource {
  target = aws_appsync_graphql_api.pubsub
  values = {
    id   = "EXAMPLEID"
    uris = { GRAPHQL = "https://appsync.example.com/graphql" }
  }
}

variables {
  project     = "myapp"
  env         = "dev"
  auth_mode   = "oidc"
  oidc_issuer = "https://idp.example.com"
}

run "no_additional_providers_by_default" {
  command = apply
  assert {
    condition     = aws_appsync_graphql_api.pubsub.authentication_type == "OPENID_CONNECT"
    error_message = "Additional providers must not replace the OIDC primary."
  }
  assert {
    condition     = length(aws_appsync_graphql_api.pubsub.additional_authentication_provider) == 0
    error_message = "With api_key_enabled and iam_auth_enabled unset, the API must carry no additional provider."
  }
}

run "api_key_only" {
  command = apply
  variables { api_key_enabled = true }
  override_resource {
    target = time_rotating.api_key
    values = { rfc3339 = "2026-01-01T00:00:00Z" }
  }
  assert {
    condition     = aws_appsync_graphql_api.pubsub.authentication_type == "OPENID_CONNECT"
    error_message = "Additional providers must not replace the OIDC primary."
  }
  assert {
    condition     = [for p in aws_appsync_graphql_api.pubsub.additional_authentication_provider : p.authentication_type] == ["API_KEY"]
    error_message = "api_key_enabled alone must attach exactly one API_KEY provider, as before this change."
  }
}

run "iam_only" {
  command = apply
  variables { iam_auth_enabled = true }
  assert {
    condition     = aws_appsync_graphql_api.pubsub.authentication_type == "OPENID_CONNECT"
    error_message = "Additional providers must not replace the OIDC primary."
  }
  assert {
    condition     = [for p in aws_appsync_graphql_api.pubsub.additional_authentication_provider : p.authentication_type] == ["AWS_IAM"]
    error_message = "iam_auth_enabled must attach exactly one AWS_IAM provider."
  }
}

run "api_key_and_iam" {
  command = apply
  variables {
    api_key_enabled  = true
    iam_auth_enabled = true
  }
  override_resource {
    target = time_rotating.api_key
    values = { rfc3339 = "2026-01-01T00:00:00Z" }
  }
  assert {
    condition     = aws_appsync_graphql_api.pubsub.authentication_type == "OPENID_CONNECT"
    error_message = "Additional providers must not replace the OIDC primary."
  }
  assert {
    condition     = [for p in aws_appsync_graphql_api.pubsub.additional_authentication_provider : p.authentication_type] == ["API_KEY", "AWS_IAM"]
    error_message = "Both providers, API_KEY first, so an env that already has a key sees only an appended block in its plan."
  }
}
