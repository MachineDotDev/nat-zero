package test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/cloudwatchevents"
	"github.com/aws/aws-sdk-go/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/aws/aws-sdk-go/service/servicequotas"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/gruntwork-io/terratest/modules/retry"
	"github.com/gruntwork-io/terratest/modules/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	awsRegion   = "us-east-1"
	natTagKey   = "nat-zero:managed"
	natTagValue = "true"
	testTagKey  = "TerratestRun"
)

// userDataScript generates a base64-encoded userdata script that curls
// checkip.amazonaws.com and sends the result to the given SQS queue URL.
func userDataScript(queueURL string) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`#!/bin/bash
BOOT_MS=$(($(date +%%s%%N)/1000000))
TOKEN=$(curl -sf -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 60")
IID=$(curl -sf -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/instance-id)
REGION=$(curl -sf -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/placement/region)
for i in $(seq 1 60); do
  IP=$(curl -sf --max-time 5 https://checkip.amazonaws.com) && break
  sleep 2
done
CONNECTED_MS=$(($(date +%%s%%N)/1000000))
if [ -n "$IP" ]; then
  MSG=$(printf '{"instance_id":"%%s","egress_ip":"%%s","boot_ms":%%d,"connected_ms":%%d}' "$IID" "$IP" "$BOOT_MS" "$CONNECTED_MS")
  aws sqs send-message --queue-url "%s" --message-body "$MSG" --region "$REGION"
fi
`, queueURL)))
}

// cutoverProbeUserData generates a userdata script that continuously polls
// checkip.amazonaws.com every ~250ms across a live blue/green NAT replacement.
// Once 5 consecutive probes succeed on the initial NAT EIP, it posts a
// "probe_ready" message to SQS, continues probing through the cutover until 10
// consecutive probes succeed on the replacement NAT's EIP, and posts a
// "cutover_report" JSON summary with failure counts and worst-case outage ms.
func cutoverProbeUserData(queueURL string) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`#!/bin/bash
TOKEN=$(curl -sf -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 60")
IID=$(curl -sf -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/instance-id)
REGION=$(curl -sf -H "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/placement/region)

# Wait for 5 consecutive successes on the initial NAT before signaling ready.
OLD_IP=""
READY_STREAK=0
for i in $(seq 1 120); do
  IP=$(curl -sf --max-time 2 https://checkip.amazonaws.com | tr -d '[:space:]')
  if [ -n "$IP" ]; then
    if [ -z "$OLD_IP" ] || [ "$IP" = "$OLD_IP" ]; then
      OLD_IP="$IP"
      READY_STREAK=$((READY_STREAK + 1))
      if [ "$READY_STREAK" -ge 5 ]; then
        break
      fi
    else
      OLD_IP="$IP"
      READY_STREAK=1
    fi
  else
    READY_STREAK=0
  fi
  sleep 0.5
done

if [ "$READY_STREAK" -lt 5 ] || [ -z "$OLD_IP" ]; then
  echo "Failed to reach 5 consecutive baseline successes on old NAT (streak=$READY_STREAK old_ip=$OLD_IP)" >&2
  exit 1
fi

READY_MSG=$(printf '{"type":"probe_ready","instance_id":"%%s","old_ip":"%%s"}' "$IID" "$OLD_IP")
aws sqs send-message --queue-url "%s" --message-body "$READY_MSG" --region "$REGION"

# Continuously probe new-connection egress across the blue/green cutover.
TOTAL=0
OK=0
FAIL=0
CONSEC_FAIL=0
MAX_CONSEC_FAIL=0
OUTAGE_START_MS=0
MAX_OUTAGE_MS=0
NEW_IP=""
NEW_IP_STREAK=0
CUTOVER_COMPLETE=false
DEADLINE_S=$(($(date +%%s) + 210))

while [ "$(date +%%s)" -lt "$DEADLINE_S" ]; do
  PROBE_START_MS=$(($(date +%%s%%N)/1000000))
  IP=$(curl -sf --max-time 2 https://checkip.amazonaws.com | tr -d '[:space:]')
  NOW_MS=$(($(date +%%s%%N)/1000000))
  TOTAL=$((TOTAL + 1))

  if [ -n "$IP" ]; then
    OK=$((OK + 1))
    if [ "$OUTAGE_START_MS" -gt 0 ]; then
      GAP=$((NOW_MS - OUTAGE_START_MS))
      if [ "$GAP" -gt "$MAX_OUTAGE_MS" ]; then
        MAX_OUTAGE_MS=$GAP
      fi
      OUTAGE_START_MS=0
    fi
    CONSEC_FAIL=0

    if [ "$IP" != "$OLD_IP" ]; then
      if [ -z "$NEW_IP" ] || [ "$IP" = "$NEW_IP" ]; then
        NEW_IP="$IP"
        NEW_IP_STREAK=$((NEW_IP_STREAK + 1))
        if [ "$NEW_IP_STREAK" -ge 10 ]; then
          CUTOVER_COMPLETE=true
          break
        fi
      else
        NEW_IP="$IP"
        NEW_IP_STREAK=1
      fi
    else
      NEW_IP_STREAK=0
    fi
  else
    FAIL=$((FAIL + 1))
    CONSEC_FAIL=$((CONSEC_FAIL + 1))
    NEW_IP_STREAK=0
    if [ "$CONSEC_FAIL" -gt "$MAX_CONSEC_FAIL" ]; then
      MAX_CONSEC_FAIL=$CONSEC_FAIL
    fi
    if [ "$OUTAGE_START_MS" -eq 0 ]; then
      OUTAGE_START_MS=$PROBE_START_MS
    fi
  fi

  sleep 0.25
done

if [ "$OUTAGE_START_MS" -gt 0 ]; then
  END_MS=$(($(date +%%s%%N)/1000000))
  GAP=$((END_MS - OUTAGE_START_MS))
  if [ "$GAP" -gt "$MAX_OUTAGE_MS" ]; then
    MAX_OUTAGE_MS=$GAP
  fi
fi

REPORT_MSG=$(printf '{"type":"cutover_report","instance_id":"%%s","old_ip":"%%s","new_ip":"%%s","total_probes":%%d,"succeeded_probes":%%d,"failed_probes":%%d,"max_consecutive_failures":%%d,"max_outage_ms":%%d,"new_ip_streak":%%d,"cutover_complete":%%s}' \
  "$IID" "$OLD_IP" "$NEW_IP" "$TOTAL" "$OK" "$FAIL" "$MAX_CONSEC_FAIL" "$MAX_OUTAGE_MS" "$NEW_IP_STREAK" "$CUTOVER_COMPLETE")
aws sqs send-message --queue-url "%s" --message-body "$REPORT_MSG" --region "$REGION"
`, queueURL, queueURL)))
}

// phase records the name and duration of a test phase for the timing summary.
type phase struct {
	name     string
	duration time.Duration
}

// TestNatZero exercises the full NAT lifecycle: deploy, NAT creation,
// connectivity, scale-down, restart, cleanup action, and terraform destroy.
func TestNatZero(t *testing.T) {
	runID := fmt.Sprintf("tt-%d", time.Now().Unix())
	moduleName := fmt.Sprintf("nat-test-%s", runID)
	sess := session.Must(session.NewSession(&aws.Config{Region: aws.String(awsRegion)}))
	ec2Client := ec2.New(sess)
	iamClient := iam.New(sess)
	lambdaClient := lambda.New(sess)
	sqsClient := sqs.New(sess)

	// Timing infrastructure — records duration of each test phase.
	var phases []phase
	record := func(name string, d time.Duration) {
		phases = append(phases, phase{name, d})
		t.Logf("[TIMER] %-45s %s", name, d.Round(time.Millisecond))
	}
	var encryptRootVolume string
	defer func() {
		t.Log("")
		t.Log("=== TIMING SUMMARY ===")
		encryptLabel := "enabled"
		if encryptRootVolume == "false" {
			encryptLabel = "disabled"
		}
		t.Logf("  EBS Encryption: %s", encryptLabel)
		t.Log("")
		t.Logf("  %-45s %s", "PHASE", "DURATION")
		t.Log("  " + strings.Repeat("-", 60))
		var total time.Duration
		for _, p := range phases {
			total += p.duration
			t.Logf("  %-45s %s", p.name, p.duration.Round(time.Millisecond))
		}
		t.Log("  " + strings.Repeat("-", 60))
		t.Logf("  %-45s %s", "TOTAL", total.Round(time.Millisecond))
		t.Log("=== END TIMING SUMMARY ===")
	}()

	// Create workload IAM profile first — propagates while Terraform applies.
	iamStart := time.Now()
	profileName := createWorkloadProfile(t, iamClient, runID)
	record("IAM profile creation", time.Since(iamStart))
	defer deleteWorkloadProfile(t, iamClient, runID)

	// Create SQS queue for workload connectivity reporting.
	queueName := fmt.Sprintf("nat-test-%s", runID)
	createOut, err := sqsClient.CreateQueue(&sqs.CreateQueueInput{
		QueueName: aws.String(queueName),
	})
	require.NoError(t, err)
	queueURL := aws.StringValue(createOut.QueueUrl)
	t.Logf("Created SQS queue: %s", queueURL)
	defer func() {
		sqsClient.DeleteQueue(&sqs.DeleteQueueInput{QueueUrl: aws.String(queueURL)})
		t.Logf("Deleted SQS queue %s", queueName)
	}()

	initialNatAMI := strings.TrimSpace(os.Getenv("NAT_ZERO_TEST_NAT_AMI_ID"))
	updatedNatAMI := strings.TrimSpace(os.Getenv("NAT_ZERO_TEST_UPDATED_NAT_AMI_ID"))
	natInstanceType := strings.TrimSpace(os.Getenv("NAT_ZERO_TEST_NAT_INSTANCE_TYPE"))
	tfVars := map[string]interface{}{
		"name": moduleName,
	}
	t.Logf("Integration module name: %s", moduleName)
	if initialNatAMI != "" {
		tfVars["nat_ami_id"] = initialNatAMI
		t.Logf("Initial NAT AMI override: %s", initialNatAMI)
	}
	if updatedNatAMI != "" {
		t.Logf("Updated NAT AMI target: %s", updatedNatAMI)
	}
	if natInstanceType != "" {
		tfVars["nat_instance_type"] = natInstanceType
		t.Logf("NAT instance type override: %s", natInstanceType)
	}

	opts := terraform.WithDefaultRetryableErrors(t, &terraform.Options{
		TerraformDir: "./fixture",
		NoColor:      true,
		Vars:         tfVars,
	})
	defer func() {
		destroyStart := time.Now()
		terraform.Destroy(t, opts)
		record("Terraform destroy", time.Since(destroyStart))
	}()
	tfStart := time.Now()
	terraform.InitAndApply(t, opts)
	record("Terraform init+apply", time.Since(tfStart))

	vpcID := terraform.Output(t, opts, "vpc_id")
	privateSubnet := terraform.Output(t, opts, "private_subnet_id")
	lambdaName := terraform.Output(t, opts, "lambda_function_name")
	encryptRootVolume = terraform.Output(t, opts, "encrypt_root_volume")
	expectedInstanceType := terraform.Output(t, opts, "nat_instance_type")
	t.Logf("VPC: %s, private subnet: %s, Lambda: %s, NAT instance type: %s", vpcID, privateSubnet, lambdaName, expectedInstanceType)

	// Terminate test workload instances before terraform destroy.
	defer func() {
		t.Log("Terminating test workload instances...")
		out, err := ec2Client.DescribeInstances(&ec2.DescribeInstancesInput{
			Filters: []*ec2.Filter{
				{Name: aws.String(fmt.Sprintf("tag:%s", testTagKey)), Values: []*string{aws.String(runID)}},
				{Name: aws.String("instance-state-name"), Values: []*string{
					aws.String("pending"), aws.String("running"),
					aws.String("stopping"), aws.String("stopped"),
				}},
			},
		})
		if err != nil {
			t.Logf("Warning: describe instances: %v", err)
			return
		}
		var ids []*string
		for _, r := range out.Reservations {
			for _, i := range r.Instances {
				ids = append(ids, i.InstanceId)
			}
		}
		if len(ids) > 0 {
			t.Logf("Terminating %d test workload instances", len(ids))
			ec2Client.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: ids})
			ec2Client.WaitUntilInstanceTerminated(&ec2.DescribeInstancesInput{InstanceIds: ids})
		}
	}()

	// Dump Lambda CloudWatch logs before destroy for diagnostics.
	cwClient := cloudwatchlogs.New(sess)
	logGroup := fmt.Sprintf("/aws/lambda/%s", lambdaName)
	defer func() {
		dumpLambdaLogs(t, cwClient, logGroup)
	}()

	amiID := getLatestAL2023AMI(t, ec2Client)

	// Shared across phases — set by Phase 1, used by Phase 2.
	var activeWorkloadID string
	runPhase := func(name string, fn func(t *testing.T)) bool {
		if t.Run(name, fn) {
			return true
		}
		t.Logf("Phase %s failed, aborting remaining phases so deferred cleanup can run", name)
		return false
	}

	// ── Phase 1: NAT creation and connectivity ──────────────────────────
	// Launch a workload and let EventBridge trigger the Lambda automatically.

	if !runPhase("NATCreationAndConnectivity", func(t *testing.T) {
		wlStart := time.Now()
		activeWorkloadID = launchWorkload(t, ec2Client, privateSubnet, amiID, runID, profileName, queueURL)
		record("Launch workload instance", time.Since(wlStart))
		t.Logf("Launched workload %s in VPC %s", activeWorkloadID, vpcID)

		// EventBridge fires when the workload goes pending/running,
		// triggering the Lambda to create a NAT and attach an EIP.
		t.Log("Waiting for NAT to be running with EIP (via EventBridge)...")
		start := time.Now()
		natInstance := waitForRunningNATWithEIP(t, ec2Client, vpcID, "NAT running with EIP")
		natUpTime := time.Since(start)
		record("Wait for NAT running with EIP", natUpTime)
		t.Logf("NAT up with EIP in %s", natUpTime.Round(time.Millisecond))

		natEIP := natPublicIP(natInstance)
		require.NotEmpty(t, natEIP, "NAT should have a public IP")
		assert.Equal(t, expectedInstanceType, aws.StringValue(natInstance.InstanceType),
			"NAT instance type should match configured nat_instance_type")

		// Validate NAT tags.
		hasScalingTag := false
		for _, tag := range natInstance.Tags {
			if aws.StringValue(tag.Key) == natTagKey && aws.StringValue(tag.Value) == natTagValue {
				hasScalingTag = true
				break
			}
		}
		assert.True(t, hasScalingTag, "NAT missing tag %s=%s", natTagKey, natTagValue)

		// Validate dual ENIs (public + private).
		eniIndices := map[int64]bool{}
		for _, eni := range natInstance.NetworkInterfaces {
			eniIndices[aws.Int64Value(eni.Attachment.DeviceIndex)] = true
		}
		assert.True(t, eniIndices[0] && eniIndices[1], "NAT should have ENIs at device index 0 and 1")

		assertRouteTableEntry(t, ec2Client, vpcID, natInstance)

		// Wait for workload to report its egress IP via SQS.
		t.Log("Waiting for workload connectivity check (SQS)...")
		egressStart := time.Now()
		msg := waitForEgress(t, sqsClient, queueURL, 4*time.Minute)
		record("Wait for workload egress IP", time.Since(egressStart))
		if msg.ConnectedMs > 0 && msg.BootMs > 0 {
			t.Logf("Workload-measured connectivity latency: %dms", msg.ConnectedMs-msg.BootMs)
		}
		assert.Equal(t, natEIP, msg.EgressIP,
			"workload egress IP should match NAT EIP")
		t.Logf("Confirmed: workload egresses via NAT EIP %s", natEIP)
	}) {
		return
	}

	// ── Phase 2: NAT scale-down ─────────────────────────────────────────
	// Terminate the workload and let EventBridge drive the full
	// scale-down flow: stop NAT, then detach/release EIP.

	if !runPhase("NATScaleDown", func(t *testing.T) {
		require.NotEmpty(t, activeWorkloadID, "Phase 1 must set activeWorkloadID")

		// Terminate the workload instance. EventBridge fires shutting-down
		// and terminated events which trigger the Lambda to stop the NAT.
		t.Log("Terminating workload to trigger NAT scale-down...")
		termStart := time.Now()
		_, err := ec2Client.TerminateInstances(&ec2.TerminateInstancesInput{
			InstanceIds: []*string{aws.String(activeWorkloadID)},
		})
		require.NoError(t, err)
		record("Terminate workload instance", time.Since(termStart))
		activeWorkloadID = ""

		// Wait for NAT to reach stopped state.
		t.Log("Waiting for NAT to stop (via EventBridge)...")
		stopStart := time.Now()
		retry.DoWithRetry(t, "NAT stopped", 100, 2*time.Second, func() (string, error) {
			nats := findNATInstancesInState(t, ec2Client, vpcID,
				[]string{"pending", "running", "stopping", "stopped"})
			for _, n := range nats {
				state := aws.StringValue(n.State.Name)
				if state == "stopped" {
					return "OK", nil
				}
				if state == "stopping" {
					return "", fmt.Errorf("NAT still stopping")
				}
				return "", fmt.Errorf("NAT in unexpected state: %s", state)
			}
			return "", fmt.Errorf("no NAT instances found")
		})
		natStopTime := time.Since(stopStart)
		record("Wait for NAT stopped", natStopTime)
		t.Logf("NAT stopped in %s", natStopTime.Round(time.Second))

		// EventBridge fires the NAT's stopping/stopped events which trigger
		// the Lambda to detach and release the EIP automatically.
		t.Log("Verifying EIP released (via EventBridge)...")
		eipStart := time.Now()
		retry.DoWithRetry(t, "EIP released", 20, 5*time.Second, func() (string, error) {
			out, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)),
						Values: []*string{aws.String(natTagValue)}},
				},
			})
			if err != nil {
				return "", err
			}
			if len(out.Addresses) > 0 {
				return "", fmt.Errorf("still %d NAT EIPs", len(out.Addresses))
			}
			return "OK", nil
		})
		record("Wait for EIP released", time.Since(eipStart))
		t.Log("NAT stopped and EIP released")
	}) {
		return
	}

	// ── Phase 3: NAT restart from stopped state ─────────────────────────
	// Launch a new workload and let EventBridge trigger the restart.

	if !runPhase("NATRestart", func(t *testing.T) {
		t.Log("Launching new workload to trigger NAT restart...")
		wlStart := time.Now()
		newWorkloadID := launchWorkload(t, ec2Client, privateSubnet, amiID, runID, profileName, queueURL)
		record("Launch workload instance (restart)", time.Since(wlStart))
		t.Logf("Launched workload %s", newWorkloadID)
		activeWorkloadID = newWorkloadID

		// EventBridge fires when the new workload goes pending/running,
		// triggering the Lambda to start the stopped NAT.
		t.Log("Waiting for restarted NAT to be running with EIP (via EventBridge)...")
		start := time.Now()
		natInstance := waitForRunningNATWithEIP(t, ec2Client, vpcID, "NAT restarted with EIP")
		natRestartTime := time.Since(start)
		record("Wait for NAT restarted with EIP", natRestartTime)
		t.Logf("NAT restarted with EIP in %s", natRestartTime.Round(time.Millisecond))

		require.NotNil(t, natInstance, "NAT should be running")

		// Verify the restarted NAT has an EIP.
		natEIP := natPublicIP(natInstance)
		require.NotEmpty(t, natEIP, "Restarted NAT should have a public IP")
		t.Logf("Restarted NAT has EIP %s", natEIP)

		// Verify connectivity — wait for new workload to report egress IP via SQS.
		t.Log("Waiting for workload connectivity via restarted NAT (SQS)...")
		egressStart := time.Now()
		msg := waitForEgress(t, sqsClient, queueURL, 4*time.Minute)
		record("Wait for workload egress IP (restart)", time.Since(egressStart))
		if msg.ConnectedMs > 0 && msg.BootMs > 0 {
			t.Logf("Workload-measured connectivity latency: %dms", msg.ConnectedMs-msg.BootMs)
		}
		require.NotEmpty(t, msg.EgressIP, "workload should have internet connectivity via restarted NAT")
		if msg.EgressIP == natEIP {
			t.Logf("Workload egresses via NAT EIP %s", natEIP)
		} else {
			t.Logf("Workload egressed via NAT auto-assigned IP %s (EIP %s attached after; expected during restart)", msg.EgressIP, natEIP)
		}
	}) {
		return
	}

	// ── Phase 4: Blue/green instance-type cutover with continuous traffic ──
	// Upgrades the running NAT instance type in-place using the second ENI slot
	// while a workload continuously probes internet egress every ~250ms, proving
	// zero or minimal traffic loss during the cutover.

	if !runPhase("NATBlueGreenCutover", func(t *testing.T) {
		require.NotEmpty(t, activeWorkloadID, "blue/green cutover phase requires an active workload")

		currentNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "current NAT running with EIP before blue/green")
		oldNatID := aws.StringValue(currentNat.InstanceId)
		oldNatEIP := natPublicIP(currentNat)
		oldSlot := natTagValueByKey(currentNat, "NatSlot")
		require.NotEmpty(t, oldNatID, "current NAT should have an instance id")
		require.NotEmpty(t, oldNatEIP, "current NAT should have a public IP")

		targetInstanceType := "c7g.medium"
		if expectedInstanceType == "c7g.medium" {
			targetInstanceType = "c8gn.medium"
		}
		t.Logf("Blue/green upgrading NAT %s (slot=%s, ip=%s) from %s to %s",
			oldNatID, oldSlot, oldNatEIP, expectedInstanceType, targetInstanceType)

		// Launch continuous-probe workload and wait until steady traffic is flowing through oldNat.
		probeStart := time.Now()
		probeWorkloadID := launchWorkloadWithUserData(
			t, ec2Client, privateSubnet, amiID, runID, profileName, cutoverProbeUserData(queueURL),
		)
		record("Launch cutover probe workload", time.Since(probeStart))
		t.Logf("Launched continuous-probe workload %s", probeWorkloadID)

		readyStart := time.Now()
		readyMsg := waitForCutoverMessage(t, sqsClient, queueURL, "probe_ready", 3*time.Minute)
		record("Wait for probe workload ready", time.Since(readyStart))
		require.Equal(t, oldNatEIP, readyMsg.OldIP, "probe should initially egress via old NAT EIP")
		t.Logf("Probe confirmed steady egress via old NAT EIP %s; triggering blue/green apply", readyMsg.OldIP)

		applyStart := time.Now()
		opts.Vars["nat_instance_type"] = targetInstanceType
		terraform.Apply(t, opts)
		expectedInstanceType = terraform.Output(t, opts, "nat_instance_type")
		require.Equal(t, targetInstanceType, expectedInstanceType, "fixture output should reflect upgraded instance type")
		record("Terraform apply (blue/green instance type)", time.Since(applyStart))

		// Trigger reconciler to start blue/green replacement while traffic is flowing.
		invokeStart := time.Now()
		invokeLambda(t, lambdaClient, lambdaName, map[string]string{
			"instance_id": probeWorkloadID,
			"state":       "running",
		})
		record("Lambda invoke (blue/green launch)", time.Since(invokeStart))

		// Wait for the replacement NAT to come up and take over while oldNat terminates.
		cutoverStart := time.Now()
		waitForInstanceTerminated(t, ec2Client, oldNatID)
		replacementNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "blue/green replacement NAT running with EIP")
		record("Blue/green cutover + old NAT termination", time.Since(cutoverStart))

		newNatID := aws.StringValue(replacementNat.InstanceId)
		newNatEIP := natPublicIP(replacementNat)
		newSlot := natTagValueByKey(replacementNat, "NatSlot")
		require.NotEqual(t, oldNatID, newNatID, "replacement NAT should be a new instance")
		require.Equal(t, targetInstanceType, aws.StringValue(replacementNat.InstanceType), "replacement NAT should use upgraded instance type")
		require.NotEmpty(t, newNatEIP, "replacement NAT should have a public IP")
		require.NotEqual(t, oldNatEIP, newNatEIP, "replacement NAT should use a fresh EIP")
		if oldSlot != "" {
			assert.NotEqual(t, oldSlot, newSlot, "blue/green replacement should switch to alternate NatSlot")
		}
		assertRouteTableEntry(t, ec2Client, vpcID, replacementNat)
		assertLambdaLoggedConsoleReady(t, cwClient, logGroup, newNatID, false)

		// Verify only 1 NAT EIP remains (old NAT's EIP was released).
		retry.DoWithRetry(t, "single NAT EIP after blue/green", 12, 3*time.Second, func() (string, error) {
			out, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)),
						Values: []*string{aws.String(natTagValue)}},
				},
			})
			if err != nil {
				return "", err
			}
			if len(out.Addresses) != 1 {
				return "", fmt.Errorf("expected 1 NAT EIP after blue/green, found %d", len(out.Addresses))
			}
			if aws.StringValue(out.Addresses[0].PublicIp) != newNatEIP {
				return "", fmt.Errorf("expected remaining EIP %s, got %s", newNatEIP, aws.StringValue(out.Addresses[0].PublicIp))
			}
			return "OK", nil
		})

		// Collect continuous traffic report from the probe workload.
		reportStart := time.Now()
		report := waitForCutoverMessage(t, sqsClient, queueURL, "cutover_report", 3*time.Minute)
		record("Wait for cutover traffic report", time.Since(reportStart))
		t.Logf("Blue/green traffic report: old_ip=%s new_ip=%s total=%d ok=%d fail=%d max_consec_fail=%d max_outage_ms=%d new_ip_streak=%d complete=%v",
			report.OldIP, report.NewIP, report.TotalProbes, report.SucceededProbes,
			report.FailedProbes, report.MaxConsecutiveFailures, report.MaxOutageMs,
			report.NewIPStreak, report.CutoverComplete)

		require.True(t, report.CutoverComplete, "probe must observe 10 consecutive successes on replacement NAT")
		require.GreaterOrEqual(t, report.NewIPStreak, 10, "probe must finish with >= 10 consecutive successes on replacement NAT")
		require.Equal(t, oldNatEIP, report.OldIP, "probe old_ip should match pre-cutover NAT EIP")
		require.Equal(t, newNatEIP, report.NewIP, "probe new_ip should match post-cutover NAT EIP")
		require.GreaterOrEqual(t, report.SucceededProbes, 20, "probe should record continuous successful traffic across the cutover")
		assert.LessOrEqual(t, report.MaxConsecutiveFailures, 2,
			"blue/green cutover should lose at most 2 consecutive probes (not a 30s+ blackout)")
		assert.LessOrEqual(t, report.MaxOutageMs, int64(5000),
			"blue/green cutover outage should be <= 5000ms (proving make-before-break cutover)")
	}) {
		return
	}

	// ── Phase 4b: Instance type fallback on incompatible primary type ───
	// Configures an ordered instance_types list whose preferred first entry
	// (t3.nano, x86_64) is incompatible with the arm64 NAT Zero AMI, proving
	// live AWS RunInstances fallback to the second entry during blue/green
	// cutover and verifying isCurrentConfig keeps the running fallback NAT.

	if !runPhase("NATInstanceTypeFallback", func(t *testing.T) {
		require.NotEmpty(t, activeWorkloadID, "fallback phase requires an active workload")

		currentNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "current NAT running with EIP before fallback")
		oldNatID := aws.StringValue(currentNat.InstanceId)
		oldSlot := natTagValueByKey(currentNat, "NatSlot")
		require.NotEmpty(t, oldNatID, "current NAT should have an instance id")

		fallbackTargetType := "c8gn.medium"
		if expectedInstanceType == "c8gn.medium" {
			fallbackTargetType = "c7g.medium"
		}
		t.Logf("Configuring instance_types=[t3.nano, %s] to verify live RunInstances fallback (old NAT %s slot=%s)",
			fallbackTargetType, oldNatID, oldSlot)

		applyStart := time.Now()
		opts.Vars["nat_instance_types"] = []string{"t3.nano", fallbackTargetType}
		terraform.Apply(t, opts)
		record("Terraform apply (instance_types fallback)", time.Since(applyStart))

		invokeLambda(t, lambdaClient, lambdaName, map[string]string{
			"instance_id": activeWorkloadID,
			"state":       "running",
		})

		fallbackStart := time.Now()
		waitForInstanceTerminated(t, ec2Client, oldNatID)
		replacementNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "fallback NAT running with EIP")
		record("Instance type fallback blue/green cutover", time.Since(fallbackStart))

		newNatID := aws.StringValue(replacementNat.InstanceId)
		newNatEIP := natPublicIP(replacementNat)
		newSlot := natTagValueByKey(replacementNat, "NatSlot")
		require.NotEqual(t, oldNatID, newNatID, "fallback NAT should be a new instance")
		require.Equal(t, fallbackTargetType, aws.StringValue(replacementNat.InstanceType),
			"NAT should fall back from incompatible t3.nano to %s", fallbackTargetType)
		require.NotEmpty(t, newNatEIP, "fallback NAT should have a public IP")
		if oldSlot != "" {
			assert.NotEqual(t, oldSlot, newSlot, "fallback replacement should switch to alternate NatSlot")
		}
		assertRouteTableEntry(t, ec2Client, vpcID, replacementNat)

		// Re-invoke reconciler and verify the running fallback NAT is treated
		// as current config (no duplicate replacement launched).
		invokeLambda(t, lambdaClient, lambdaName, map[string]string{
			"instance_id": activeWorkloadID,
			"state":       "running",
		})
		activeNATs := findNATInstancesInState(t, ec2Client, vpcID, []string{"pending", "running"})
		require.Len(t, activeNATs, 1, "reconciler must keep the running fallback NAT without launching another")
		require.Equal(t, newNatID, aws.StringValue(activeNATs[0].InstanceId),
			"active NAT should remain the fallback NAT instance")

		// Confirm real internet egress through the fallback NAT.
		wlStart := time.Now()
		fallbackWorkloadID := launchWorkload(t, ec2Client, privateSubnet, amiID, runID, profileName, queueURL)
		record("Launch workload instance (fallback)", time.Since(wlStart))
		activeWorkloadID = fallbackWorkloadID

		egressStart := time.Now()
		msg := waitForEgress(t, sqsClient, queueURL, 4*time.Minute)
		record("Wait for workload egress IP (fallback)", time.Since(egressStart))
		assert.Equal(t, newNatEIP, msg.EgressIP, "workload egress IP should match fallback NAT EIP")

		expectedInstanceType = fallbackTargetType
	}) {
		return
	}

	// ── Phase 4b2: Removing active fallback type triggers async sweep ───
	// Removes the running NAT's active fallback instance type from
	// instance_types while keeping the preferred first entry (t3.nano)
	// unchanged so CONFIG_VERSION stays identical. Proves the async
	// route_reconcile sweep fired by terraform apply detects the removed
	// fallback type and performs a blue/green cutover without a workload event.

	if !runPhase("NATFallbackPolicyRemoval", func(t *testing.T) {
		require.NotEmpty(t, activeWorkloadID, "fallback policy removal phase requires an active workload")

		currentNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "current fallback NAT running with EIP before policy removal")
		oldNatID := aws.StringValue(currentNat.InstanceId)
		oldSlot := natTagValueByKey(currentNat, "NatSlot")
		oldConfigVersion := natTagValueByKey(currentNat, "ConfigVersion")
		require.NotEmpty(t, oldNatID, "current NAT should have an instance id")
		require.NotEmpty(t, oldConfigVersion, "current NAT should have a ConfigVersion tag")

		nextFallbackType := "c7g.medium"
		if expectedInstanceType == "c7g.medium" {
			nextFallbackType = "c8gn.medium"
		}
		t.Logf("Updating instance_types=[t3.nano, %s] to remove active fallback %s while keeping ConfigVersion=%s unchanged (old NAT %s slot=%s)",
			nextFallbackType, expectedInstanceType, oldConfigVersion, oldNatID, oldSlot)

		applyStart := time.Now()
		opts.Vars["nat_instance_types"] = []string{"t3.nano", nextFallbackType}
		terraform.Apply(t, opts)
		record("Terraform apply (remove active fallback type)", time.Since(applyStart))

		// Do not invoke Lambda manually: verify the async route_reconcile sweep
		// triggered by terraform apply initiates and completes blue/green cutover.
		cutoverStart := time.Now()
		waitForInstanceTerminated(t, ec2Client, oldNatID)
		replacementNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "policy-removal replacement NAT running with EIP")
		record("Fallback policy removal blue/green cutover", time.Since(cutoverStart))

		newNatID := aws.StringValue(replacementNat.InstanceId)
		newNatEIP := natPublicIP(replacementNat)
		newSlot := natTagValueByKey(replacementNat, "NatSlot")
		require.NotEqual(t, oldNatID, newNatID, "removing active fallback type should launch a replacement NAT")
		require.Equal(t, nextFallbackType, aws.StringValue(replacementNat.InstanceType),
			"replacement NAT should use the newly allowed fallback type %s", nextFallbackType)
		require.Equal(t, oldConfigVersion, natTagValueByKey(replacementNat, "ConfigVersion"),
			"ConfigVersion must stay identical when only fallback entries change")
		require.NotEmpty(t, newNatEIP, "replacement NAT should have a public IP")
		if oldSlot != "" {
			assert.NotEqual(t, oldSlot, newSlot, "policy-removal replacement should switch to alternate NatSlot")
		}
		assertRouteTableEntry(t, ec2Client, vpcID, replacementNat)
		assertLambdaLoggedConsoleReady(t, cwClient, logGroup, newNatID, false)

		expectedInstanceType = nextFallbackType
	}) {
		return
	}

	// ── Phase 4c: Unhealthy replacement blocked by console health check ─
	// Attempts a blue/green upgrade to a stock AL2023 AMI (which boots Linux
	// and reaches EC2 state "running" but has no snat.service and never emits
	// SNAT readiness on its serial console). Proves the reconciler refuses to
	// switch 0.0.0.0/0 or terminate the healthy NAT, preserves live egress,
	// and cleanly retires the failed replacement on rollback.

	if !runPhase("NATUnhealthyReplacementBlocked", func(t *testing.T) {
		require.NotEmpty(t, activeWorkloadID, "unhealthy replacement phase requires an active workload")

		healthyNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "healthy NAT running with EIP before unhealthy upgrade")
		healthyNatID := aws.StringValue(healthyNat.InstanceId)
		healthyNatEIP := natPublicIP(healthyNat)
		healthySlot := natTagValueByKey(healthyNat, "NatSlot")
		require.NotEmpty(t, healthyNatID, "healthy NAT should have an instance id")
		require.NotEmpty(t, healthyNatEIP, "healthy NAT should have a public IP")
		require.NotEqual(t, amiID, aws.StringValue(healthyNat.ImageId), "healthy NAT must not already be using stock AL2023 AMI")

		t.Logf("Attempting blue/green upgrade to non-SNAT stock AL2023 AMI %s while healthy NAT %s (slot=%s, ip=%s) serves traffic",
			amiID, healthyNatID, healthySlot, healthyNatEIP)

		applyBadStart := time.Now()
		opts.Vars["nat_ami_id"] = amiID
		terraform.Apply(t, opts)
		record("Terraform apply (unhealthy non-SNAT AMI)", time.Since(applyBadStart))

		// Wait for the unhealthy replacement on the alternate slot to reach
		// running with an EIP (attached by Lambda before readiness polling).
		launchBadStart := time.Now()
		var unhealthyNat *ec2.Instance
		pokedLaunch := false
		retry.DoWithRetry(t, "unhealthy replacement NAT running with EIP", 60, 2*time.Second, func() (string, error) {
			nats := findNATInstancesInState(t, ec2Client, vpcID, []string{"pending", "running"})
			for _, n := range nats {
				if aws.StringValue(n.InstanceId) == healthyNatID {
					continue
				}
				if aws.StringValue(n.ImageId) == amiID {
					if aws.StringValue(n.State.Name) == "running" && natPublicIP(n) != "" {
						unhealthyNat = n
						return "OK", nil
					}
					return "", fmt.Errorf("unhealthy replacement %s is %s (eip=%q)",
						aws.StringValue(n.InstanceId), aws.StringValue(n.State.Name), natPublicIP(n))
				}
			}
			if !pokedLaunch && time.Since(launchBadStart) > 10*time.Second {
				pokedLaunch = true
				_, _ = invokeLambdaRaw(t, lambdaClient, lambdaName, map[string]string{
					"instance_id": activeWorkloadID,
					"state":       "running",
				})
			}
			return "", fmt.Errorf("waiting for unhealthy replacement NAT (%s) to launch", amiID)
		})
		record("Wait for unhealthy replacement running with EIP", time.Since(launchBadStart))

		unhealthyNatID := aws.StringValue(unhealthyNat.InstanceId)
		require.NotEmpty(t, unhealthyNatID)
		if healthySlot != "" {
			assert.NotEqual(t, healthySlot, natTagValueByKey(unhealthyNat, "NatSlot"),
				"unhealthy replacement should launch in alternate NatSlot")
		}

		// Wait past the 60s readiness window so the initial EventBridge poll
		// completes and a subsequent reconcile performs a fast single-shot check.
		waitWindowStart := time.Now()
		if launchTime := aws.TimeValue(unhealthyNat.LaunchTime); !launchTime.IsZero() {
			if waitLeft := 65*time.Second - time.Since(launchTime); waitLeft > 0 {
				t.Logf("Waiting %s for unhealthy NAT %s to pass readiness timeout window...",
					waitLeft.Round(time.Second), unhealthyNatID)
				time.Sleep(waitLeft)
			}
		} else {
			time.Sleep(65 * time.Second)
		}
		record("Wait for unhealthy readiness timeout window", time.Since(waitWindowStart))

		// Confirm Lambda explicitly rejects cutover for the non-SNAT replacement.
		errPayload := invokeLambdaExpectError(t, lambdaClient, lambdaName, map[string]string{
			"instance_id": unhealthyNatID,
			"state":       "running",
		})
		t.Logf("Lambda rejected unhealthy replacement %s as expected: %s", unhealthyNatID, errPayload)
		assert.Contains(t, strings.ToLower(errPayload), "snat",
			"Lambda error payload should indicate SNAT readiness failure")

		// Confirm the healthy NAT is still running, owns 0.0.0.0/0, and serves live egress.
		activeNATs := findNATInstancesInState(t, ec2Client, vpcID, []string{"pending", "running"})
		var currentHealthy, currentUnhealthy *ec2.Instance
		for _, n := range activeNATs {
			switch aws.StringValue(n.InstanceId) {
			case healthyNatID:
				currentHealthy = n
			case unhealthyNatID:
				currentUnhealthy = n
			}
		}
		require.NotNil(t, currentHealthy, "healthy NAT %s must remain running when replacement fails readiness", healthyNatID)
		require.Equal(t, "running", aws.StringValue(currentHealthy.State.Name))
		require.Equal(t, healthyNatEIP, natPublicIP(currentHealthy), "healthy NAT must keep its EIP")
		require.NotNil(t, currentUnhealthy, "unhealthy NAT %s should stay unrouted rather than thrashing in a recreate loop", unhealthyNatID)
		assertRouteTableEntry(t, ec2Client, vpcID, currentHealthy)

		wlStart := time.Now()
		verifyWorkloadID := launchWorkload(t, ec2Client, privateSubnet, amiID, runID, profileName, queueURL)
		record("Launch workload (verify healthy NAT preserved)", time.Since(wlStart))
		activeWorkloadID = verifyWorkloadID

		egressStart := time.Now()
		msg := waitForEgress(t, sqsClient, queueURL, 4*time.Minute)
		record("Wait for egress via preserved healthy NAT", time.Since(egressStart))
		require.Equal(t, healthyNatEIP, msg.EgressIP,
			"workload must continue egressing through healthy NAT EIP after failed replacement")

		// Roll back nat_ami_id to the healthy baseline and verify the reconciler
		// retires only the failed replacement without disturbing healthyNat.
		rollbackStart := time.Now()
		if initialNatAMI != "" {
			opts.Vars["nat_ami_id"] = initialNatAMI
		} else {
			delete(opts.Vars, "nat_ami_id")
		}
		terraform.Apply(t, opts)
		invokeLambda(t, lambdaClient, lambdaName, map[string]string{
			"instance_id": activeWorkloadID,
			"state":       "running",
		})
		waitForInstanceTerminated(t, ec2Client, unhealthyNatID)
		record("Rollback unhealthy AMI + retire failed replacement", time.Since(rollbackStart))

		remainingNATs := findNATInstancesInState(t, ec2Client, vpcID, []string{"pending", "running"})
		require.Len(t, remainingNATs, 1, "only healthy NAT should remain after rollback")
		require.Equal(t, healthyNatID, aws.StringValue(remainingNATs[0].InstanceId),
			"healthy NAT must remain active without replacement on rollback")
		require.Equal(t, healthyNatEIP, natPublicIP(remainingNATs[0]))
		assertRouteTableEntry(t, ec2Client, vpcID, remainingNATs[0])

		retry.DoWithRetry(t, "single NAT EIP after rollback", 12, 3*time.Second, func() (string, error) {
			out, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)),
						Values: []*string{aws.String(natTagValue)}},
				},
			})
			if err != nil {
				return "", err
			}
			if len(out.Addresses) != 1 {
				return "", fmt.Errorf("expected 1 NAT EIP after rollback, found %d", len(out.Addresses))
			}
			if aws.StringValue(out.Addresses[0].PublicIp) != healthyNatEIP {
				return "", fmt.Errorf("expected remaining EIP %s, got %s", healthyNatEIP, aws.StringValue(out.Addresses[0].PublicIp))
			}
			return "OK", nil
		})
	}) {
		return
	}

	// ── Phase 5: NAT replacement on AMI update ─────────────────────────

	if !runPhase("NATAMIUpgrade", func(t *testing.T) {
		if updatedNatAMI == "" {
			t.Skip("NAT_ZERO_TEST_UPDATED_NAT_AMI_ID not set")
		}
		require.NotEmpty(t, activeWorkloadID, "AMI update phase requires an active workload")

		currentNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "current NAT running with EIP")
		oldNatID := aws.StringValue(currentNat.InstanceId)
		oldNatAMI := aws.StringValue(currentNat.ImageId)
		oldSlot := natTagValueByKey(currentNat, "NatSlot")
		require.NotEmpty(t, oldNatID, "current NAT should have an instance id")
		require.NotEmpty(t, oldNatAMI, "current NAT should have an AMI id")
		if oldNatAMI == updatedNatAMI {
			t.Skipf("current NAT already uses target AMI %s", updatedNatAMI)
		}
		t.Logf("Updating NAT AMI from %s to %s (current slot=%s)", oldNatAMI, updatedNatAMI, oldSlot)

		applyStart := time.Now()
		opts.Vars["nat_ami_id"] = updatedNatAMI
		terraform.Apply(t, opts)
		record("Terraform apply (AMI update)", time.Since(applyStart))

		invokeTerminateStart := time.Now()
		invokeLambda(t, lambdaClient, lambdaName, map[string]string{
			"instance_id": activeWorkloadID,
			"state":       "running",
		})
		record("Lambda invoke (AMI update terminate)", time.Since(invokeTerminateStart))

		waitTermStart := time.Now()
		waitForInstanceTerminated(t, ec2Client, oldNatID)
		record("Wait for outdated NAT terminated", time.Since(waitTermStart))

		replacementStart := time.Now()
		replacementNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "replacement NAT running with EIP")
		record("Wait for replacement NAT running with EIP", time.Since(replacementStart))

		require.NotEqual(t, oldNatID, aws.StringValue(replacementNat.InstanceId), "replacement NAT should be a new instance")
		require.Equal(t, updatedNatAMI, aws.StringValue(replacementNat.ImageId), "replacement NAT should use updated AMI")
		require.Equal(t, expectedInstanceType, aws.StringValue(replacementNat.InstanceType), "replacement NAT should use configured nat_instance_type")
		if oldSlot != "" {
			assert.NotEqual(t, oldSlot, natTagValueByKey(replacementNat, "NatSlot"), "AMI upgrade should rotate back to the alternate slot")
		}
		assertRouteTableEntry(t, ec2Client, vpcID, replacementNat)
		assertLambdaLoggedConsoleReady(t, cwClient, logGroup, aws.StringValue(replacementNat.InstanceId), true)

		replacementEIP := natPublicIP(replacementNat)
		require.NotEmpty(t, replacementEIP, "replacement NAT should have a public IP")

		upgradeWorkloadStart := time.Now()
		upgradeWorkloadID := launchWorkload(t, ec2Client, privateSubnet, amiID, runID, profileName, queueURL)
		record("Launch workload instance (AMI update)", time.Since(upgradeWorkloadStart))
		activeWorkloadID = upgradeWorkloadID

		t.Log("Waiting for workload connectivity via replacement NAT (SQS)...")
		egressStart := time.Now()
		msg := waitForEgress(t, sqsClient, queueURL, 4*time.Minute)
		record("Wait for workload egress IP (AMI update)", time.Since(egressStart))
		require.Equal(t, replacementEIP, msg.EgressIP, "workload egress IP should match replacement NAT EIP")
	}) {
		return
	}

	// ── Phase 5b: StartInstances fallback via ModifyInstanceAttribute ───
	// Scales down to a stopped NAT, modifies its metadata to an unstartable
	// ARM64 instance type (AZ-unsupported or quota-exceeding), includes that
	// type in instance_types ahead of a compatible recovery type while keeping
	// t3.nano first (preserving ConfigVersion), and launches a workload.
	// Proves live on AWS that:
	//  1. StartInstances fails on the blocker type,
	//  2. startNAT attempts and skips incompatible t3.nano on ModifyInstanceAttribute,
	//  3. Lambda's ec2:ResourceTag-scoped ec2:ModifyInstanceAttribute resizes
	//     the exact same NAT instance in place to recoveryType and starts it,
	//  4. workloads regain internet egress via the resized NAT.

	if !runPhase("NATStartFallback", func(t *testing.T) {
		scaleDownStart := time.Now()
		terminateAllTestWorkloads(t, ec2Client, vpcID, runID)
		activeWorkloadID = ""

		var stoppedNat *ec2.Instance
		retry.DoWithRetry(t, "NAT stopped for start fallback", 100, 2*time.Second, func() (string, error) {
			nats := findNATInstancesInState(t, ec2Client, vpcID,
				[]string{"pending", "running", "stopping", "stopped"})
			if len(nats) == 0 {
				return "", fmt.Errorf("no NAT instances found")
			}
			for _, n := range nats {
				if state := aws.StringValue(n.State.Name); state != "stopped" {
					return "", fmt.Errorf("NAT %s still %s", aws.StringValue(n.InstanceId), state)
				}
			}
			stoppedNat = nats[0]
			return "OK", nil
		})
		retry.DoWithRetry(t, "EIPs released for start fallback", 20, 5*time.Second, func() (string, error) {
			out, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)),
						Values: []*string{aws.String(natTagValue)}},
				},
			})
			if err != nil {
				return "", err
			}
			if len(out.Addresses) > 0 {
				return "", fmt.Errorf("still %d NAT EIPs", len(out.Addresses))
			}
			return "OK", nil
		})
		record("Scale down NAT before start fallback", time.Since(scaleDownStart))

		stoppedNatID := aws.StringValue(stoppedNat.InstanceId)
		stoppedNatAZ := aws.StringValue(stoppedNat.Placement.AvailabilityZone)
		stoppedNatOrigType := aws.StringValue(stoppedNat.InstanceType)
		require.NotEmpty(t, stoppedNatID)
		require.NotEmpty(t, stoppedNatAZ)

		// Discover verified unstartable ARM64 candidates first (read-only),
		// then update Lambda's INSTANCE_TYPES to ["t3.nano", blockerType, stoppedNatOrigType]
		// BEFORE calling ModifyInstanceAttribute. Keeping stoppedNatOrigType
		// alongside blockerType guarantees that any in-flight EventBridge event
		// (e.g. a previously terminated workload hitting shutting-down/terminated)
		// sees the stopped NAT as current config both before and after the resize.
		blockerCandidates := findUnstartableARM64Candidates(t, sess, ec2Client, stoppedNatAZ)
		if len(blockerCandidates) == 0 {
			t.Skipf("no safe unstartable ARM64 blocker type available in %s for live StartInstances fallback test", stoppedNatAZ)
		}

		recoveryType := stoppedNatOrigType
		var blockerType string
		applyStart := time.Now()
		for _, cand := range blockerCandidates {
			opts.Vars["nat_instance_types"] = []string{"t3.nano", cand.name, recoveryType}
			terraform.Apply(t, opts)
			if tryModifyStoppedNATType(t, ec2Client, stoppedNatID, cand) {
				blockerType = cand.name
				break
			}
		}
		record("Terraform apply + modify stopped NAT (start fallback)", time.Since(applyStart))
		if blockerType == "" {
			t.Skipf("no verified unstartable ARM64 blocker type accepted by ModifyInstanceAttribute on %s", stoppedNatID)
		}
		t.Logf("Testing StartInstances fallback on stopped NAT %s (%s): %s -> %s (with t3.nano first to preserve ConfigVersion)",
			stoppedNatID, stoppedNatAZ, blockerType, recoveryType)

		// Confirm a no-workload sweep leaves the stopped blocker NAT intact.
		invokeLambda(t, lambdaClient, lambdaName, map[string]string{"action": "sweep"})
		descOut, err := ec2Client.DescribeInstances(&ec2.DescribeInstancesInput{
			InstanceIds: []*string{aws.String(stoppedNatID)},
		})
		require.NoError(t, err)
		require.Len(t, descOut.Reservations, 1)
		require.Len(t, descOut.Reservations[0].Instances, 1)
		preStartInst := descOut.Reservations[0].Instances[0]
		require.Equal(t, "stopped", aws.StringValue(preStartInst.State.Name),
			"stopped NAT %s should stay stopped while idle", stoppedNatID)
		require.Equal(t, blockerType, aws.StringValue(preStartInst.InstanceType),
			"stopped NAT %s should still have blocker type %s before restart", stoppedNatID, blockerType)

		wlStart := time.Now()
		startFallbackWorkloadID := launchWorkload(t, ec2Client, privateSubnet, amiID, runID, profileName, queueURL)
		record("Launch workload instance (start fallback)", time.Since(wlStart))
		activeWorkloadID = startFallbackWorkloadID

		restartStart := time.Now()
		restartedNat := waitForRunningNATWithEIP(t, ec2Client, vpcID, "resized NAT running with EIP")
		record("Wait for start-fallback NAT running with EIP", time.Since(restartStart))

		require.Equal(t, stoppedNatID, aws.StringValue(restartedNat.InstanceId),
			"startNAT fallback must resize and start the existing NAT in place, not replace it")
		require.Equal(t, recoveryType, aws.StringValue(restartedNat.InstanceType),
			"NAT %s should be resized in place from %s to %s", stoppedNatID, blockerType, recoveryType)
		assertRouteTableEntry(t, ec2Client, vpcID, restartedNat)

		// Verify CloudWatch logs prove the full StartInstances -> ModifyInstanceAttribute fallback chain ran.
		failStartLine := waitForLambdaLog(t, cwClient, logGroup, fmt.Sprintf("Failed to start %s:", stoppedNatID))
		t.Logf("Confirmed initial StartInstances failure log: %s", failStartLine)
		skipT3Line := waitForLambdaLog(t, cwClient, logGroup, fmt.Sprintf("Failed to modify NAT %s instance type to t3.nano:", stoppedNatID))
		t.Logf("Confirmed incompatible ModifyInstanceAttribute skip log: %s", skipT3Line)
		startedLine := waitForLambdaLog(t, cwClient, logGroup, fmt.Sprintf("Started NAT %s in %s with fallback instance type %s", stoppedNatID, stoppedNatAZ, recoveryType))
		t.Logf("Confirmed fallback StartInstances success log: %s", startedLine)

		egressStart := time.Now()
		msg := waitForEgress(t, sqsClient, queueURL, 4*time.Minute)
		record("Wait for workload egress IP (start fallback)", time.Since(egressStart))
		require.NotEmpty(t, msg.EgressIP, "workload should have internet connectivity via start-fallback NAT")
		t.Logf("Confirmed workload egress %s via in-place resized NAT %s (%s)", msg.EgressIP, stoppedNatID, recoveryType)
	}) {
		return
	}

	// ── Phase 6: Cleanup action ─────────────────────────────────────────

	runPhase("CleanupAction", func(t *testing.T) {
		// Terminate all test workloads before cleanup to match production
		// destroy ordering where Terraform deletes the EventBridge target
		// (stopping new events) before invoking the cleanup Lambda.
		// Without this, EventBridge delivers NAT terminated events to the
		// reconciler which sees running workloads and creates new NATs.
		termWlStart := time.Now()
		terminateAllTestWorkloads(t, ec2Client, vpcID, runID)
		record("Terminate workloads before cleanup", time.Since(termWlStart))

		t.Log("Invoking Lambda with cleanup action...")
		cleanupStart := time.Now()
		invokeLambda(t, lambdaClient, lambdaName, map[string]string{"action": "cleanup"})
		record("Lambda invoke (cleanup)", time.Since(cleanupStart))

		// Verify NAT instances are terminated.
		t.Log("Verifying NAT instances terminated...")
		natTermStart := time.Now()
		retry.DoWithRetry(t, "NAT terminated", 40, 5*time.Second, func() (string, error) {
			// Wait for fully terminated (not just absent from pending/running)
			// so ENIs are released before terraform destroy tries to delete them.
			nats := findNATInstancesInState(t, ec2Client, vpcID,
				[]string{"pending", "running", "shutting-down", "stopping", "stopped"})
			if len(nats) > 0 {
				return "", fmt.Errorf("still %d NAT instances (%s)",
					len(nats), aws.StringValue(nats[0].State.Name))
			}
			return "OK", nil
		})
		record("Wait for NAT terminated", time.Since(natTermStart))

		// Verify EIPs are released.
		t.Log("Verifying EIPs released...")
		eipStart := time.Now()
		retry.DoWithRetry(t, "EIPs released", 10, 5*time.Second, func() (string, error) {
			out, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)),
						Values: []*string{aws.String(natTagValue)}},
				},
			})
			if err != nil {
				return "", err
			}
			if len(out.Addresses) > 0 {
				return "", fmt.Errorf("still %d NAT EIPs", len(out.Addresses))
			}
			return "OK", nil
		})
		record("Wait for EIPs released", time.Since(eipStart))
		t.Log("Cleanup action verified: NAT instances terminated and EIPs released")
	})

	// terraform destroy runs via deferred cleanup — should succeed cleanly
	// since the cleanup action already removed Lambda-created resources.
}

// ── Lambda helpers ────────────────────────────────────────────────────────

// invokeLambdaRaw calls the nat-zero Lambda with retries on concurrency
// throttling and returns the raw output without failing on FunctionError.
func invokeLambdaRaw(t *testing.T, client *lambda.Lambda, funcName string, payload map[string]string) (*lambda.InvokeOutput, error) {
	t.Helper()
	body, _ := json.Marshal(payload)
	var out *lambda.InvokeOutput
	_, err := retry.DoWithRetryE(t, "lambda invoke", 30, 3*time.Second, func() (string, error) {
		var invokeErr error
		out, invokeErr = client.Invoke(&lambda.InvokeInput{
			FunctionName: aws.String(funcName),
			Payload:      body,
			LogType:      aws.String("Tail"),
		})
		if invokeErr == nil {
			return "OK", nil
		}
		if isLambdaConcurrencyThrottle(invokeErr) {
			return "", invokeErr
		}
		return "", retry.FatalError{Underlying: invokeErr}
	})
	if err != nil {
		return nil, err
	}
	if out.LogResult != nil {
		logBytes, _ := base64.StdEncoding.DecodeString(aws.StringValue(out.LogResult))
		for _, line := range strings.Split(string(logBytes), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "REPORT") {
				t.Logf("[LAMBDA REPORT] %s", trimmed)
			}
		}
	}
	return out, nil
}

// invokeLambda calls the nat-zero Lambda with the given payload. Requests log
// tailing to capture and display the Lambda REPORT line.
func invokeLambda(t *testing.T, client *lambda.Lambda, funcName string, payload map[string]string) {
	t.Helper()
	out, err := invokeLambdaRaw(t, client, funcName, payload)
	require.NoError(t, err, "Lambda invocation failed")
	if out.FunctionError != nil {
		t.Fatalf("Lambda returned error (%s): %s",
			aws.StringValue(out.FunctionError), string(out.Payload))
	}
	t.Logf("Lambda invoked: %v", payload)
}

// invokeLambdaExpectError calls the nat-zero Lambda and asserts that it
// returns a FunctionError (e.g. refusing cutover on an unhealthy replacement).
func invokeLambdaExpectError(t *testing.T, client *lambda.Lambda, funcName string, payload map[string]string) string {
	t.Helper()
	out, err := invokeLambdaRaw(t, client, funcName, payload)
	require.NoError(t, err, "Lambda invocation failed")
	require.NotNil(t, out.FunctionError, "expected Lambda FunctionError, got success payload=%s", string(out.Payload))
	return string(out.Payload)
}

func isLambdaConcurrencyThrottle(err error) bool {
	var tooMany *lambda.TooManyRequestsException
	if errors.As(err, &tooMany) {
		return aws.StringValue(tooMany.Reason) == "ReservedFunctionConcurrentInvocationLimitExceeded" ||
			strings.Contains(err.Error(), "ReservedFunctionConcurrentInvocationLimitExceeded")
	}
	awsErr, ok := err.(awserr.Error)
	if !ok || awsErr.Code() != "TooManyRequestsException" {
		return false
	}
	return strings.Contains(err.Error(), "ReservedFunctionConcurrentInvocationLimitExceeded")
}

// dumpLambdaLogs prints recent Lambda CloudWatch log events for post-mortem debugging.
func dumpLambdaLogs(t *testing.T, client *cloudwatchlogs.CloudWatchLogs, logGroup string) {
	t.Helper()
	t.Logf("=== Lambda logs from %s ===", logGroup)
	streams, err := client.DescribeLogStreams(&cloudwatchlogs.DescribeLogStreamsInput{
		LogGroupName: aws.String(logGroup),
		OrderBy:      aws.String("LastEventTime"),
		Descending:   aws.Bool(true),
		Limit:        aws.Int64(5),
	})
	if err != nil || len(streams.LogStreams) == 0 {
		t.Log("No log streams found")
		return
	}
	for _, stream := range streams.LogStreams {
		t.Logf("--- stream: %s ---", aws.StringValue(stream.LogStreamName))
		events, err := client.GetLogEvents(&cloudwatchlogs.GetLogEventsInput{
			LogGroupName:  aws.String(logGroup),
			LogStreamName: stream.LogStreamName,
			StartFromHead: aws.Bool(true),
			Limit:         aws.Int64(500),
		})
		if err != nil {
			t.Logf("Warning: could not read log events: %v", err)
			continue
		}
		for _, e := range events.Events {
			t.Logf("  [%s] %s",
				time.UnixMilli(aws.Int64Value(e.Timestamp)).UTC().Format("15:04:05"),
				strings.TrimSpace(aws.StringValue(e.Message)))
		}
	}
	t.Log("=== End Lambda logs ===")
}

// ── IAM (workload needs sqs:SendMessage for connectivity reporting) ──────

func createWorkloadProfile(t *testing.T, client *iam.IAM, runID string) string {
	t.Helper()
	name := fmt.Sprintf("nat-test-wl-%s", runID)
	tags := []*iam.Tag{{Key: aws.String(testTagKey), Value: aws.String(runID)}}

	_, err := client.CreateRole(&iam.CreateRoleInput{
		RoleName: aws.String(name),
		Tags:     tags,
		AssumeRolePolicyDocument: aws.String(`{
			"Version":"2012-10-17",
			"Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]
		}`),
	})
	require.NoError(t, err)

	_, err = client.PutRolePolicy(&iam.PutRolePolicyInput{
		RoleName:   aws.String(name),
		PolicyName: aws.String("sqs-send"),
		PolicyDocument: aws.String(`{
			"Version":"2012-10-17",
			"Statement":[{"Effect":"Allow","Action":"sqs:SendMessage","Resource":"*"}]
		}`),
	})
	require.NoError(t, err)

	_, err = client.CreateInstanceProfile(&iam.CreateInstanceProfileInput{
		InstanceProfileName: aws.String(name),
		Tags:                tags,
	})
	require.NoError(t, err)

	_, err = client.AddRoleToInstanceProfile(&iam.AddRoleToInstanceProfileInput{
		InstanceProfileName: aws.String(name),
		RoleName:            aws.String(name),
	})
	require.NoError(t, err)
	return name
}

func deleteWorkloadProfile(t *testing.T, client *iam.IAM, runID string) {
	t.Helper()
	name := fmt.Sprintf("nat-test-wl-%s", runID)
	client.RemoveRoleFromInstanceProfile(&iam.RemoveRoleFromInstanceProfileInput{
		InstanceProfileName: aws.String(name), RoleName: aws.String(name),
	})
	client.DeleteInstanceProfile(&iam.DeleteInstanceProfileInput{
		InstanceProfileName: aws.String(name),
	})
	client.DeleteRolePolicy(&iam.DeleteRolePolicyInput{
		RoleName: aws.String(name), PolicyName: aws.String("sqs-send"),
	})
	client.DeleteRole(&iam.DeleteRoleInput{RoleName: aws.String(name)})
	t.Logf("Deleted IAM profile %s", name)
}

// ── EC2 helpers ──────────────────────────────────────────────────────────

func getLatestAL2023AMI(t *testing.T, c *ec2.EC2) string {
	t.Helper()
	out, err := c.DescribeImages(&ec2.DescribeImagesInput{
		Owners: []*string{aws.String("amazon")},
		Filters: []*ec2.Filter{
			{Name: aws.String("name"), Values: []*string{aws.String("al2023-ami-2023*-arm64")}},
			{Name: aws.String("state"), Values: []*string{aws.String("available")}},
		},
	})
	require.NoError(t, err)
	var latest *ec2.Image
	for _, img := range out.Images {
		if strings.Contains(aws.StringValue(img.Name), "minimal") {
			continue
		}
		if latest == nil || aws.StringValue(img.CreationDate) > aws.StringValue(latest.CreationDate) {
			latest = img
		}
	}
	require.NotNil(t, latest, "no standard AL2023 ARM64 AMI found")
	return aws.StringValue(latest.ImageId)
}

func findNATInstances(t *testing.T, c *ec2.EC2, vpcID string) []*ec2.Instance {
	t.Helper()
	return findNATInstancesInState(t, c, vpcID, []string{"pending", "running"})
}

func findNATInstancesInState(t *testing.T, c *ec2.EC2, vpcID string, states []string) []*ec2.Instance {
	t.Helper()
	stateValues := make([]*string, len(states))
	for i, s := range states {
		stateValues[i] = aws.String(s)
	}
	out, err := c.DescribeInstances(&ec2.DescribeInstancesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)), Values: []*string{aws.String(natTagValue)}},
			{Name: aws.String("vpc-id"), Values: []*string{aws.String(vpcID)}},
			{Name: aws.String("instance-state-name"), Values: stateValues},
		},
	})
	require.NoError(t, err)
	var res []*ec2.Instance
	for _, r := range out.Reservations {
		res = append(res, r.Instances...)
	}
	return res
}

func findWorkloadsInState(t *testing.T, c *ec2.EC2, vpcID, runID string, states []string) []*ec2.Instance {
	t.Helper()
	stateValues := make([]*string, len(states))
	for i, s := range states {
		stateValues[i] = aws.String(s)
	}
	out, err := c.DescribeInstances(&ec2.DescribeInstancesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("vpc-id"), Values: []*string{aws.String(vpcID)}},
			{Name: aws.String("instance-state-name"), Values: stateValues},
			{Name: aws.String(fmt.Sprintf("tag:%s", testTagKey)), Values: []*string{aws.String(runID)}},
		},
	})
	require.NoError(t, err)
	var res []*ec2.Instance
	for _, r := range out.Reservations {
		res = append(res, r.Instances...)
	}
	return res
}

func waitForRunningNATWithEIP(t *testing.T, c *ec2.EC2, vpcID, description string) *ec2.Instance {
	t.Helper()

	var natInstance *ec2.Instance
	retry.DoWithRetry(t, description, 100, 2*time.Second, func() (string, error) {
		nats := findNATInstances(t, c, vpcID)
		for _, n := range nats {
			if aws.StringValue(n.State.Name) == "running" && natPublicIP(n) != "" {
				natInstance = n
				return "OK", nil
			}
			if aws.StringValue(n.State.Name) == "running" {
				return "", fmt.Errorf("NAT running but no EIP yet")
			}
		}
		return "", fmt.Errorf("no running NAT (%d found)", len(nats))
	})
	return natInstance
}

func waitForInstanceTerminated(t *testing.T, c *ec2.EC2, instanceID string) {
	t.Helper()

	retry.DoWithRetry(t, "instance terminated", 60, 2*time.Second, func() (string, error) {
		out, err := c.DescribeInstances(&ec2.DescribeInstancesInput{
			InstanceIds: []*string{aws.String(instanceID)},
		})
		if err != nil {
			return "", err
		}
		if len(out.Reservations) == 0 || len(out.Reservations[0].Instances) == 0 {
			return "OK", nil
		}
		state := aws.StringValue(out.Reservations[0].Instances[0].State.Name)
		if state == ec2.InstanceStateNameTerminated {
			return "OK", nil
		}
		return "", fmt.Errorf("instance %s still %s", instanceID, state)
	})
}

func natPublicIP(nat *ec2.Instance) string {
	for _, eni := range nat.NetworkInterfaces {
		if aws.Int64Value(eni.Attachment.DeviceIndex) == 0 && eni.Association != nil {
			return aws.StringValue(eni.Association.PublicIp)
		}
	}
	return ""
}

func natTagValueByKey(nat *ec2.Instance, key string) string {
	for _, tag := range nat.Tags {
		if aws.StringValue(tag.Key) == key {
			return aws.StringValue(tag.Value)
		}
	}
	return ""
}

func launchWorkload(t *testing.T, c *ec2.EC2, subnet, ami, runID, profile, queueURL string) string {
	t.Helper()
	return launchWorkloadWithUserData(t, c, subnet, ami, runID, profile, userDataScript(queueURL))
}

func launchWorkloadWithUserData(t *testing.T, c *ec2.EC2, subnet, ami, runID, profile, encodedUserData string) string {
	t.Helper()
	out, err := c.RunInstances(&ec2.RunInstancesInput{
		ImageId:      aws.String(ami),
		InstanceType: aws.String("t4g.nano"),
		SubnetId:     aws.String(subnet),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
		UserData:     aws.String(encodedUserData),
		IamInstanceProfile: &ec2.IamInstanceProfileSpecification{
			Name: aws.String(profile),
		},
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("instance"),
			Tags: []*ec2.Tag{
				{Key: aws.String("Name"), Value: aws.String("nat-zero-test-workload")},
				{Key: aws.String(testTagKey), Value: aws.String(runID)},
			},
		}},
	})
	require.NoError(t, err)
	return aws.StringValue(out.Instances[0].InstanceId)
}

// cutoverMessage is the JSON payload sent by the continuous cutover probe workload.
type cutoverMessage struct {
	Type                   string `json:"type"`
	InstanceID             string `json:"instance_id"`
	OldIP                  string `json:"old_ip"`
	NewIP                  string `json:"new_ip"`
	TotalProbes            int    `json:"total_probes"`
	SucceededProbes        int    `json:"succeeded_probes"`
	FailedProbes           int    `json:"failed_probes"`
	MaxConsecutiveFailures int    `json:"max_consecutive_failures"`
	MaxOutageMs            int64  `json:"max_outage_ms"`
	NewIPStreak            int    `json:"new_ip_streak"`
	CutoverComplete        bool   `json:"cutover_complete"`
}

func waitForCutoverMessage(t *testing.T, client *sqs.SQS, queueURL, expectedType string, timeout time.Duration) cutoverMessage {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := client.ReceiveMessage(&sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(queueURL),
			MaxNumberOfMessages: aws.Int64(1),
			WaitTimeSeconds:     aws.Int64(20),
		})
		require.NoError(t, err)
		if len(out.Messages) > 0 {
			client.DeleteMessage(&sqs.DeleteMessageInput{
				QueueUrl:      aws.String(queueURL),
				ReceiptHandle: out.Messages[0].ReceiptHandle,
			})
			var msg cutoverMessage
			require.NoError(t, json.Unmarshal([]byte(aws.StringValue(out.Messages[0].Body)), &msg))
			if msg.Type == expectedType {
				return msg
			}
			t.Logf("Ignoring SQS message of type %q while waiting for %q", msg.Type, expectedType)
		}
	}
	t.Fatalf("timed out waiting for %q message on SQS queue %s", expectedType, queueURL)
	return cutoverMessage{} // unreachable
}

// egressMessage is the JSON payload the workload sends to SQS on connectivity.
type egressMessage struct {
	InstanceID  string `json:"instance_id"`
	EgressIP    string `json:"egress_ip"`
	BootMs      int64  `json:"boot_ms"`
	ConnectedMs int64  `json:"connected_ms"`
}

// waitForEgress uses SQS long polling to wait for a workload to report its
// egress IP. Returns near-instantly when the message arrives instead of
// polling EC2 tags every 5 seconds.
func waitForEgress(t *testing.T, client *sqs.SQS, queueURL string, timeout time.Duration) egressMessage {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := client.ReceiveMessage(&sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(queueURL),
			MaxNumberOfMessages: aws.Int64(1),
			WaitTimeSeconds:     aws.Int64(20),
		})
		require.NoError(t, err)
		if len(out.Messages) > 0 {
			// Delete the message so it doesn't interfere with the next phase.
			client.DeleteMessage(&sqs.DeleteMessageInput{
				QueueUrl:      aws.String(queueURL),
				ReceiptHandle: out.Messages[0].ReceiptHandle,
			})
			var msg egressMessage
			require.NoError(t, json.Unmarshal([]byte(aws.StringValue(out.Messages[0].Body)), &msg))
			return msg
		}
	}
	t.Fatalf("timed out waiting for egress message on SQS queue %s", queueURL)
	return egressMessage{} // unreachable
}

func terminateAllTestWorkloads(t *testing.T, ec2Client *ec2.EC2, vpcID, runID string) {
	t.Helper()
	wlOut, err := ec2Client.DescribeInstances(&ec2.DescribeInstancesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String(fmt.Sprintf("tag:%s", testTagKey)), Values: []*string{aws.String(runID)}},
			{Name: aws.String("instance-state-name"), Values: []*string{
				aws.String("pending"), aws.String("running"),
				aws.String("stopping"), aws.String("stopped"),
			}},
		},
	})
	require.NoError(t, err)
	var wlIDs []*string
	for _, r := range wlOut.Reservations {
		for _, i := range r.Instances {
			wlIDs = append(wlIDs, i.InstanceId)
		}
	}
	if len(wlIDs) == 0 {
		return
	}
	t.Logf("Terminating %d workload(s)", len(wlIDs))
	_, err = ec2Client.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: wlIDs})
	require.NoError(t, err)
	// Wait until workloads leave pending/running so the reconciler
	// won't see them as active. Don't wait for full termination
	// (which takes 90+ seconds) — shutting-down is sufficient.
	retry.DoWithRetry(t, "workloads not active", 30, 2*time.Second, func() (string, error) {
		active := findWorkloadsInState(t, ec2Client, vpcID, runID, []string{"pending", "running"})
		if len(active) > 0 {
			return "", fmt.Errorf("still %d active workloads", len(active))
		}
		return "OK", nil
	})
}

type arm64Candidate struct {
	name  string
	vcpus int64
}

func listOfferedInstanceTypes(t *testing.T, c *ec2.EC2, locationType, location string) map[string]bool {
	t.Helper()
	input := &ec2.DescribeInstanceTypeOfferingsInput{
		LocationType: aws.String(locationType),
	}
	if location != "" {
		input.Filters = []*ec2.Filter{
			{Name: aws.String("location"), Values: []*string{aws.String(location)}},
		}
	}
	offered := map[string]bool{}
	err := c.DescribeInstanceTypeOfferingsPages(input, func(page *ec2.DescribeInstanceTypeOfferingsOutput, _ bool) bool {
		for _, o := range page.InstanceTypeOfferings {
			if name := aws.StringValue(o.InstanceType); name != "" {
				offered[name] = true
			}
		}
		return true
	})
	require.NoError(t, err, "DescribeInstanceTypeOfferings failed (%s=%s)", locationType, location)
	return offered
}

func listCompatibleARM64NATTypes(t *testing.T, c *ec2.EC2) []arm64Candidate {
	t.Helper()
	var res []arm64Candidate
	err := c.DescribeInstanceTypesPages(&ec2.DescribeInstanceTypesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("processor-info.supported-architecture"), Values: []*string{aws.String("arm64")}},
			{Name: aws.String("bare-metal"), Values: []*string{aws.String("false")}},
		},
	}, func(page *ec2.DescribeInstanceTypesOutput, _ bool) bool {
		for _, info := range page.InstanceTypes {
			if !isCompatibleARM64NATResizeTarget(info) {
				continue
			}
			res = append(res, arm64Candidate{
				name:  aws.StringValue(info.InstanceType),
				vcpus: aws.Int64Value(info.VCpuInfo.DefaultVCpus),
			})
		}
		return true
	})
	require.NoError(t, err, "DescribeInstanceTypes failed")
	sort.Slice(res, func(i, j int) bool {
		if res[i].vcpus != res[j].vcpus {
			return res[i].vcpus < res[j].vcpus
		}
		return res[i].name < res[j].name
	})
	return res
}

func isCompatibleARM64NATResizeTarget(info *ec2.InstanceTypeInfo) bool {
	if info == nil || aws.BoolValue(info.BareMetal) || info.VCpuInfo == nil || aws.Int64Value(info.VCpuInfo.DefaultVCpus) <= 0 {
		return false
	}
	if info.NetworkInfo == nil || aws.Int64Value(info.NetworkInfo.MaximumNetworkInterfaces) < 2 {
		return false
	}
	ena := aws.StringValue(info.NetworkInfo.EnaSupport)
	if ena != "required" && ena != "supported" {
		return false
	}
	if info.EbsInfo == nil || aws.StringValue(info.EbsInfo.NvmeSupport) != "required" {
		return false
	}
	hasHVM := false
	for _, vt := range info.SupportedVirtualizationTypes {
		if aws.StringValue(vt) == "hvm" {
			hasHVM = true
			break
		}
	}
	hasEBS := false
	for _, rt := range info.SupportedRootDeviceTypes {
		if aws.StringValue(rt) == "ebs" {
			hasEBS = true
			break
		}
	}
	return hasHVM && hasEBS
}

type blockerCandidate struct {
	name   string
	reason string
}

// findUnstartableARM64Candidates returns verified ARM64 Nitro VM instance types
// that EC2 will reject on StartInstances:
//  1. Primary: ARM64 Nitro VM types offered in the region but NOT in az
//     (StartInstances fails with Unsupported; zero cost/quota risk).
//  2. Backup: ARM64 Nitro VM types in az whose vCPUs strictly exceed the
//     account's live Service Quotas limit (StartInstances fails with
//     VcpuLimitExceeded), only included when verified via servicequotas.
func findUnstartableARM64Candidates(t *testing.T, sess *session.Session, ec2Client *ec2.EC2, az string) []blockerCandidate {
	t.Helper()

	regionOffered := listOfferedInstanceTypes(t, ec2Client, "region", "")
	azOffered := listOfferedInstanceTypes(t, ec2Client, "availability-zone", az)
	arm64Types := listCompatibleARM64NATTypes(t, ec2Client)

	var candidates []blockerCandidate

	// Tier 1: ARM64 Nitro VM offered in the region, NOT offered in this AZ.
	for _, cand := range arm64Types {
		if !regionOffered[cand.name] || azOffered[cand.name] {
			continue
		}
		candidates = append(candidates, blockerCandidate{
			name:   cand.name,
			reason: fmt.Sprintf("not offered in %s", az),
		})
		if len(candidates) >= 10 {
			break
		}
	}

	// Tier 2: Quota-verified ARM64 Nitro VM in this AZ whose vCPU count
	// strictly exceeds the account's On-Demand Service Quota.
	sqClient := servicequotas.New(sess)
	quotaChecks := []struct {
		code     string
		label    string
		prefixes []string
	}{
		{
			code:     "L-DB2E81BA",
			label:    "On-Demand G/VT vCPU quota",
			prefixes: []string{"g5g."},
		},
		{
			code:     "L-1216C47A",
			label:    "On-Demand Standard vCPU quota",
			prefixes: []string{"c8g.", "c8gn.", "m8g.", "r8g.", "c7g.", "c7gn.", "m7g.", "r7g."},
		},
	}
	for _, qc := range quotaChecks {
		out, err := sqClient.GetServiceQuota(&servicequotas.GetServiceQuotaInput{
			ServiceCode: aws.String("ec2"),
			QuotaCode:   aws.String(qc.code),
		})
		if err != nil || out.Quota == nil || out.Quota.Value == nil {
			t.Logf("Skipping %s (%s) check: %v", qc.label, qc.code, err)
			continue
		}
		limit := aws.Float64Value(out.Quota.Value)
		for _, cand := range arm64Types {
			if !azOffered[cand.name] || float64(cand.vcpus) <= limit {
				continue
			}
			matchedPrefix := false
			for _, p := range qc.prefixes {
				if strings.HasPrefix(cand.name, p) {
					matchedPrefix = true
					break
				}
			}
			if !matchedPrefix {
				continue
			}
			candidates = append(candidates, blockerCandidate{
				name:   cand.name,
				reason: fmt.Sprintf("%d vCPUs > %s %.0f", cand.vcpus, qc.label, limit),
			})
			break
		}
	}

	return candidates
}

func tryModifyStoppedNATType(t *testing.T, ec2Client *ec2.EC2, instanceID string, cand blockerCandidate) bool {
	t.Helper()
	_, err := ec2Client.ModifyInstanceAttribute(&ec2.ModifyInstanceAttributeInput{
		InstanceId:   aws.String(instanceID),
		InstanceType: &ec2.AttributeValue{Value: aws.String(cand.name)},
	})
	if err != nil {
		t.Logf("Start-fallback blocker candidate %s (%s) rejected by ModifyInstanceAttribute: %v", cand.name, cand.reason, err)
		var awsErr awserr.Error
		if errors.As(err, &awsErr) && awsErr.Code() == "UnauthorizedOperation" {
			require.NoError(t, err, "NatZeroIntTestRole lacks ec2:ModifyInstanceAttribute on %s", instanceID)
		}
		return false
	}
	t.Logf("Modified stopped NAT %s to verified unstartable ARM64 type %s (%s)", instanceID, cand.name, cand.reason)
	return true
}

func waitForLambdaLog(t *testing.T, cwClient *cloudwatchlogs.CloudWatchLogs, logGroup, wantSubstring string) string {
	t.Helper()
	var matchedLine string
	retry.DoWithRetry(t, fmt.Sprintf("Lambda log %q", wantSubstring), 15, 2*time.Second, func() (string, error) {
		streams, err := cwClient.DescribeLogStreams(&cloudwatchlogs.DescribeLogStreamsInput{
			LogGroupName: aws.String(logGroup),
			OrderBy:      aws.String("LastEventTime"),
			Descending:   aws.Bool(true),
			Limit:        aws.Int64(5),
		})
		if err != nil {
			return "", err
		}
		for _, stream := range streams.LogStreams {
			events, err := cwClient.GetLogEvents(&cloudwatchlogs.GetLogEventsInput{
				LogGroupName:  aws.String(logGroup),
				LogStreamName: stream.LogStreamName,
				StartFromHead: aws.Bool(false),
				Limit:         aws.Int64(200),
			})
			if err != nil {
				continue
			}
			for _, e := range events.Events {
				msg := strings.TrimSpace(aws.StringValue(e.Message))
				if strings.Contains(msg, wantSubstring) {
					matchedLine = msg
					return "OK", nil
				}
			}
		}
		return "", fmt.Errorf("Lambda log %q not yet found in %s", wantSubstring, logGroup)
	})
	return matchedLine
}

func assertLambdaLoggedConsoleReady(t *testing.T, cwClient *cloudwatchlogs.CloudWatchLogs, logGroup, instanceID string, requireExplicitSentinel bool) {
	t.Helper()
	wantPrefix := fmt.Sprintf("Replacement NAT %s reported SNAT ready on console:", instanceID)
	matchedLine := waitForLambdaLog(t, cwClient, logGroup, wantPrefix)
	if requireExplicitSentinel {
		require.Contains(t, matchedLine, "NAT_ZERO_SNAT_READY",
			"expected Lambda readiness log for %s to match explicit NAT_ZERO_SNAT_READY sentinel: %s", instanceID, matchedLine)
	}
	t.Logf("Confirmed Lambda console readiness log for %s: %s", instanceID, matchedLine)
}

func assertRouteTableEntry(t *testing.T, c *ec2.EC2, vpcID string, nat *ec2.Instance) {
	t.Helper()
	var privateENI string
	for _, eni := range nat.NetworkInterfaces {
		if aws.Int64Value(eni.Attachment.DeviceIndex) == 1 {
			privateENI = aws.StringValue(eni.NetworkInterfaceId)
		}
	}
	require.NotEmpty(t, privateENI)

	out, err := c.DescribeRouteTables(&ec2.DescribeRouteTablesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("vpc-id"), Values: []*string{aws.String(vpcID)}},
			{Name: aws.String("route.destination-cidr-block"), Values: []*string{aws.String("0.0.0.0/0")}},
		},
	})
	require.NoError(t, err)

	for _, rt := range out.RouteTables {
		for _, r := range rt.Routes {
			if aws.StringValue(r.DestinationCidrBlock) == "0.0.0.0/0" &&
				strings.EqualFold(aws.StringValue(r.NetworkInterfaceId), privateENI) {
				return
			}
		}
	}
	t.Errorf("no 0.0.0.0/0 route pointing to NAT private ENI %s", privateENI)
}

// ── Orphan detection ─────────────────────────────────────────────────────

// TestNoOrphanedResources searches for resources left behind by previous test
// runs. It runs last (Go runs tests in source order within a package) and
// reports any orphans so they can be cleaned up.
func TestNoOrphanedResources(t *testing.T) {
	sess := session.Must(session.NewSession(&aws.Config{Region: aws.String(awsRegion)}))
	ec2Client := ec2.New(sess)
	iamClient := iam.New(sess)
	lambdaClient := lambda.New(sess)
	cwClient := cloudwatchlogs.New(sess)
	sqsClient := sqs.New(sess)

	const testPrefix = "nat-test"
	checks := []struct {
		name    string
		checkFn func() []string
	}{
		{"Subnets", func() []string {
			out, err := ec2Client.DescribeSubnets(&ec2.DescribeSubnetsInput{
				Filters: []*ec2.Filter{
					{Name: aws.String("cidr-block"), Values: []*string{aws.String("172.31.128.0/24")}},
				},
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, s := range out.Subnets {
				found = append(found, fmt.Sprintf("Subnet %s (%s)",
					aws.StringValue(s.SubnetId), aws.StringValue(s.CidrBlock)))
			}
			return found
		}},
		{"ENIs", func() []string {
			out, err := ec2Client.DescribeNetworkInterfaces(&ec2.DescribeNetworkInterfacesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String("tag:Name"), Values: []*string{aws.String(testPrefix + "-*")}},
				},
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, e := range out.NetworkInterfaces {
				name := ""
				for _, tag := range e.TagSet {
					if aws.StringValue(tag.Key) == "Name" {
						name = aws.StringValue(tag.Value)
					}
				}
				found = append(found, fmt.Sprintf("ENI %s (%s, %s)",
					aws.StringValue(e.NetworkInterfaceId), name, aws.StringValue(e.Status)))
			}
			return found
		}},
		{"SecurityGroups", func() []string {
			out, err := ec2Client.DescribeSecurityGroups(&ec2.DescribeSecurityGroupsInput{
				Filters: []*ec2.Filter{
					{Name: aws.String("group-name"), Values: []*string{aws.String(testPrefix + "-*")}},
				},
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, sg := range out.SecurityGroups {
				found = append(found, fmt.Sprintf("SecurityGroup %s (%s)",
					aws.StringValue(sg.GroupId), aws.StringValue(sg.GroupName)))
			}
			return found
		}},
		{"LaunchTemplates", func() []string {
			out, err := ec2Client.DescribeLaunchTemplates(&ec2.DescribeLaunchTemplatesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String("launch-template-name"), Values: []*string{aws.String(testPrefix + "-*")}},
				},
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, lt := range out.LaunchTemplates {
				found = append(found, fmt.Sprintf("LaunchTemplate %s (%s)",
					aws.StringValue(lt.LaunchTemplateId), aws.StringValue(lt.LaunchTemplateName)))
			}
			return found
		}},
		{"EventBridgeRules", func() []string {
			out, err := cloudwatchevents.New(sess).ListRules(&cloudwatchevents.ListRulesInput{
				NamePrefix: aws.String(testPrefix),
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, r := range out.Rules {
				found = append(found, fmt.Sprintf("EventBridgeRule %s", aws.StringValue(r.Name)))
			}
			return found
		}},
		{"Lambda", func() []string {
			var found []string
			var marker *string
			for {
				out, err := lambdaClient.ListFunctions(&lambda.ListFunctionsInput{Marker: marker})
				if err != nil {
					return nil
				}
				for _, fn := range out.Functions {
					name := aws.StringValue(fn.FunctionName)
					if strings.HasPrefix(name, testPrefix) {
						found = append(found, fmt.Sprintf("Lambda %s", name))
					}
				}
				if out.NextMarker == nil || aws.StringValue(out.NextMarker) == "" {
					break
				}
				marker = out.NextMarker
			}
			return found
		}},
		{"LogGroups", func() []string {
			out, err := cwClient.DescribeLogGroups(&cloudwatchlogs.DescribeLogGroupsInput{
				LogGroupNamePrefix: aws.String("/aws/lambda/" + testPrefix),
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, lg := range out.LogGroups {
				found = append(found, fmt.Sprintf("LogGroup %s", aws.StringValue(lg.LogGroupName)))
			}
			return found
		}},
		{"IAMRoles", func() []string {
			out, err := iamClient.ListRoles(&iam.ListRolesInput{})
			if err != nil {
				return nil
			}
			var found []string
			for _, r := range out.Roles {
				if strings.HasPrefix(aws.StringValue(r.RoleName), testPrefix) {
					found = append(found, fmt.Sprintf("IAMRole %s", aws.StringValue(r.RoleName)))
				}
			}
			return found
		}},
		{"IAMProfiles", func() []string {
			out, err := iamClient.ListInstanceProfiles(&iam.ListInstanceProfilesInput{})
			if err != nil {
				return nil
			}
			var found []string
			for _, p := range out.InstanceProfiles {
				if strings.HasPrefix(aws.StringValue(p.InstanceProfileName), testPrefix) {
					found = append(found, fmt.Sprintf("IAMInstanceProfile %s",
						aws.StringValue(p.InstanceProfileName)))
				}
			}
			return found
		}},
		{"EIPs", func() []string {
			out, err := ec2Client.DescribeAddresses(&ec2.DescribeAddressesInput{
				Filters: []*ec2.Filter{
					{Name: aws.String(fmt.Sprintf("tag:%s", natTagKey)),
						Values: []*string{aws.String(natTagValue)}},
					{Name: aws.String(fmt.Sprintf("tag:%s", testTagKey)),
						Values: []*string{aws.String("*")}},
				},
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, a := range out.Addresses {
				found = append(found, fmt.Sprintf("EIP %s (%s)",
					aws.StringValue(a.AllocationId), aws.StringValue(a.PublicIp)))
			}
			return found
		}},
		{"SQSQueues", func() []string {
			out, err := sqsClient.ListQueues(&sqs.ListQueuesInput{
				QueueNamePrefix: aws.String(testPrefix),
			})
			if err != nil {
				return nil
			}
			var found []string
			for _, u := range out.QueueUrls {
				found = append(found, fmt.Sprintf("SQSQueue %s", aws.StringValue(u)))
			}
			return found
		}},
	}

	var orphans []string
	for _, c := range checks {
		orphans = append(orphans, c.checkFn()...)
	}

	if len(orphans) > 0 {
		t.Log("Orphaned resources detected from previous test runs:")
		for _, o := range orphans {
			t.Logf("  - %s", o)
		}
		t.Errorf("found %d orphaned test resources — clean up manually or investigate failed runs", len(orphans))
	} else {
		t.Log("No orphaned test resources found")
	}
}
