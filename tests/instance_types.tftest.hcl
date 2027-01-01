mock_provider "aws" {}
mock_provider "http" {}
mock_provider "null" {}
mock_provider "time" {}

override_data {
  target = data.aws_caller_identity.current
  values = {
    account_id = "123456789012"
  }
}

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

override_resource {
  target          = aws_network_interface.nat_private_network_interface[0]
  override_during = plan
  values          = { id = "eni-priv-a0" }
}

override_resource {
  target          = aws_network_interface.nat_private_network_interface[1]
  override_during = plan
  values          = { id = "eni-priv-a1" }
}

override_resource {
  target          = aws_network_interface.nat_private_network_interface[2]
  override_during = plan
  values          = { id = "eni-priv-a2" }
}

override_resource {
  target          = aws_network_interface.nat_private_network_interface_b[0]
  override_during = plan
  values          = { id = "eni-priv-b0" }
}

override_resource {
  target          = aws_network_interface.nat_private_network_interface_b[1]
  override_during = plan
  values          = { id = "eni-priv-b1" }
}

override_resource {
  target          = aws_network_interface.nat_private_network_interface_b[2]
  override_during = plan
  values          = { id = "eni-priv-b2" }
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
    condition     = aws_launch_template.nat_launch_template_b[0].instance_type == "c8gn.medium"
    error_message = "Slot-b launch template should use instance_type when instance_types is empty"
  }

  assert {
    condition     = aws_lambda_function.nat_zero.environment[0].variables["DEFAULT_INSTANCE_TYPE"] == "c8gn.medium"
    error_message = "DEFAULT_INSTANCE_TYPE should pass the legacy default type for empty-list validation"
  }

  assert {
    condition     = aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES"] == ""
    error_message = "INSTANCE_TYPES should be empty when instance_types is unset"
  }

  assert {
    condition     = aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPE_BY_AZ"] == "{}"
    error_message = "INSTANCE_TYPE_BY_AZ should be empty JSON object when instance_type_by_az is unset"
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
      contains(try(tolist(stmt.Action), [tostring(stmt.Action)], []), "ec2:ModifyInstanceAttribute") &&
      try(stmt.Condition.StringEquals["ec2:ResourceTag/nat-zero:managed"], null) == "true"
    ])
    error_message = "Lambda IAM policy must allow ec2:ModifyInstanceAttribute scoped to nat-zero:managed=true"
  }

  assert {
    condition = (
      anytrue([
        for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
        contains(try(tolist(stmt.Action), [tostring(stmt.Action)], []), "ec2:CreateTags")
      ]) &&
      alltrue([
        for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
        toset(try(tolist(stmt.Condition.StringEquals["ec2:CreateAction"]), [tostring(stmt.Condition.StringEquals["ec2:CreateAction"])], [])) == toset(["RunInstances", "AllocateAddress"])
        if contains(try(tolist(stmt.Action), [tostring(stmt.Action)], []), "ec2:CreateTags")
      ])
    )
    error_message = "ec2:CreateTags must exist and be restricted by ec2:CreateAction to RunInstances and AllocateAddress"
  }

  assert {
    condition = anytrue([
      for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
      contains(try(tolist(stmt.Action), [tostring(stmt.Action)], []), "lambda:InvokeFunction") &&
      stmt.Resource == "arn:*:lambda:*:123456789012:function:test-nat-nat-zero"
    ])
    error_message = "Lambda IAM policy must allow scoped self-invoke for async sweep queueing"
  }

  assert {
    condition = (
      aws_lambda_invocation.route_reconcile.input ==
      jsonencode({
        action                = "sweep"
        always_on_azs         = []
        async                 = true
        config_version        = aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"]
        default_instance_type = "c8gn.medium"
        instance_type_by_az   = {}
        instance_types        = []
        private_eni_ids       = ["eni-priv-a0", "eni-priv-a1", "eni-priv-a2", "eni-priv-b0", "eni-priv-b1", "eni-priv-b2"]
        route_table_ids       = ["rtb-a", "rtb-b", "rtb-c"]
      })
    )
    error_message = "route_reconcile must queue an async sweep tracking instance type policy even when always_on_azs is empty"
  }
}

run "adding_fallbacks_preserves_config_version_for_same_preferred_type" {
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
    condition     = aws_launch_template.nat_launch_template_b[0].instance_type == "c8gn.medium" && aws_launch_template.nat_launch_template_b[2].instance_type == "c8gn.medium"
    error_message = "Slot-b launch templates should also use first entry from instance_types"
  }

  assert {
    condition     = aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES"] == "c8gn.medium,c7g.medium,t4g.small"
    error_message = "INSTANCE_TYPES must pass ordered fallback list once without per-AZ duplication"
  }

  assert {
    condition     = aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPE_BY_AZ"] == "{}"
    error_message = "INSTANCE_TYPE_BY_AZ should be empty JSON object when no per-AZ overrides are set"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true")
    )
    error_message = "Adding fallback types without changing the preferred type must not change CONFIG_VERSION"
  }
}

run "changing_preferred_type_in_instance_types_updates_config_version" {
  command = plan

  variables {
    instance_types = ["c7g.medium", "c8gn.medium", "t4g.small"]
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c7g.medium" && aws_launch_template.nat_launch_template_b[0].instance_type == "c7g.medium"
    error_message = "Both slot-a and slot-b launch templates should use updated preferred type from instance_types"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c7g.medium,on-demand,10,3000,125,true")
    )
    error_message = "Changing the preferred type in instance_types must update CONFIG_VERSION"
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
    condition     = aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES"] == "c8gn.medium,c7g.medium"
    error_message = "INSTANCE_TYPES should trim and deduplicate entries while preserving order"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"] ==
      sha256("ami-0123456789abcdef0,c8gn.medium,on-demand,10,3000,125,true")
    )
    error_message = "CONFIG_VERSION must hash normalized preferred type and ignore superseded instance_type and fallback policy"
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
    condition     = aws_launch_template.nat_launch_template[0].instance_type == "c8gn.medium" && aws_launch_template.nat_launch_template_b[0].instance_type == "c8gn.medium"
    error_message = "eu-south-2a slot-a and slot-b should prefer c8gn.medium"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[2].instance_type == "c7g.medium" && aws_launch_template.nat_launch_template_b[2].instance_type == "c7g.medium"
    error_message = "eu-south-2c slot-a and slot-b should prefer its instance_type_by_az override"
  }

  assert {
    condition     = aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPES"] == "c8gn.medium,c7g.medium,t4g.small"
    error_message = "INSTANCE_TYPES should contain the deduplicated ordered list once"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["INSTANCE_TYPE_BY_AZ"] ==
      jsonencode({ "eu-south-2c" = "c7g.medium" })
    )
    error_message = "INSTANCE_TYPE_BY_AZ should contain only the per-AZ overrides"
  }

  assert {
    condition = (
      aws_lambda_invocation.route_reconcile.input ==
      jsonencode({
        action                = "sweep"
        always_on_azs         = []
        async                 = true
        config_version        = aws_lambda_function.nat_zero.environment[0].variables["CONFIG_VERSION"]
        default_instance_type = "c8gn.medium"
        instance_type_by_az   = { "eu-south-2c" = "c7g.medium" }
        instance_types        = ["c8gn.medium", "c7g.medium", "t4g.small"]
        private_eni_ids       = ["eni-priv-a0", "eni-priv-a1", "eni-priv-a2", "eni-priv-b0", "eni-priv-b1", "eni-priv-b2"]
        route_table_ids       = ["rtb-a", "rtb-b", "rtb-c"]
      })
    )
    error_message = "route_reconcile input must reflect combined instance_types and instance_type_by_az policy with async=true"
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
