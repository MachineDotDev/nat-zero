locals {
  common_tags = merge(
    {
      Name = var.name
    },
    var.tags,
  )

  trimmed_instance_types = distinct([for v in var.instance_types : trimspace(v)])
  default_instance_types = length(local.trimmed_instance_types) > 0 ? local.trimmed_instance_types : [var.instance_type]

  instance_types_by_az = {
    for az in var.availability_zones :
    az => contains(keys(var.instance_type_by_az), az) ? distinct(concat([var.instance_type_by_az[az]], local.trimmed_instance_types)) : local.default_instance_types
  }
}

resource "aws_launch_template" "nat_launch_template" {
  count         = length(var.availability_zones)
  name          = "${var.name}-${var.availability_zones[count.index]}-launch-template"
  instance_type = local.instance_types_by_az[var.availability_zones[count.index]][0]
  image_id      = local.effective_ami_id

  iam_instance_profile {
    arn = aws_iam_instance_profile.nat_instance_profile.arn
  }

  block_device_mappings {
    device_name = "/dev/xvda"

    ebs {
      volume_size = var.block_device_size
      volume_type = "gp3"
      iops        = var.block_device_iops
      throughput  = var.block_device_throughput
      encrypted   = var.encrypt_root_volume
    }
  }

  dynamic "instance_market_options" {
    for_each = var.market_type == "spot" ? [1] : []
    content {
      market_type = "spot"
      spot_options {
        spot_instance_type             = "one-time"
        instance_interruption_behavior = "terminate"
      }
    }
  }

  metadata_options {
    http_endpoint = "enabled"
    http_tokens   = "required"
  }

  network_interfaces {
    network_interface_id  = aws_network_interface.nat_public_network_interface[count.index].id
    device_index          = 0
    delete_on_termination = false
  }

  network_interfaces {
    device_index          = 1
    network_interface_id  = aws_network_interface.nat_private_network_interface[count.index].id
    delete_on_termination = false
  }

  tag_specifications {
    resource_type = "instance"
    tags = merge(
      local.common_tags,
      {
        (var.nat_tag_key) = var.nat_tag_value,
        Name              = "${var.name}-${var.availability_zones[count.index]}-nat-instance"
      },
    )
  }

  description = "Launch template for NAT instance ${var.name} in ${var.availability_zones[count.index]}"
  tags = merge(
    {
      AvailabilityZone = var.availability_zones[count.index],
      VpcId            = var.vpc_id,
    },
    local.common_tags,
  )

  lifecycle {
    precondition {
      condition     = local.effective_ami_id != null
      error_message = "Set ami_id or configure a resolvable AMI source with ami_owner_account and ami_name_pattern."
    }
  }
}
