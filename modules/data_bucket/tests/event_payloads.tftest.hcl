# Event consumers read offloaded event payloads, <bucket>/*/events/*, and nothing
# more; workloads that consume no events get no such statement.
mock_provider "aws" {}

override_data {
  target = data.aws_caller_identity.current
  values = { account_id = "000000000000" }
}

variables {
  project             = "myapp"
  env                 = "dev"
  backend_bucket_name = "myapp-backend-dev"
  backend_bucket_arn  = "arn:aws:s3:::myapp-backend-dev"
  workloads = {
    backend  = { task_role_name = "myapp_backend_task_dev" }
    api      = { task_role_name = "myapp_service_api_task_dev" }
    reporter = { task_role_name = "myapp_service_reporter_task_dev" }
  }
}

override_resource {
  target = aws_s3_bucket.data
  values = {
    arn = "arn:aws:s3:::myapp-data-dev-000000000000"
    id  = "myapp-data-dev-000000000000"
  }
}

run "no_consumers_no_event_statement" {
  command = apply

  assert {
    condition = alltrue([
      for policy in values(output.policies) : !anytrue([
        for st in jsondecode(policy).Statement : st.Sid == "EventPayloadRead"
      ])
    ])
    error_message = "Without event consumers no workload may read event payloads."
  }
}

run "consumers_read_every_events_folder_only" {
  command = apply

  variables {
    event_consumers = ["api", "backend"]
  }

  assert {
    condition = alltrue([
      for w in ["api", "backend"] : toset(flatten([
        for st in jsondecode(output.policies[w]).Statement : [
          for a in try(tolist(st.Action), [tostring(st.Action)]) : [
            for r in try(tolist(st.Resource), [tostring(st.Resource)]) : "${st.Effect}|${a}|${r}|${try(jsonencode(st.Condition), "")}"
          ]
        ] if st.Sid == "EventPayloadRead"
        ])) == toset([
        "Allow|s3:GetObject|arn:aws:s3:::myapp-data-dev-000000000000/*/events/*|"
      ])
    ])
    error_message = "A consumer gets exactly one EventPayloadRead grant: s3:GetObject on <bucket>/*/events/*, no condition."
  }

  assert {
    condition = !anytrue([
      for st in jsondecode(output.policies["reporter"]).Statement : st.Sid == "EventPayloadRead"
    ])
    error_message = "A workload that consumes no events must not read event payloads."
  }

  assert {
    condition = alltrue([
      for st in jsondecode(output.policies["api"]).Statement : st.Sid != "EventPayloadRead" || !anytrue([
        for a in try(tolist(st.Action), [tostring(st.Action)]) : a != "s3:GetObject"
      ])
    ])
    error_message = "The event payload grant is read only."
  }
}

run "consumer_policy_is_otherwise_unchanged" {
  command = apply

  variables {
    event_consumers = ["api"]
  }

  assert {
    condition = [
      for st in jsondecode(output.policies["api"]).Statement : st.Sid if st.Sid != "EventPayloadRead"
      ] == [
      "DataBucketReadWrite", "DataBucketList", "BackendBucketObjects", "BackendBucketList"
    ]
    error_message = "Adding the event payload statement must leave the consumer's other statements as they were."
  }

  assert {
    condition     = aws_iam_role_policy.workload["api"].role == "myapp_service_api_task_dev"
    error_message = "The grant is on the consumer's task role."
  }
}
