# The name of the first database, when db_name is empty: the project name, with
# an underscore for every hyphen.
#
# Run: terraform -chdir=modules/postgres test

mock_provider "aws" {}
mock_provider "random" {}

override_data {
  target = data.aws_vpc.selected
  values = { cidr_block = "10.42.0.0/16" }
}

variables {
  env        = "dev"
  vpc_id     = "vpc-00000000000000000"
  subnet_ids = ["subnet-aaa00000000000001", "subnet-aaa00000000000002"]
}

run "a_name_without_hyphens_is_kept" {
  command = plan

  variables {
    project = "myshop2"
  }

  assert {
    condition     = aws_db_instance.database[0].db_name == "myshop2"
    error_message = "A project name AWS accepts must stay as it is: another name replaces the database."
  }
}

run "a_hyphen_becomes_an_underscore" {
  command = plan

  variables {
    project = "my-shop"
    aurora  = true
  }

  assert {
    condition     = aws_rds_cluster.aurora[0].database_name == "my_shop"
    error_message = "AWS refuses a hyphen in a database name."
  }

  assert {
    condition     = output.db_name == "my_shop"
    error_message = "The workloads must get the name the database has."
  }
}

run "an_explicit_name_wins" {
  command = plan

  variables {
    project = "my-shop"
    db_name = "orders"
  }

  assert {
    condition     = aws_db_instance.database[0].db_name == "orders"
    error_message = "postgres.dbname is used as written."
  }
}
