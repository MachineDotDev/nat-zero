# Testing

nat-zero is integration-tested against real AWS infrastructure on every PR. The test deploys the full module, exercises the complete NAT lifecycle, then tears everything down.

## Running Tests

```bash
# Unit tests (Lambda logic)
cd cmd/lambda && go test -v -race ./...

# Integration tests (requires AWS credentials)
cd tests/integration && go test -v -timeout 30m
```

Integration tests require AWS credentials with permissions to manage EC2, IAM, Lambda, EventBridge, and CloudWatch resources.

## Integration Test Lifecycle

The test uses [Terratest](https://terratest.gruntwork.io/) with a single `terraform apply` / `destroy` cycle and five phases. Each run uses a unique `nat-test-*` module name so EventBridge, Lambda, and IAM resources do not collide across reruns.

### Phase 1: NAT Creation and Connectivity

1. Deploy fixture (private subnet + nat-zero module in default VPC)
2. Launch workload instance in private subnet
3. EventBridge fires workload state change → Lambda creates NAT instance
4. Wait for NAT running with EIP attached
5. Verify workload's egress IP matches NAT's EIP

### Phase 2: Scale-Down

1. Terminate workload
2. EventBridge fires workload terminated → Lambda stops NAT
3. Wait for NAT stopped
4. EventBridge fires NAT stopped → Lambda releases EIP
5. Verify no EIPs remain

### Phase 3: Restart

1. Launch new workload
2. EventBridge fires workload state change → Lambda restarts stopped NAT
3. Wait for NAT running with new EIP
4. Verify connectivity

### Phase 4: Blue/Green Instance-Type Cutover

1. Launch a continuous-probe workload polling `https://checkip.amazonaws.com` every ~250 ms
2. Reapply the fixture with a different `nat_instance_type` (e.g., `c8gn.medium` → `c7g.medium`)
3. Trigger reconciliation while continuous traffic is streaming through the old NAT
4. Verify the replacement NAT reports SNAT readiness on its serial console (`ec2:GetConsoleOutput`), comes up on the alternate `NatSlot` (`a` ↔ `b`), `0.0.0.0/0` switches to its private ENI, the old NAT terminates and its EIP is released, and the probe reports zero or minimal traffic loss (`<= 2` consecutive failed probes / `<= 5000 ms` max gap)

### Phase 4b: Instance Type Fallback

1. Configure `instance_types` with an incompatible primary type (`t3.nano`) ahead of a compatible ARM64 fallback type
2. Trigger blue/green reconciliation and verify `RunInstances` falls back cleanly to the compatible type and preserves egress

### Phase 4b2: Fallback Policy Removal Sweep

1. Remove the running NAT's active fallback type from `instance_types` while keeping `t3.nano` first (so `CONFIG_VERSION` stays identical)
2. Verify the async `route_reconcile` sweep fired by `terraform apply` detects the removed fallback type and performs a blue/green cutover to the new fallback type without a workload event

### Phase 4c: Unhealthy Replacement Blocked (Console Health Check)

1. Reapply the fixture with `nat_ami_id` pointing at a stock AL2023 AMI (no `snat.service` / no console readiness sentinel)
2. Wait for the replacement to reach `running` with an EIP and pass the 60s console readiness window
3. Verify the Lambda refuses cutover, `0.0.0.0/0` stays on the healthy NAT, and workloads keep egressing via the healthy NAT EIP
4. Roll back `nat_ami_id` and verify the reconciler retires only the failed replacement and releases its EIP without disturbing the healthy NAT

### Phase 5: AMI Replacement

1. Reapply the fixture with `NAT_ZERO_TEST_UPDATED_NAT_AMI_ID`
2. Trigger reconciliation while a workload is active
3. Verify the replacement NAT emits the explicit `NAT_ZERO_SNAT_READY` serial console sentinel, rotates to the alternate `NatSlot` on the new AMI, and handles egress correctly

### Phase 5b: Start Fallback (`ModifyInstanceAttribute` + `StartInstances`)

1. Terminate test workloads and wait for the NAT to stop and release its EIP
2. Modify the stopped NAT's metadata to a verified unstartable ARM64 Nitro type (an AZ-unsupported ARM64 type discovered via `DescribeInstanceTypeOfferings`, or a quota-verified vCPU-limit-exceeding type via `servicequotas`) and include it in `instance_types` ahead of a compatible recovery type while keeping `t3.nano` first
3. Launch a workload and verify `startNAT` handles the `StartInstances` failure, skips incompatible `t3.nano`, resizes the same NAT instance in place via `ec2:ResourceTag`-scoped `ec2:ModifyInstanceAttribute`, restarts it, and restores egress

### Phase 6: Cleanup Action

1. Invoke Lambda with `{action: "cleanup"}`
2. Verify all NAT instances terminated and EIPs released

### Teardown

`terraform destroy` removes all Terraform-managed resources. The cleanup action (Phase 5) ensures Lambda-created NAT instances are terminated first, so ENI deletion succeeds.

## CI

Integration tests run in GitHub Actions when the `integration-test` label is added to a PR. A small router workflow handles the label event and then calls the reusable integration workflow. The tests use OIDC to assume an AWS role in a dedicated test account.

- Concurrency: one test at a time (`cancel-in-progress: false`)
- Timeout: 25 minutes (`go test -timeout 20m`)
- Region: us-east-1
- Default NAT instance type: `c8gn.medium` (overridable via `NAT_ZERO_TEST_NAT_INSTANCE_TYPE` / workflow input `nat_instance_type`)
- Default NAT AMI: module's promoted public nat-zero AMI from `variables.tf` unless `nat_ami_id` is supplied explicitly
- These are integration-fixture overrides only. Normal module consumers should not set `nat_ami_id`; the module defaults to the published nat-zero AMI track.

## Orphan Detection

`TestNoOrphanedResources` runs after the main test and checks for leftover AWS resources with the `nat-test` prefix (subnets, ENIs, security groups, Lambda functions, IAM roles, EIPs). If any are found, it fails and lists them for manual cleanup.

## Config Version Replacement

The Lambda tags NAT instances with a `ConfigVersion` hash (resolved AMI ID + instance type + market type + volume size + encryption). When the config changes and a workload triggers reconciliation, the Lambda terminates the outdated NAT and creates a replacement. The integration suite can now exercise this path by setting `NAT_ZERO_TEST_UPDATED_NAT_AMI_ID` before running `go test`.
