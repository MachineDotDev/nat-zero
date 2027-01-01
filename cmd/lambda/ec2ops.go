package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	awslambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"
)

// Instance is a simplified EC2 instance representation.
type Instance struct {
	InstanceID        string
	InstanceType      string
	StateName         string
	VpcID             string
	AZ                string
	Tags              []ec2types.Tag
	NetworkInterfaces []ec2types.InstanceNetworkInterface
}

func instanceFromAPI(i ec2types.Instance) *Instance {
	var stateName string
	if i.State != nil {
		stateName = string(i.State.Name)
	}
	var az string
	if i.Placement != nil {
		az = aws.ToString(i.Placement.AvailabilityZone)
	}
	return &Instance{
		InstanceID:        aws.ToString(i.InstanceId),
		InstanceType:      string(i.InstanceType),
		StateName:         stateName,
		VpcID:             aws.ToString(i.VpcId),
		AZ:                az,
		Tags:              i.Tags,
		NetworkInterfaces: i.NetworkInterfaces,
	}
}

func hasTag(tags []ec2types.Tag, key, value string) bool {
	for _, t := range tags {
		if aws.ToString(t.Key) == key && aws.ToString(t.Value) == value {
			return true
		}
	}
	return false
}

func (h *Handler) getInstance(ctx context.Context, instanceID string) *Instance {
	resp, err := h.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil || len(resp.Reservations) == 0 || len(resp.Reservations[0].Instances) == 0 {
		return nil
	}
	return instanceFromAPI(resp.Reservations[0].Instances[0])
}

// --- Reconciliation queries ---

// findWorkloads returns all pending/running instances in the AZ that are not
// NAT instances and not ignored.
func (h *Handler) findWorkloads(ctx context.Context, az, vpc string) []*Instance {
	defer timed("find_workloads")()
	resp, err := h.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("availability-zone"), Values: []string{az}},
			{Name: aws.String("vpc-id"), Values: []string{vpc}},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running"}},
		},
	})
	if err != nil {
		log.Printf("Error finding workloads: %v", err)
		return nil
	}

	var workloads []*Instance
	for _, r := range resp.Reservations {
		for _, i := range r.Instances {
			inst := instanceFromAPI(i)
			if hasTag(inst.Tags, h.NATTagKey, h.NATTagValue) {
				continue
			}
			if hasTag(inst.Tags, h.IgnoreTagKey, h.IgnoreTagValue) {
				continue
			}
			workloads = append(workloads, inst)
		}
	}
	return workloads
}

// findNATs returns all NAT instances in an AZ (any non-terminated state).
func (h *Handler) findNATs(ctx context.Context, az, vpc string) []*Instance {
	defer timed("find_nats")()
	resp, err := h.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:" + h.NATTagKey), Values: []string{h.NATTagValue}},
			{Name: aws.String("availability-zone"), Values: []string{az}},
			{Name: aws.String("vpc-id"), Values: []string{vpc}},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
		},
	})
	if err != nil {
		log.Printf("Error finding NATs: %v", err)
		return nil
	}

	var nats []*Instance
	for _, r := range resp.Reservations {
		for _, i := range r.Instances {
			nats = append(nats, instanceFromAPI(i))
		}
	}
	return nats
}

// findEIPs returns all EIPs tagged for this AZ.
func (h *Handler) findEIPs(ctx context.Context, az string) []ec2types.Address {
	defer timed("find_eips")()
	resp, err := h.EC2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:" + h.NATTagKey), Values: []string{h.NATTagValue}},
			{Name: aws.String("tag:AZ"), Values: []string{az}},
		},
	})
	if err != nil {
		log.Printf("Error finding EIPs: %v", err)
		return nil
	}
	return resp.Addresses
}

// findConfiguredAZs returns the AZs that have a launch template configured.
func (h *Handler) findConfiguredAZs(ctx context.Context) ([]string, error) {
	defer timed("find_configured_azs")()
	resp, err := h.EC2.DescribeLaunchTemplates(ctx, &ec2.DescribeLaunchTemplatesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:VpcId"), Values: []string{h.TargetVPC}},
		},
	})
	if err != nil {
		log.Printf("Error finding configured AZs: %v", err)
		return nil, err
	}
	if len(resp.LaunchTemplates) == 0 {
		return nil, nil
	}

	var azs []string
	for _, lt := range resp.LaunchTemplates {
		for _, tag := range lt.Tags {
			if aws.ToString(tag.Key) == "AvailabilityZone" {
				azs = append(azs, aws.ToString(tag.Value))
			}
		}
	}
	return azs, nil
}

// queueSweep enqueues an asynchronous self-invocation to run a full sweep with
// Lambda's durable asynchronous retry queue.
func (h *Handler) queueSweep(ctx context.Context) error {
	if h.Lambda == nil || h.FunctionName == "" {
		return fmt.Errorf("async sweep requires Lambda client and FunctionName")
	}
	_, err := h.Lambda.Invoke(ctx, &awslambda.InvokeInput{
		FunctionName:   aws.String(h.FunctionName),
		InvocationType: awslambdatypes.InvocationTypeEvent,
		Payload:        []byte(`{"action":"sweep"}`),
	})
	if err != nil {
		log.Printf("Failed to queue async sweep on %s: %v", h.FunctionName, err)
		return err
	}
	log.Printf("Queued async sweep on %s", h.FunctionName)
	return nil
}

// --- Reconciliation actions ---

// terminateDuplicateNATs keeps the best NAT (prefer running) and terminates the rest.
// Returns the kept NAT as a single-element slice.
func (h *Handler) terminateDuplicateNATs(ctx context.Context, nats []*Instance) []*Instance {
	log.Printf("%d NAT instances found, deduplicating", len(nats))

	// Prefer running instances.
	var running []*Instance
	for _, n := range nats {
		if n.StateName == "pending" || n.StateName == "running" {
			running = append(running, n)
		}
	}
	keep := nats[0]
	if len(running) > 0 {
		keep = running[0]
	}

	for _, n := range nats {
		if n.InstanceID != keep.InstanceID {
			log.Printf("Terminating duplicate NAT %s", n.InstanceID)
			h.terminateInstance(ctx, n.InstanceID)
		}
	}
	return []*Instance{keep}
}

func (h *Handler) terminateInstance(ctx context.Context, instanceID string) {
	_, err := h.EC2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		log.Printf("Failed to terminate %s: %v", instanceID, err)
	}
}

func (h *Handler) instanceTypesForAZ(az string) []string {
	override := strings.TrimSpace(h.InstanceTypeByAZ[az])
	if override != "" {
		candidates := make([]string, 0, 1+len(h.InstanceTypes))
		candidates = append(candidates, override)
		for _, t := range h.InstanceTypes {
			if t = strings.TrimSpace(t); t != "" && t != override {
				candidates = append(candidates, t)
			}
		}
		return candidates
	}
	if len(h.InstanceTypes) > 0 {
		return h.InstanceTypes
	}
	if t := strings.TrimSpace(h.DefaultInstanceType); t != "" {
		return []string{t}
	}
	return nil
}

func (h *Handler) startInstance(ctx context.Context, instanceID string) error {
	_, err := h.EC2.StartInstances(ctx, &ec2.StartInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		log.Printf("Failed to start %s: %v", instanceID, err)
		return err
	}
	log.Printf("Started %s", instanceID)
	return nil
}

// startNAT starts a stopped NAT instance. If StartInstances fails with a
// capacity or instance-type error and alternative instance types are configured
// for the AZ, it resizes the stopped instance in place with
// ModifyInstanceAttribute and retries in preference order.
func (h *Handler) startNAT(ctx context.Context, az string, nat *Instance) error {
	err := h.startInstance(ctx, nat.InstanceID)
	if err == nil {
		return nil
	}
	if !isInstanceTypeFallbackError(ctx, err) {
		return err
	}

	candidates := h.instanceTypesForAZ(az)
	if len(candidates) == 0 {
		return err
	}

	lastErr := err
	triedFallback := false
	for _, instanceType := range candidates {
		if instanceType == "" || instanceType == nat.InstanceType {
			continue
		}
		triedFallback = true
		log.Printf("Retrying start of NAT %s in %s with fallback instance type %s", nat.InstanceID, az, instanceType)
		_, modErr := h.EC2.ModifyInstanceAttribute(ctx, &ec2.ModifyInstanceAttributeInput{
			InstanceId: aws.String(nat.InstanceID),
			InstanceType: &ec2types.AttributeValue{
				Value: aws.String(instanceType),
			},
		})
		if modErr != nil {
			log.Printf("Failed to modify NAT %s instance type to %s: %v", nat.InstanceID, instanceType, modErr)
			lastErr = modErr
			if !isInstanceTypeFallbackError(ctx, modErr) {
				return modErr
			}
			continue
		}
		startErr := h.startInstance(ctx, nat.InstanceID)
		if startErr == nil {
			log.Printf("Started NAT %s in %s with fallback instance type %s", nat.InstanceID, az, instanceType)
			return nil
		}
		lastErr = startErr
		if !isInstanceTypeFallbackError(ctx, startErr) {
			return startErr
		}
	}

	if triedFallback {
		log.Printf("All fallback instance types failed to start NAT %s in %s", nat.InstanceID, az)
	}
	return lastErr
}

func (h *Handler) stopInstance(ctx context.Context, instanceID string) {
	_, err := h.EC2.StopInstances(ctx, &ec2.StopInstancesInput{
		InstanceIds: []string{instanceID},
		Force:       aws.Bool(true),
	})
	if err != nil {
		log.Printf("Failed to stop %s: %v", instanceID, err)
	} else {
		log.Printf("Stopped %s", instanceID)
	}
}

// allocateAndAttachEIP allocates an EIP and associates it to the NAT's public ENI.
func (h *Handler) allocateAndAttachEIP(ctx context.Context, nat *Instance, az string) {
	defer timed("allocate_and_attach_eip")()

	eni := getPublicENI(nat)
	if eni == nil {
		log.Printf("No public ENI on %s", nat.InstanceID)
		return
	}

	eniID := aws.ToString(eni.NetworkInterfaceId)

	// If ENI already has an EIP (e.g. EIP tag query lagged), skip.
	if eni.Association != nil && aws.ToString(eni.Association.PublicIp) != "" {
		log.Printf("ENI %s already has EIP %s", eniID, aws.ToString(eni.Association.PublicIp))
		return
	}

	alloc, err := h.EC2.AllocateAddress(ctx, &ec2.AllocateAddressInput{
		Domain: ec2types.DomainTypeVpc,
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeElasticIp,
			Tags: []ec2types.Tag{
				{Key: aws.String("AZ"), Value: aws.String(az)},
				{Key: aws.String(h.NATTagKey), Value: aws.String(h.NATTagValue)},
				{Key: aws.String("Name"), Value: aws.String(fmt.Sprintf("nat-eip-%s", az))},
			},
		}},
	})
	if err != nil {
		log.Printf("Failed to allocate EIP: %v", err)
		return
	}
	allocID := aws.ToString(alloc.AllocationId)

	_, err = h.EC2.AssociateAddress(ctx, &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: aws.String(eniID),
	})
	if err != nil {
		log.Printf("Failed to associate EIP: %v", err)
		h.EC2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(allocID)})
		return
	}
	log.Printf("Attached EIP %s to %s", aws.ToString(alloc.PublicIp), eniID)
}

// releaseEIPs disassociates and releases a list of EIPs.
func (h *Handler) releaseEIPs(ctx context.Context, eips []ec2types.Address) {
	for _, addr := range eips {
		allocID := aws.ToString(addr.AllocationId)
		if addr.AssociationId != nil {
			_, err := h.EC2.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{
				AssociationId: addr.AssociationId,
			})
			if err != nil && !isErrCode(err, "InvalidAssociationID.NotFound") {
				log.Printf("Failed to disassociate EIP %s: %v", allocID, err)
			}
		}
		_, err := h.EC2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{
			AllocationId: aws.String(allocID),
		})
		if err != nil {
			log.Printf("Failed to release EIP %s: %v", allocID, err)
		} else {
			log.Printf("Released EIP %s", allocID)
		}
	}
}

// --- ENI helper ---

// getPublicENI returns the primary network interface (device index 0).
// For NAT instances launched via our templates, this is the public-facing ENI
// where the Elastic IP should be attached.
func getPublicENI(inst *Instance) *ec2types.InstanceNetworkInterface {
	for i := range inst.NetworkInterfaces {
		if aws.ToInt32(inst.NetworkInterfaces[i].Attachment.DeviceIndex) == 0 {
			return &inst.NetworkInterfaces[i]
		}
	}
	return nil
}

// --- Config version ---

func (h *Handler) isCurrentConfig(inst *Instance) bool {
	if h.ConfigVersion != "" {
		for _, t := range inst.Tags {
			if aws.ToString(t.Key) == "ConfigVersion" {
				if aws.ToString(t.Value) != h.ConfigVersion {
					return false
				}
				break
			}
		}
	}

	if inst.InstanceType != "" && (inst.AZ != "" || len(h.InstanceTypeByAZ) == 0) {
		candidates := h.instanceTypesForAZ(inst.AZ)
		if len(candidates) > 0 {
			for _, c := range candidates {
				if c == inst.InstanceType {
					return true
				}
			}
			return false
		}
	}

	return true
}

// --- NAT lifecycle helpers ---

func (h *Handler) resolveLT(ctx context.Context, az, vpc string) (string, int64, error) {
	defer timed("resolve_lt")()
	resp, err := h.EC2.DescribeLaunchTemplates(ctx, &ec2.DescribeLaunchTemplatesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:AvailabilityZone"), Values: []string{az}},
			{Name: aws.String("tag:VpcId"), Values: []string{vpc}},
		},
	})
	if err != nil {
		log.Printf("Error resolving launch template for AZ=%s VPC=%s: %v", az, vpc, err)
		return "", 0, err
	}
	if len(resp.LaunchTemplates) == 0 {
		return "", 0, nil
	}

	ltID := aws.ToString(resp.LaunchTemplates[0].LaunchTemplateId)
	version := aws.ToInt64(resp.LaunchTemplates[0].LatestVersionNumber)
	if version == 0 {
		version = aws.ToInt64(resp.LaunchTemplates[0].DefaultVersionNumber)
	}
	return ltID, version, nil
}

func (h *Handler) createNAT(ctx context.Context, az, vpc string) string {
	iid, _ := h.createNATWithErr(ctx, az, vpc)
	return iid
}

func (h *Handler) createNATWithErr(ctx context.Context, az, vpc string) (string, error) {
	ltID, version, err := h.resolveLT(ctx, az, vpc)
	if err != nil {
		return "", err
	}
	if ltID == "" {
		log.Printf("No launch template for AZ=%s VPC=%s", az, vpc)
		return "", nil
	}
	return h.runNATFromLT(ctx, az, ltID, version)
}

func (h *Handler) runNATFromLT(ctx context.Context, az, ltID string, version int64) (string, error) {
	defer timed("create_nat")()

	candidates := h.instanceTypesForAZ(az)
	if len(candidates) == 0 {
		candidates = []string{""}
	}

	for i, instanceType := range candidates {
		input := &ec2.RunInstancesInput{
			LaunchTemplate: &ec2types.LaunchTemplateSpecification{
				LaunchTemplateId: aws.String(ltID),
			},
			MinCount: aws.Int32(1),
			MaxCount: aws.Int32(1),
		}
		if version > 0 {
			input.LaunchTemplate.Version = aws.String(fmt.Sprintf("%d", version))
		} else if i == 0 {
			log.Printf("Launch template %s has no version metadata, using EC2 default version", ltID)
		}
		if instanceType != "" {
			input.InstanceType = ec2types.InstanceType(instanceType)
		}
		if h.ConfigVersion != "" {
			input.TagSpecifications = []ec2types.TagSpecification{{
				ResourceType: ec2types.ResourceTypeInstance,
				Tags: []ec2types.Tag{
					{Key: aws.String("ConfigVersion"), Value: aws.String(h.ConfigVersion)},
				},
			}}
		}

		resp, err := h.EC2.RunInstances(ctx, input)
		if err == nil {
			var iid string
			if len(resp.Instances) > 0 {
				iid = aws.ToString(resp.Instances[0].InstanceId)
			}
			if instanceType != "" {
				log.Printf("Created NAT instance %s in %s (type=%s)", iid, az, instanceType)
			} else {
				log.Printf("Created NAT instance %s in %s", iid, az)
			}
			return iid, nil
		}

		if instanceType != "" {
			log.Printf("Failed to create NAT instance in %s with type %s: %v", az, instanceType, err)
		} else {
			log.Printf("Failed to create NAT instance: %v", err)
		}

		if !isInstanceTypeFallbackError(ctx, err) || i == len(candidates)-1 {
			return "", err
		}
	}
	return "", nil
}

// --- Cleanup (destroy-time) ---

func (h *Handler) cleanupAll(ctx context.Context) {
	defer timed("cleanup_all")()

	resp, err := h.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:" + h.NATTagKey), Values: []string{h.NATTagValue}},
			{Name: aws.String("vpc-id"), Values: []string{h.TargetVPC}},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
		},
	})
	if err != nil {
		log.Printf("Error listing NAT instances: %v", err)
		return
	}

	var instanceIDs []string
	for _, r := range resp.Reservations {
		for _, i := range r.Instances {
			instanceIDs = append(instanceIDs, aws.ToString(i.InstanceId))
		}
	}

	if len(instanceIDs) > 0 {
		log.Printf("Terminating NAT instances: %v", instanceIDs)
		h.EC2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
			InstanceIds: instanceIDs,
		})
		h.waitForTermination(ctx, instanceIDs)
	}

	// Release EIPs.
	addrResp, err := h.EC2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:" + h.NATTagKey), Values: []string{h.NATTagValue}},
		},
	})
	if err == nil {
		for _, addr := range addrResp.Addresses {
			allocID := aws.ToString(addr.AllocationId)
			if addr.AssociationId != nil {
				_, err := h.EC2.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{
					AssociationId: addr.AssociationId,
				})
				if err != nil {
					log.Printf("Failed to disassociate EIP %s: %v", allocID, err)
				}
			}
			_, err := h.EC2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{
				AllocationId: aws.String(allocID),
			})
			if err != nil {
				log.Printf("Failed to release EIP %s: %v", allocID, err)
			} else {
				log.Printf("Released EIP %s", allocID)
			}
		}
	}
}

// waitForTermination polls until all instances reach the terminated state,
// ensuring ENIs are fully detached before returning. This is critical for
// terraform destroy: the module's pre-created ENIs (delete_on_termination=false)
// remain attached until the instance is fully terminated. If cleanupAll returns
// before termination completes, Terraform may try to delete still-attached ENIs.
func (h *Handler) waitForTermination(ctx context.Context, instanceIDs []string) {
	defer timed("wait_for_termination")()
	const (
		pollInterval   = 2 * time.Second
		maxAttempts    = 90
		deadlineBuffer = 5 * time.Second
	)

	deadline, hasDeadline := ctx.Deadline()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if hasDeadline && time.Until(deadline) <= deadlineBuffer {
			log.Printf("Stopping termination wait with Lambda deadline %s away", time.Until(deadline).Round(time.Second))
			return
		}
		if attempt > 0 {
			time.Sleep(pollInterval)
		}
		resp, err := h.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: instanceIDs,
			Filters: []ec2types.Filter{
				{Name: aws.String("instance-state-name"), Values: []string{
					"pending", "running", "shutting-down", "stopping", "stopped",
				}},
			},
		})
		if err != nil {
			log.Printf("Error polling termination status: %v", err)
			return
		}
		remaining := 0
		for _, r := range resp.Reservations {
			remaining += len(r.Instances)
		}
		if remaining == 0 {
			log.Printf("All %d NAT instances terminated", len(instanceIDs))
			return
		}
		log.Printf("Waiting for %d instance(s) to terminate...", remaining)
	}
	log.Printf("Timed out waiting for instance termination")
}

// isErrCode returns true if the error (or any wrapped error) has the given
// AWS API error code.
func isErrCode(err error, code string) bool {
	var ae smithy.APIError
	if ok := errors.As(err, &ae); ok {
		return ae.ErrorCode() == code
	}
	return strings.Contains(err.Error(), code)
}

// isInstanceTypeFallbackError returns true only for recognized EC2 capacity,
// availability, quota, or instance-type compatibility errors where trying
// another instance type can succeed. Unrecognized or transient errors (such as
// InternalError or ServiceUnavailable) return false to avoid unnecessary
// retries or resizing.
func isInstanceTypeFallbackError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}

	fallbackCodes := []string{
		"InsufficientInstanceCapacity",
		"InsufficientCapacity",
		"InsufficientHostCapacity",
		"UnfulfillableCapacity",
		"Unsupported",
		"UnsupportedOperation",
		"InvalidInstanceType",
		"InvalidInstanceAttributeValue",
		"InstanceLimitExceeded",
		"VcpuLimitExceeded",
		"MaxSpotInstanceCountExceeded",
		"SpotMaxPriceTooLow",
		"OptInRequired",
	}
	for _, code := range fallbackCodes {
		if isErrCode(err, code) {
			return true
		}
	}

	// Parameter errors can indicate either an incompatible instance type or an
	// unrelated request error; only fall back when the message explicitly
	// points to an instance-type compatibility constraint.
	if isErrCode(err, "InvalidParameterValue") || isErrCode(err, "InvalidParameterCombination") {
		msg := strings.ToLower(err.Error())
		for _, hint := range []string{
			"instance type",
			"instancetype",
			"architecture",
			"virtualization",
			"ebs-optimized",
			"ebs optimized",
			"ena support",
			"enhanced networking",
			"nvme",
		} {
			if strings.Contains(msg, hint) {
				return true
			}
		}
	}

	return false
}
