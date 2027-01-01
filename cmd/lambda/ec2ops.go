package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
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
	LaunchTime        time.Time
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
		LaunchTime:        aws.ToTime(i.LaunchTime),
		Tags:              i.Tags,
		NetworkInterfaces: i.NetworkInterfaces,
	}
}

func tagValue(tags []ec2types.Tag, key string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == key {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

func hasTag(tags []ec2types.Tag, key, value string) bool {
	for _, t := range tags {
		if aws.ToString(t.Key) == key && aws.ToString(t.Value) == value {
			return true
		}
	}
	return false
}

func natSlot(inst *Instance) string {
	if inst != nil && tagValue(inst.Tags, "NatSlot") == "b" {
		return "b"
	}
	return "a"
}

func otherSlot(slot string) string {
	if slot == "b" {
		return "a"
	}
	return "b"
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

// findConfiguredAZs returns the deduplicated AZs that have a launch template configured.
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

	seen := map[string]bool{}
	var azs []string
	for _, lt := range resp.LaunchTemplates {
		az := tagValue(lt.Tags, "AvailabilityZone")
		if az != "" && !seen[az] {
			seen[az] = true
			azs = append(azs, az)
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

// terminateDuplicateNATs keeps the best NAT (preferring an actively routed
// running NAT when RouteTableByAZ is configured, then running/pending) and
// terminates the rest. Returns the kept NAT as a single-element slice.
func (h *Handler) terminateDuplicateNATs(ctx context.Context, az string, nats []*Instance) []*Instance {
	log.Printf("%d NAT instances found, deduplicating", len(nats))

	var keep *Instance
	if rtbID := h.RouteTableByAZ[az]; rtbID != "" {
		if routedENI, active := h.activeRouteENI(ctx, rtbID); active && routedENI != "" {
			for _, n := range nats {
				if n.StateName == "running" {
					if priv := getPrivateENI(n); priv != nil &&
						strings.EqualFold(aws.ToString(priv.NetworkInterfaceId), routedENI) {
						keep = n
						break
					}
				}
			}
		}
	}

	if keep == nil {
		// Prefer running instances.
		var running []*Instance
		for _, n := range nats {
			if n.StateName == "pending" || n.StateName == "running" {
				running = append(running, n)
			}
		}
		keep = nats[0]
		if len(running) > 0 {
			keep = running[0]
		}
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
// Returns true if the ENI has an EIP attached after this call.
func (h *Handler) allocateAndAttachEIP(ctx context.Context, nat *Instance, az string) bool {
	defer timed("allocate_and_attach_eip")()

	eni := getPublicENI(nat)
	if eni == nil {
		log.Printf("No public ENI on %s", nat.InstanceID)
		return false
	}

	eniID := aws.ToString(eni.NetworkInterfaceId)

	// If ENI already has an EIP (e.g. EIP tag query lagged), skip.
	if eni.Association != nil && aws.ToString(eni.Association.PublicIp) != "" {
		log.Printf("ENI %s already has EIP %s", eniID, aws.ToString(eni.Association.PublicIp))
		return true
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
		return false
	}
	allocID := aws.ToString(alloc.AllocationId)

	_, err = h.EC2.AssociateAddress(ctx, &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: aws.String(eniID),
	})
	if err != nil {
		log.Printf("Failed to associate EIP: %v", err)
		h.EC2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(allocID)})
		return false
	}
	eni.Association = &ec2types.InstanceNetworkInterfaceAssociation{
		PublicIp: alloc.PublicIp,
	}
	log.Printf("Attached EIP %s to %s", aws.ToString(alloc.PublicIp), eniID)
	return true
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

// releaseNATsEIP releases only the EIP(s) associated with targetNAT's public ENI
// or public IP. Used during blue/green cutover so unrelated EIPs are never touched.
func (h *Handler) releaseNATsEIP(ctx context.Context, eips []ec2types.Address, targetNAT *Instance) {
	if len(eips) == 0 || targetNAT == nil {
		return
	}
	var targetENIID, targetPublicIP string
	if eni := getPublicENI(targetNAT); eni != nil {
		targetENIID = aws.ToString(eni.NetworkInterfaceId)
		if eni.Association != nil {
			targetPublicIP = aws.ToString(eni.Association.PublicIp)
		}
	}
	if targetENIID == "" && targetPublicIP == "" {
		return
	}
	var matched []ec2types.Address
	for _, addr := range eips {
		addrENI := aws.ToString(addr.NetworkInterfaceId)
		addrIP := aws.ToString(addr.PublicIp)
		if (targetENIID != "" && addrENI == targetENIID) || (targetPublicIP != "" && addrIP == targetPublicIP) {
			matched = append(matched, addr)
		}
	}
	if len(matched) > 0 {
		h.releaseEIPs(ctx, matched)
	}
}

// releaseStaleEIPs releases EIPs that are not associated with keepNAT's public ENI.
// It never releases the active NAT's EIP.
func (h *Handler) releaseStaleEIPs(ctx context.Context, eips []ec2types.Address, keepNAT *Instance) {
	if len(eips) == 0 {
		return
	}
	if keepNAT == nil {
		h.releaseEIPs(ctx, eips)
		return
	}

	var keepENIID, keepPublicIP string
	if eni := getPublicENI(keepNAT); eni != nil {
		keepENIID = aws.ToString(eni.NetworkInterfaceId)
		if eni.Association != nil {
			keepPublicIP = aws.ToString(eni.Association.PublicIp)
		}
	}

	var stale []ec2types.Address
	matchedActive := false
	hasAnyMetadata := false
	for _, addr := range eips {
		addrENI := aws.ToString(addr.NetworkInterfaceId)
		addrIP := aws.ToString(addr.PublicIp)
		if addrENI != "" || addrIP != "" {
			hasAnyMetadata = true
		}
		if (keepENIID != "" && addrENI == keepENIID) || (keepPublicIP != "" && addrIP == keepPublicIP) {
			matchedActive = true
			continue
		}
		stale = append(stale, addr)
	}

	// If none of the addresses carry ENI/IP metadata (e.g. minimal mocks),
	// preserve the first EIP and only release extras.
	if !matchedActive && !hasAnyMetadata {
		if len(eips) > 1 {
			h.releaseEIPs(ctx, eips[1:])
		}
		return
	}

	if len(stale) > 0 {
		h.releaseEIPs(ctx, stale)
	}
}

// --- ENI helpers ---

// getPublicENI returns the primary network interface (device index 0).
// For NAT instances launched via our templates, this is the public-facing ENI
// where the Elastic IP should be attached.
func getPublicENI(inst *Instance) *ec2types.InstanceNetworkInterface {
	for i := range inst.NetworkInterfaces {
		if inst.NetworkInterfaces[i].Attachment != nil &&
			aws.ToInt32(inst.NetworkInterfaces[i].Attachment.DeviceIndex) == 0 {
			return &inst.NetworkInterfaces[i]
		}
	}
	return nil
}

// getPrivateENI returns the secondary network interface (device index 1),
// which serves as the 0.0.0.0/0 route target for the AZ's private route table.
func getPrivateENI(inst *Instance) *ec2types.InstanceNetworkInterface {
	for i := range inst.NetworkInterfaces {
		if inst.NetworkInterfaces[i].Attachment != nil &&
			aws.ToInt32(inst.NetworkInterfaces[i].Attachment.DeviceIndex) == 1 {
			return &inst.NetworkInterfaces[i]
		}
	}
	return nil
}

func natHasEIP(inst *Instance) bool {
	eni := getPublicENI(inst)
	return eni != nil && eni.Association != nil && aws.ToString(eni.Association.PublicIp) != ""
}

// --- Route table cutover helpers ---

func (h *Handler) activeRouteENI(ctx context.Context, rtbID string) (string, bool) {
	resp, err := h.EC2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{
		RouteTableIds: []string{rtbID},
	})
	if err != nil {
		log.Printf("Failed to describe route table %s: %v", rtbID, err)
		return "", false
	}
	for _, rt := range resp.RouteTables {
		for _, r := range rt.Routes {
			if aws.ToString(r.DestinationCidrBlock) == "0.0.0.0/0" {
				return aws.ToString(r.NetworkInterfaceId), r.State == ec2types.RouteStateActive
			}
		}
	}
	return "", false
}

// ensureRouteToNAT points the AZ's private route table 0.0.0.0/0 route at
// nat's private ENI via ec2:ReplaceRoute. Returns true if the route already
// points to nat (or RouteTableByAZ is unset), or if ReplaceRoute succeeded.
func (h *Handler) ensureRouteToNAT(ctx context.Context, az string, nat *Instance) bool {
	rtbID := h.RouteTableByAZ[az]
	if rtbID == "" {
		return true
	}
	privENI := getPrivateENI(nat)
	if privENI == nil {
		log.Printf("No private ENI on NAT %s; cannot update route table %s", nat.InstanceID, rtbID)
		return false
	}
	privENIID := aws.ToString(privENI.NetworkInterfaceId)

	currentENI, active := h.activeRouteENI(ctx, rtbID)
	if active && strings.EqualFold(currentENI, privENIID) {
		return true
	}

	defer timed("replace_route")()
	_, err := h.EC2.ReplaceRoute(ctx, &ec2.ReplaceRouteInput{
		RouteTableId:         aws.String(rtbID),
		DestinationCidrBlock: aws.String("0.0.0.0/0"),
		NetworkInterfaceId:   aws.String(privENIID),
	})
	if err != nil {
		log.Printf("Failed to switch route 0.0.0.0/0 in %s (%s) to %s: %v", az, rtbID, privENIID, err)
		return false
	}
	log.Printf("Switched route 0.0.0.0/0 in %s (%s) to NAT %s private ENI %s", az, rtbID, nat.InstanceID, privENIID)
	return true
}

func (h *Handler) isActivelyRouted(ctx context.Context, az string, nat *Instance) bool {
	rtbID := h.RouteTableByAZ[az]
	if rtbID == "" || nat == nil {
		return false
	}
	privENI := getPrivateENI(nat)
	if privENI == nil {
		return false
	}
	currentENI, active := h.activeRouteENI(ctx, rtbID)
	return active && strings.EqualFold(currentENI, aws.ToString(privENI.NetworkInterfaceId))
}

// --- Serial console SNAT readiness check ---

type consoleReadiness int

const (
	consoleReadinessPending consoleReadiness = iota
	consoleReadinessReady
	consoleReadinessFailed
)

const (
	snatReadySentinel      = "NAT_ZERO_SNAT_READY"
	snatFailedSentinel     = "NAT_ZERO_SNAT_FAILED"
	snatServiceUnitName    = "snat.service"
	snatServiceDescription = "Configure deterministic IPv4 SNAT for NAT instance"
)

var (
	ansiEscapeRe = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)
	sentinelTSRe = regexp.MustCompile(`\bts=(\d+)\b`)
)

func isSNATServiceLine(line string) bool {
	return strings.Contains(line, snatServiceUnitName) ||
		strings.Contains(line, snatServiceDescription)
}

func isBootBoundaryLine(line string) bool {
	return strings.Contains(line, "EFI stub:") ||
		strings.Contains(line, "Booting Linux on physical CPU") ||
		strings.Contains(line, "Linux version ") ||
		strings.Contains(line, "Welcome to Amazon Linux")
}

func isSNATServiceStartLine(line string) bool {
	return isSNATServiceLine(line) && strings.Contains(line, "Starting ")
}

func parseSentinelTimestamp(line string) (time.Time, bool) {
	m := sentinelTSRe.FindStringSubmatch(line)
	if len(m) < 2 {
		return time.Time{}, false
	}
	secs, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}, false
	}
	return time.Unix(secs, 0).UTC(), true
}

// parseConsoleReadiness scans decoded EC2 serial console output for SNAT
// readiness or failure markers from the current boot. Any new kernel/OS boot
// boundary resets prior-boot markers, a service restart clears a prior ready
// marker without clearing an established failure, and sentinel lines carrying
// ts=<unix> older than launchTime (minus clock-skew tolerance) are ignored.
// Once a current-boot failure is recorded, later ready/finished lines cannot
// overwrite it (fail-closed) until a recognized kernel/OS boot boundary occurs.
func parseConsoleReadiness(raw string, launchTime time.Time) (consoleReadiness, string) {
	const sentinelSkewTolerance = 10 * time.Second
	cleaned := strings.ReplaceAll(ansiEscapeRe.ReplaceAllString(raw, ""), "\r", "")
	status := consoleReadinessPending
	matchedLine := ""
	for _, line := range strings.Split(cleaned, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if isBootBoundaryLine(trimmed) {
			status = consoleReadinessPending
			matchedLine = ""
			continue
		}
		if isSNATServiceStartLine(trimmed) {
			if status != consoleReadinessFailed {
				status = consoleReadinessPending
				matchedLine = ""
			}
			continue
		}
		switch {
		case strings.Contains(trimmed, snatReadySentinel):
			if status == consoleReadinessFailed {
				continue
			}
			if ts, ok := parseSentinelTimestamp(trimmed); ok && !launchTime.IsZero() &&
				ts.Before(launchTime.Add(-sentinelSkewTolerance)) {
				continue
			}
			status = consoleReadinessReady
			matchedLine = trimmed
		case strings.Contains(trimmed, snatFailedSentinel):
			if ts, ok := parseSentinelTimestamp(trimmed); ok && !launchTime.IsZero() &&
				ts.Before(launchTime.Add(-sentinelSkewTolerance)) {
				continue
			}
			status = consoleReadinessFailed
			matchedLine = trimmed
		case isSNATServiceLine(trimmed) && strings.Contains(trimmed, "Finished "):
			if status == consoleReadinessFailed {
				continue
			}
			if status != consoleReadinessReady {
				matchedLine = trimmed
			}
			status = consoleReadinessReady
		case isSNATServiceLine(trimmed) &&
			(strings.Contains(trimmed, "Failed to start ") || strings.Contains(trimmed, "Failed with result")):
			status = consoleReadinessFailed
			matchedLine = trimmed
		}
	}
	return status, matchedLine
}

func isLatestConsoleUnsupported(err error) bool {
	if isErrCode(err, "UnsupportedOperation") {
		return true
	}
	if isErrCode(err, "InvalidParameterValue") && strings.Contains(strings.ToLower(err.Error()), "latest") {
		return true
	}
	return false
}

func isPermanentConsoleError(err error) bool {
	return isErrCode(err, "UnauthorizedOperation") ||
		isErrCode(err, "AuthFailure") ||
		isErrCode(err, "InvalidInstanceID.NotFound") ||
		isErrCode(err, "InvalidInstanceID.Malformed")
}

func consoleSummary(decoded string, ts *time.Time) string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(ansiEscapeRe.ReplaceAllString(decoded, ""), "\r", ""))
	tsStr := "none"
	if ts != nil {
		tsStr = ts.UTC().Format(time.RFC3339)
	}
	if cleaned == "" {
		return fmt.Sprintf("bytes=0 timestamp=%s", tsStr)
	}
	const maxTail = 300
	tail := cleaned
	if len(tail) > maxTail {
		tail = tail[len(tail)-maxTail:]
	}
	return fmt.Sprintf("bytes=%d timestamp=%s tail=%q", len(cleaned), tsStr, tail)
}

func (h *Handler) checkNATConsoleReadiness(
	ctx context.Context,
	nat *Instance,
	useLatest bool,
) (consoleReadiness, string, string, bool, error) {
	resp, err := h.EC2.GetConsoleOutput(ctx, &ec2.GetConsoleOutputInput{
		InstanceId: aws.String(nat.InstanceID),
		Latest:     aws.Bool(useLatest),
	})
	if err != nil && useLatest && isLatestConsoleUnsupported(err) {
		log.Printf("GetConsoleOutput Latest=true unsupported for %s, falling back to buffered console output", nat.InstanceID)
		useLatest = false
		resp, err = h.EC2.GetConsoleOutput(ctx, &ec2.GetConsoleOutputInput{
			InstanceId: aws.String(nat.InstanceID),
			Latest:     aws.Bool(false),
		})
	}
	if err != nil {
		return consoleReadinessPending, "", "", useLatest, err
	}

	rawB64 := strings.TrimSpace(aws.ToString(resp.Output))
	if rawB64 == "" {
		return consoleReadinessPending, "", consoleSummary("", resp.Timestamp), useLatest, nil
	}

	// Ignore stale console buffers updated before the current launch (e.g. a
	// stopped/restarted instance before Nitro flushes fresh boot output).
	if !nat.LaunchTime.IsZero() && resp.Timestamp != nil &&
		resp.Timestamp.Before(nat.LaunchTime.Add(-5*time.Second)) {
		log.Printf("Ignoring stale console output for %s (timestamp=%s before launch=%s)",
			nat.InstanceID, resp.Timestamp.UTC().Format(time.RFC3339), nat.LaunchTime.UTC().Format(time.RFC3339))
		return consoleReadinessPending, "", consoleSummary("", resp.Timestamp), useLatest, nil
	}

	decoded, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		log.Printf("Warning: failed to decode console output for %s: %v", nat.InstanceID, err)
		return consoleReadinessPending, "", "", useLatest, nil
	}

	decodedStr := string(decoded)
	status, line := parseConsoleReadiness(decodedStr, nat.LaunchTime)
	return status, line, consoleSummary(decodedStr, resp.Timestamp), useLatest, nil
}

// waitForNATReady polls ec2:GetConsoleOutput until the replacement NAT proves
// SNAT readiness on its serial console, reports an explicit SNAT failure, or
// hits the readiness timeout / Lambda deadline buffer. Fails closed so a slow
// or broken replacement never triggers ReplaceRoute or terminates oldNAT.
func (h *Handler) waitForNATReady(ctx context.Context, nat *Instance, eipAttachedAt time.Time) error {
	defer timed("wait_for_nat_ready")()

	const deadlineBuffer = 15 * time.Second

	pollInterval := h.CutoverPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultCutoverPollInterval
	}

	readinessTimeout := h.CutoverReadinessTimeout
	if readinessTimeout <= 0 {
		readinessTimeout = defaultCutoverReadinessTimeout
	}

	var waitUntil time.Time
	if !nat.LaunchTime.IsZero() {
		waitUntil = nat.LaunchTime.Add(readinessTimeout)
	} else {
		waitUntil = time.Now().Add(readinessTimeout)
	}

	useLatest := true
	var lastAPIErr error
	lastSummary := ""
	loggedWaiting := false

	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("context cancelled waiting for NAT %s readiness: %w", nat.InstanceID, err)
		}
		if err := checkCutoverDeadline(ctx, deadlineBuffer, nat.InstanceID, "finish console readiness check"); err != nil {
			return err
		}

		status, matchedLine, summary, nextUseLatest, err := h.checkNATConsoleReadiness(ctx, nat, useLatest)
		useLatest = nextUseLatest
		if summary != "" {
			lastSummary = summary
		}
		if err != nil {
			if isPermanentConsoleError(err) {
				return fmt.Errorf("console readiness check failed permanently for %s: %w", nat.InstanceID, err)
			}
			lastAPIErr = err
			log.Printf("Transient GetConsoleOutput error for %s: %v", nat.InstanceID, err)
		} else {
			lastAPIErr = nil
			switch status {
			case consoleReadinessReady:
				log.Printf("Replacement NAT %s reported SNAT ready on console: %s", nat.InstanceID, matchedLine)
				if err := checkCutoverDeadline(ctx, deadlineBuffer, nat.InstanceID, "start cutover"); err != nil {
					return err
				}
				return h.waitForEIPSettle(ctx, nat, eipAttachedAt, deadlineBuffer)
			case consoleReadinessFailed:
				return fmt.Errorf("replacement NAT %s reported SNAT failure on console: %s", nat.InstanceID, matchedLine)
			}
		}

		now := time.Now()
		remaining := time.Duration(0)
		if !waitUntil.IsZero() {
			remaining = waitUntil.Sub(now)
		}
		if remaining <= 0 {
			if lastAPIErr != nil {
				return fmt.Errorf("NAT %s failed console readiness check: %w", nat.InstanceID, lastAPIErr)
			}
			if lastSummary != "" {
				log.Printf("Last console output snapshot for %s: %s", nat.InstanceID, lastSummary)
			}
			return fmt.Errorf("NAT %s did not report SNAT readiness on console within %s",
				nat.InstanceID, readinessTimeout)
		}

		sleepFor := pollInterval
		if remaining < sleepFor {
			sleepFor = remaining
		}

		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline)
			maxWait := rem - deadlineBuffer
			if maxWait < sleepFor {
				return fmt.Errorf("insufficient Lambda time remaining (%s) to finish console readiness check for %s",
					rem.Round(time.Millisecond), nat.InstanceID)
			}
		}

		if !loggedWaiting {
			log.Printf("Polling EC2 serial console for replacement NAT %s SNAT readiness (up to %s remaining)",
				nat.InstanceID, remaining.Round(time.Millisecond))
			loggedWaiting = true
		}

		timer := time.NewTimer(sleepFor)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("context cancelled waiting for NAT %s readiness: %w", nat.InstanceID, ctx.Err())
		}
	}
}

func checkCutoverDeadline(ctx context.Context, deadlineBuffer time.Duration, instanceID, action string) error {
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem <= deadlineBuffer {
			return fmt.Errorf("insufficient Lambda time remaining (%s) to %s for %s",
				rem.Round(time.Millisecond), action, instanceID)
		}
	}
	return nil
}

func (h *Handler) waitForEIPSettle(ctx context.Context, nat *Instance, eipAttachedAt time.Time, deadlineBuffer time.Duration) error {
	if eipAttachedAt.IsZero() || h.CutoverEIPSettle <= 0 {
		return nil
	}
	remaining := h.CutoverEIPSettle - time.Since(eipAttachedAt)
	if remaining <= 0 {
		return nil
	}
	if deadline, ok := ctx.Deadline(); ok {
		maxWait := time.Until(deadline) - deadlineBuffer
		if maxWait < remaining {
			return fmt.Errorf("insufficient Lambda time remaining (%s) to finish %s EIP settle for %s",
				maxWait.Round(time.Millisecond), remaining.Round(time.Millisecond), nat.InstanceID)
		}
	}
	log.Printf("Waiting %s for EIP propagation on replacement NAT %s before route cutover",
		remaining.Round(time.Millisecond), nat.InstanceID)
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("context cancelled during EIP settle for %s: %w", nat.InstanceID, ctx.Err())
	}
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

func (h *Handler) resolveLT(ctx context.Context, az, vpc, slot string) (string, int64, error) {
	defer timed("resolve_lt")()
	resp, err := h.EC2.DescribeLaunchTemplates(ctx, &ec2.DescribeLaunchTemplatesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("tag:AvailabilityZone"), Values: []string{az}},
			{Name: aws.String("tag:VpcId"), Values: []string{vpc}},
		},
	})
	if err != nil {
		log.Printf("Error resolving launch template for AZ=%s VPC=%s slot=%q: %v", az, vpc, slot, err)
		return "", 0, err
	}
	if len(resp.LaunchTemplates) == 0 {
		return "", 0, nil
	}

	var chosen *ec2types.LaunchTemplate
	if slot != "" {
		for i := range resp.LaunchTemplates {
			if tagValue(resp.LaunchTemplates[i].Tags, "NatSlot") == slot {
				chosen = &resp.LaunchTemplates[i]
				break
			}
		}
		if chosen == nil {
			return "", 0, nil
		}
	} else {
		// Default slot selection: prefer slot "a", falling back to first template
		// for backward compatibility with single-template deployments/tests.
		for i := range resp.LaunchTemplates {
			if tagValue(resp.LaunchTemplates[i].Tags, "NatSlot") == "a" {
				chosen = &resp.LaunchTemplates[i]
				break
			}
		}
		if chosen == nil {
			chosen = &resp.LaunchTemplates[0]
		}
	}

	ltID := aws.ToString(chosen.LaunchTemplateId)
	version := aws.ToInt64(chosen.LatestVersionNumber)
	if version == 0 {
		version = aws.ToInt64(chosen.DefaultVersionNumber)
	}
	return ltID, version, nil
}

func (h *Handler) createNAT(ctx context.Context, az, vpc string) string {
	iid, _ := h.createNATWithErr(ctx, az, vpc)
	return iid
}

func (h *Handler) createNATWithErr(ctx context.Context, az, vpc string) (string, error) {
	return h.createNATInSlotWithErr(ctx, az, vpc, "")
}

func (h *Handler) createNATInSlotWithErr(ctx context.Context, az, vpc, slot string) (string, error) {
	ltID, version, err := h.resolveLT(ctx, az, vpc, slot)
	if err != nil {
		return "", err
	}
	if ltID == "" {
		log.Printf("No launch template for AZ=%s VPC=%s slot=%q", az, vpc, slot)
		return "", nil
	}
	return h.runNATFromLT(ctx, az, slot, ltID, version)
}

func (h *Handler) runNATFromLT(ctx context.Context, az, slot, ltID string, version int64) (string, error) {
	defer timed("create_nat")()

	candidates := h.instanceTypesForAZ(az)
	if len(candidates) == 0 {
		candidates = []string{""}
	}

	var extraTags []ec2types.Tag
	if h.ConfigVersion != "" {
		extraTags = append(extraTags, ec2types.Tag{
			Key:   aws.String("ConfigVersion"),
			Value: aws.String(h.ConfigVersion),
		})
	}
	if slot != "" {
		extraTags = append(extraTags, ec2types.Tag{
			Key:   aws.String("NatSlot"),
			Value: aws.String(slot),
		})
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
		if len(extraTags) > 0 {
			input.TagSpecifications = []ec2types.TagSpecification{{
				ResourceType: ec2types.ResourceTypeInstance,
				Tags:         extraTags,
			}}
		}

		resp, err := h.EC2.RunInstances(ctx, input)
		if err == nil {
			if len(resp.Instances) == 0 {
				log.Printf("RunInstances returned no instances in %s (slot=%q)", az, slot)
				return "", fmt.Errorf("RunInstances returned no instances in %s (slot=%q)", az, slot)
			}
			iid := aws.ToString(resp.Instances[0].InstanceId)
			if instanceType != "" {
				log.Printf("Created NAT instance %s in %s (slot=%q, type=%s)", iid, az, slot, instanceType)
			} else {
				log.Printf("Created NAT instance %s in %s (slot=%q)", iid, az, slot)
			}
			return iid, nil
		}

		if instanceType != "" {
			log.Printf("Failed to create NAT instance in %s (slot=%q) with type %s: %v", az, slot, instanceType, err)
		} else {
			log.Printf("Failed to create NAT instance in %s (slot=%q): %v", az, slot, err)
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
