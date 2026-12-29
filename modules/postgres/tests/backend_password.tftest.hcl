# The token of the password that the backend reads from SSM.
#
# Run: terraform -chdir=modules/postgres test

mock_provider "aws" {
  mock_resource "aws_ssm_parameter" {
    defaults = { version = 7 }
  }
}
mock_provider "random" {}

override_data {
  target = data.aws_vpc.selected
  values = { cidr_block = "10.42.0.0/16" }
}

variables {
  project    = "myapp"
  env        = "dev"
  vpc_id     = "vpc-00000000000000000"
  subnet_ids = ["subnet-aaa00000000000001", "subnet-aaa00000000000002"]
}

run "the_token_names_the_parameter_and_its_version" {
  command = apply

  assert {
    condition     = output.backend_password_token == "/dev/myapp/backend/pg_database_password@7"
    error_message = "The token must change with the version of the parameter under the backend's path."
  }
}
