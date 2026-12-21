mock_provider "aws" {}
mock_provider "http" {}
mock_provider "null" {}
mock_provider "time" {}

variables {
  name                        = "test-nat"
  vpc_id                      = "vpc-12345678"
  availability_zones          = ["eu-south-2a", "eu-south-2b", "eu-south-2c"]
  public_subnets              = ["subnet-pub-a", "subnet-pub-b", "subnet-pub-c"]
  private_subnets             = ["subnet-priv-a", "subnet-priv-b", "subnet-priv-c"]
  private_route_table_ids     = ["rtb-a", "rtb-b", "rtb-c"]
  private_subnets_cidr_blocks = ["10.0.101.0/24", "10.0.102.0/24", "10.0.103.0/24"]
  instance_type               = "c8gn.medium"
  ami_id                      = "ami-0123456789abcdef0"
  build_lambda_locally        = true
}

run "empty_map_preserves_legacy_config_version" {
  command = plan

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium"
    error_message = "eu-south-2a should use default instance_type"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[1].instance_type == "c8gn.medium"
    error_message = "eu-south-2b should use default instance_type"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[2].instance_type == "c8gn.medium"
    error_message = "eu-south-2c should use default instance_type"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true")
    )
    error_message = "Empty instance_type_by_az must produce the exact legacy CONFIG_VERSION hash"
  }
}

run "per_az_override_sets_launch_template_and_updates_hash" {
  command = plan

  variables {
    instance_type_by_az = {
      "eu-south-2c" = "c7g.medium"
    }
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium"
    error_message = "eu-south-2a should fall back to instance_type"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[1].instance_type == "c8gn.medium"
    error_message = "eu-south-2b should fall back to instance_type"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[2].instance_type == "c7g.medium"
    error_message = "eu-south-2c should use its override from instance_type_by_az"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] !=
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true")
    )
    error_message = "Non-empty instance_type_by_az must change CONFIG_VERSION"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true,{\"eu-south-2c\":\"c7g.medium\"}")
    )
    error_message = "CONFIG_VERSION should include jsonencode(instance_type_by_az)"
  }
}

run "rejects_unknown_az_in_instance_type_by_az" {
  command = plan

  variables {
    instance_type_by_az = {
      "eu-south-2d" = "c7g.medium"
    }
  }

  expect_failures = [
    var.instance_type_by_az,
  ]
}

run "rejects_null_override_value" {
  command = plan

  variables {
    instance_type_by_az = {
      "eu-south-2c" = null
    }
  }

  expect_failures = [
    var.instance_type_by_az,
  ]
}

run "rejects_empty_override_value" {
  command = plan

  variables {
    instance_type_by_az = {
      "eu-south-2c" = "   "
    }
  }

  expect_failures = [
    var.instance_type_by_az,
  ]
}
