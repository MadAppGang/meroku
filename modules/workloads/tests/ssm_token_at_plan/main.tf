# Test helper for ssm_dependencies.tftest.hcl.
#
# Calls the workloads module the way env/main.hbs does when another module
# writes a parameter under the backend's SSM path. terraform_data stands in for
# that parameter: like a parameter's version, its output is unknown at plan
# while its input changes, and known otherwise.
#
# Synthetic values only; this repository is public.

variable "password" {
  type = string
}

resource "terraform_data" "parameter" {
  input = var.password
}

module "workloads" {
  source = "../.."

  project          = "acme"
  env              = "dev"
  vpc_id           = "vpc-00000000000000000"
  subnet_ids       = ["subnet-00000000000000001", "subnet-00000000000000002"]
  private_dns_name = "acme.internal"
  api_domain       = "api.example.com"
  github_subjects  = ["repo:acme/acme:ref:refs/heads/main"]

  # Without autoscaling an apply calls the AWS CLI, also with mock providers.
  backend_autoscaling_enabled = true

  ssm_dependencies = {
    backend = "/dev/acme/backend/pg_database_password@${terraform_data.parameter.output}"
  }
}
