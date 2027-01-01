mock_provider "aws" {}
mock_provider "http" {}
mock_provider "null" {}
mock_provider "time" {}

override_resource {
  target          = aws_iam_role.nat_instance_role
  override_during = plan
  values = {
    arn = "arn:aws:iam::123456789012:role/test-bg-nat-role"
  }
}

override_resource {
  target          = aws_cloudwatch_log_group.nat_zero_logs[0]
  override_during = plan
  values = {
    arn = "arn:aws:logs:us-east-1:123456789012:log-group:/aws/lambda/test-bg-nat-nat-zero"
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
  target          = aws_network_interface.nat_private_network_interface_b[0]
  override_during = plan
  values          = { id = "eni-priv-b0" }
}

override_resource {
  target          = aws_network_interface.nat_private_network_interface_b[1]
  override_during = plan
  values          = { id = "eni-priv-b1" }
}

variables {
  name                        = "test-bg-nat"
  vpc_id                      = "vpc-12345678"
  availability_zones          = ["us-east-1a", "us-east-1b"]
  public_subnets              = ["subnet-pub-a", "subnet-pub-b"]
  private_subnets             = ["subnet-priv-a", "subnet-priv-b"]
  private_route_table_ids     = ["rtb-a", "rtb-b"]
  private_subnets_cidr_blocks = ["10.0.101.0/24", "10.0.102.0/24"]
  instance_type               = "c8gn.medium"
  ami_id                      = "ami-0123456789abcdef0"
  build_lambda_locally        = true
}

run "creates_dual_slot_enis_and_launch_templates" {
  command = plan

  assert {
    condition     = length(aws_network_interface.nat_public_network_interface) == 2
    error_message = "expected 2 slot-a public ENIs"
  }

  assert {
    condition     = length(aws_network_interface.nat_public_network_interface_b) == 2
    error_message = "expected 2 slot-b public ENIs"
  }

  assert {
    condition     = length(aws_network_interface.nat_private_network_interface) == 2
    error_message = "expected 2 slot-a private ENIs"
  }

  assert {
    condition     = length(aws_network_interface.nat_private_network_interface_b) == 2
    error_message = "expected 2 slot-b private ENIs"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].tags["NatSlot"] == "a"
    error_message = "slot-a launch template must be tagged NatSlot=a"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template_b[0].tags["NatSlot"] == "b"
    error_message = "slot-b launch template must be tagged NatSlot=b"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template_b[1].instance_type == "c8gn.medium"
    error_message = "slot-b launch template must use the AZ instance type"
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["ROUTE_TABLE_BY_AZ"] ==
      jsonencode({ "us-east-1a" = "rtb-a", "us-east-1b" = "rtb-b" })
    )
    error_message = "Lambda must receive ROUTE_TABLE_BY_AZ mapping"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.lambda_iam_policy.policy, "ec2:ReplaceRoute")
    error_message = "Lambda IAM policy must allow ec2:ReplaceRoute"
  }

  assert {
    condition     = strcontains(aws_iam_role_policy.lambda_iam_policy.policy, "ec2:DescribeRouteTables")
    error_message = "Lambda IAM policy must allow ec2:DescribeRouteTables"
  }

  assert {
    condition = anytrue([
      for stmt in jsondecode(aws_iam_role_policy.lambda_iam_policy.policy).Statement :
      contains(try(tolist(stmt.Action), [tostring(stmt.Action)], []), "ec2:GetConsoleOutput") &&
      stmt.Resource == "arn:*:ec2:*:*:instance/*" &&
      try(stmt.Condition.StringEquals["ec2:ResourceTag/nat-zero:managed"], null) == "true"
    ])
    error_message = "Lambda IAM policy must allow ec2:GetConsoleOutput scoped to NAT instances by ec2:ResourceTag/nat-zero:managed=true"
  }

  assert {
    condition     = length(output.nat_public_eni_ids_b) == 2 && length(output.nat_private_eni_ids_b) == 2 && length(output.launch_template_ids_b) == 2
    error_message = "module must expose slot-b ENIs and launch templates"
  }
}

run "per_az_override_applies_to_both_slots" {
  command = plan

  variables {
    instance_type_by_az = {
      "us-east-1b" = "c7g.medium"
    }
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[1].instance_type == "c7g.medium"
    error_message = "slot-a launch template for us-east-1b should use c7g.medium"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template_b[1].instance_type == "c7g.medium"
    error_message = "slot-b launch template for us-east-1b should use c7g.medium"
  }
}

run "user_tags_cannot_override_internal_slot_tags" {
  command = plan

  variables {
    tags = {
      NatSlot = "b"
      Team    = "platform"
    }
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].tags["NatSlot"] == "a"
    error_message = "user tags must not override slot-a NatSlot tag"
  }

  assert {
    condition     = aws_launch_template.nat_launch_template[0].tags["Team"] == "platform"
    error_message = "user tags must still be preserved"
  }
}

run "extra_route_table_ids_sliced_to_az_count" {
  command = plan

  variables {
    availability_zones          = ["us-east-1a", "us-east-1b"]
    private_route_table_ids     = ["rtb-a", "rtb-b", "rtb-c"]
    public_subnets              = ["subnet-pub-a", "subnet-pub-b", "subnet-pub-c"]
    private_subnets             = ["subnet-priv-a", "subnet-priv-b", "subnet-priv-c"]
    private_subnets_cidr_blocks = ["10.0.101.0/24", "10.0.102.0/24", "10.0.103.0/24"]
  }

  assert {
    condition = (
      aws_lambda_function.nat_zero.environment[0].variables["ROUTE_TABLE_BY_AZ"] ==
      jsonencode({ "us-east-1a" = "rtb-a", "us-east-1b" = "rtb-b" })
    )
    error_message = "ROUTE_TABLE_BY_AZ must slice extra route_table_ids to length(availability_zones)"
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
        private_eni_ids       = ["eni-priv-a0", "eni-priv-a1", "eni-priv-b0", "eni-priv-b1"]
        route_table_ids       = ["rtb-a", "rtb-b"]
      })
    )
    error_message = "route_reconcile must queue an async sweep whenever sliced private_route_table_ids, private ENI IDs, CONFIG_VERSION, always_on_azs, or instance type policy changes"
  }
}

run "rejects_reserved_nat_tag_key" {
  command = plan

  variables {
    nat_tag_key = "NatSlot"
  }

  expect_failures = [var.nat_tag_key]
}
