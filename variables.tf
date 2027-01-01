variable "name" {
  type        = string
  description = "Name prefix for all resources created by this module"
}

variable "tags" {
  type        = map(string)
  default     = {}
  description = "Additional tags to apply to all resources"
}

variable "vpc_id" {
  type        = string
  description = "The VPC ID where NAT instances will be deployed"
}

variable "availability_zones" {
  type        = list(string)
  description = "List of availability zones to deploy NAT instances in"
}

variable "always_on_azs" {
  type        = list(string)
  default     = []
  description = "Availability zones whose NAT instance is kept running even when no workloads exist (default: none, every AZ scales to zero). Each must be in availability_zones."

  validation {
    condition     = alltrue([for az in var.always_on_azs : contains(var.availability_zones, az)])
    error_message = "Every entry in always_on_azs must also be in availability_zones."
  }
}

variable "public_subnets" {
  type        = list(string)
  description = "Public subnet IDs (one per AZ) for NAT instance public ENIs"
}

variable "private_subnets" {
  type        = list(string)
  description = "Private subnet IDs (one per AZ) for NAT instance private ENIs"
}

variable "private_route_table_ids" {
  type        = list(string)
  description = "Route table IDs for the private subnets (one per AZ)"
}

variable "private_subnets_cidr_blocks" {
  type        = list(string)
  description = "CIDR blocks for the private subnets (one per AZ, used in security group rules)"
}

variable "instance_type" {
  type        = string
  default     = "t4g.nano"
  description = "Instance type for the NAT instance"
}

variable "instance_types" {
  type        = list(string)
  default     = []
  nullable    = false
  description = "Ordered list of preferred NAT instance types. The Lambda tries them in order and falls back to the next type on capacity or instance-type errors. Supersedes instance_type when non-empty."

  validation {
    condition     = alltrue([for v in var.instance_types : v != null ? trimspace(v) != "" : false])
    error_message = "Every entry in instance_types must be a non-empty instance type string."
  }
}

variable "instance_type_by_az" {
  type        = map(string)
  default     = {}
  nullable    = false
  description = "Per-AZ instance type overrides, e.g. { \"eu-south-2c\" = \"c7g.medium\" }. AZs not listed use instance_types (if set) or instance_type."

  validation {
    condition     = alltrue([for az in keys(var.instance_type_by_az) : contains(var.availability_zones, az)])
    error_message = "Every key in instance_type_by_az must also be in availability_zones."
  }

  validation {
    condition     = alltrue([for v in values(var.instance_type_by_az) : v != null ? trimspace(v) != "" : false])
    error_message = "Every value in instance_type_by_az must be a non-empty instance type string."
  }
}

variable "market_type" {
  type        = string
  default     = "on-demand"
  description = "Whether to use spot or on-demand instances"

  validation {
    condition     = contains(["spot", "on-demand"], var.market_type)
    error_message = "Must be 'spot' or 'on-demand'."
  }
}

variable "block_device_size" {
  type        = number
  default     = 10
  description = "Size in GB of the root EBS volume"
}

variable "block_device_iops" {
  type        = number
  default     = 3000
  description = "Provisioned IOPS for the gp3 root EBS volume. 3000 is the gp3 baseline included at no extra cost."
}

variable "block_device_throughput" {
  type        = number
  default     = 125
  description = "Provisioned throughput in MB/s for the gp3 root EBS volume. 125 is the gp3 baseline included at no extra cost."
}

variable "encrypt_root_volume" {
  type        = bool
  default     = true
  description = "Encrypt the root EBS volume."
}

variable "ami_id" {
  type        = string
  default     = null
  description = "Explicit AMI ID to use (overrides AMI lookup entirely)"
}

variable "ami_owner_account" {
  type        = string
  default     = "590144423513"
  description = "Owner account ID used when resolving the default nat-zero AMI by name pattern. Override this to use your own shared AMI."
}

variable "ami_name_pattern" {
  type        = string
  default     = "nat-zero-al2023-minimal-arm64-20261230-063541"
  description = "AMI name pattern used when resolving the default nat-zero AMI. Override this to use your own shared AMI."
}

variable "nat_tag_key" {
  type        = string
  default     = "nat-zero:managed"
  description = "Tag key used to identify NAT instances"

  validation {
    condition     = !contains(["NatSlot", "AvailabilityZone", "VpcId", "ConfigVersion", "Name", "AZ"], var.nat_tag_key)
    error_message = "nat_tag_key cannot use a reserved internal tag key (NatSlot, AvailabilityZone, VpcId, ConfigVersion, Name, AZ)."
  }
}

variable "nat_tag_value" {
  type        = string
  default     = "true"
  description = "Tag value used to identify NAT instances"
}

variable "ignore_tag_key" {
  type        = string
  default     = "nat-zero:ignore"
  description = "Tag key used to mark instances the Lambda should ignore"
}

variable "ignore_tag_value" {
  type        = string
  default     = "true"
  description = "Tag value used to mark instances the Lambda should ignore"
}

variable "lambda_memory_size" {
  type        = number
  default     = 128
  description = "Memory allocated to the Lambda function in MB (also scales CPU proportionally)"

  validation {
    condition     = var.lambda_memory_size >= 128 && var.lambda_memory_size <= 3008
    error_message = "lambda_memory_size must be between 128 and 3008 MB."
  }
}

variable "enable_logging" {
  type        = bool
  default     = true
  description = "Create a CloudWatch log group for the Lambda function"
}

variable "log_retention_days" {
  type        = number
  default     = 14
  description = "CloudWatch log retention in days (only used when enable_logging is true)"
}

variable "build_lambda_locally" {
  type        = bool
  default     = false
  description = "Build the Lambda binary from Go source during apply instead of downloading a pre-compiled release. This is primarily for local development and may require a second apply after code changes."
}

variable "lambda_binary_path" {
  type        = string
  default     = null
  description = "Optional path to a pre-built Lambda zip on disk. Use this to build the artifact outside Terraform and avoid apply-time compilation."
}
