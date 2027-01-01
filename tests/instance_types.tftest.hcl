mock_provider "aws" {}
mock_provider "http" {}
mock_provider "null" {}
mock_provider "time" {}

override_resource {
  target          = aws_iam_role.nat_instance_role
  override_during = plan
  values = {
    arn = "arn:aws:iam::123456789012:role/test-nat-role"
  }
}

override_resource {
  target          = aws_cloudwatch_log_group.nat_zero_logs[0]
  override_during = plan
  values = {
    arn = "arn:aws:logs:eu-south-2:123456789012:log-group:/aws/lambda/test-nat-nat-zero"
  }
}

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

run "empty_instance_types_preserves_legacy_behavior" {
  command = plan

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium"
    error_message = "Launch template should use instance_type when instance_types is empty"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES_BY_AZ"] ==
      jsonencode({
        "eu-south-2a" = ["c8gn.medium"]
        "eu-south-2b" = ["c8gn.medium"]
        "eu-south-2c" = ["c8gn.medium"]
      })
    )
    error_message = "INSTANCE_TYPES_BY_AZ should fall back to [instance_type] per AZ"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true")
    )
    error_message = "Empty instance_types must preserve the exact legacy CONFIG_VERSION hash"
  }

  assert {
    condition = anytrue([
      for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
      contains(tolist(stmt.Action), "ec2:ModifyInstanceAttribute") &&
      try(stmt.Condition.StringEquals["ec2:ResourceTag/nat-zero:managed"], null) == "true"
      if can(tolist(stmt.Action))
    ])
    error_message = "Lambda IAM policy must allow ec2:ModifyInstanceAttribute scoped to nat-zero:managed=true"
  }

  assert {
    condition = (
      anytrue([
        for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
        can(tolist(stmt.Action)) && contains(tolist(stmt.Action), "ec2:CreateTags")
      ]) &&
      alltrue([
        for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
        toset(try(stmt.Condition.StringEquals["ec2:CreateAction"], [])) == toset(["RunInstances", "AllocateAddress"])
        if can(tolist(stmt.Action)) && contains(tolist(stmt.Action), "ec2:CreateTags")
      ])
    )
    error_message = "ec2:CreateTags must exist and be restricted by ec2:CreateAction to RunInstances and AllocateAddress"
  }
}

run "ordered_instance_types_supersedes_instance_type_and_updates_hash" {
  command = plan

  variables {
    instance_types = ["c8gn.medium", "c7g.medium", "t4g.small"]
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium"
    error_message = "Launch template should use first entry from instance_types"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[2].instance_type == "c8gn.medium"
    error_message = "All AZ launch templates should use first entry from instance_types"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES_BY_AZ"] ==
      jsonencode({
        "eu-south-2a" = ["c8gn.medium", "c7g.medium", "t4g.small"]
        "eu-south-2b" = ["c8gn.medium", "c7g.medium", "t4g.small"]
        "eu-south-2c" = ["c8gn.medium", "c7g.medium", "t4g.small"]
      })
    )
    error_message = "INSTANCE_TYPES_BY_AZ must pass ordered fallback list for every AZ"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true,[\"c8gn.medium\",\"c7g.medium\",\"t4g.small\"]")
    )
    error_message = "CONFIG_VERSION should include jsonencode(instance_types)"
  }
}

run "deduplicates_and_trims_instance_types" {
  command = plan

  variables {
    instance_type  = "t4g.nano"
    instance_types = [" c8gn.medium ", "c8gn.medium", "c7g.medium"]
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium"
    error_message = "Launch template should receive trimmed preferred instance type"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES_BY_AZ"] ==
      jsonencode({
        "eu-south-2a" = ["c8gn.medium", "c7g.medium"]
        "eu-south-2b" = ["c8gn.medium", "c7g.medium"]
        "eu-south-2c" = ["c8gn.medium", "c7g.medium"]
      })
    )
    error_message = "INSTANCE_TYPES_BY_AZ should trim and deduplicate entries while preserving order"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true,[\"c8gn.medium\",\"c7g.medium\"]")
    )
    error_message = "CONFIG_VERSION must hash normalized instance_types and ignore superseded instance_type"
  }
}

run "combines_instance_types_with_per_az_override" {
  command = plan

  variables {
    instance_types = ["c8gn.medium", "c7g.medium", "t4g.small"]
    instance_type_by_az = {
      "eu-south-2c" = "c7g.medium"
    }
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium"
    error_message = "eu-south-2a should prefer c8gn.medium"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[2].instance_type == "c7g.medium"
    error_message = "eu-south-2c should prefer its instance_type_by_az override"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES_BY_AZ"] ==
      jsonencode({
        "eu-south-2a" = ["c8gn.medium", "c7g.medium", "t4g.small"]
        "eu-south-2b" = ["c8gn.medium", "c7g.medium", "t4g.small"]
        "eu-south-2c" = ["c7g.medium", "c8gn.medium", "t4g.small"]
      })
    )
    error_message = "Per-AZ override should be placed first ahead of fallback types"
  }
}

run "rejects_null_entry_in_instance_types" {
  command = plan

  variables {
    instance_types = ["c8gn.medium", null]
  }

  expect_failures = [
    var.instance_types,
  ]
}

run "rejects_blank_entry_in_instance_types" {
  command = plan

  variables {
    instance_types = ["c8gn.medium", "   "]
  }

  expect_failures = [
    var.instance_types,
  ]
}
