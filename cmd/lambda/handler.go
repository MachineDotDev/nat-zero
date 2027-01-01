package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// Event is the Lambda input payload.
type Event struct {
	Action     string `json:"action,omitempty"`
	Async      bool   `json:"async,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	State      string `json:"state,omitempty"`
}

// Handler holds the EC2 client and configuration for the Lambda.
type Handler struct {
	EC2            EC2API
	Lambda         LambdaInvoker
	FunctionName   string
	NATTagKey      string
	NATTagValue    string
	IgnoreTagKey   string
	IgnoreTagValue string
	TargetVPC      string
	ConfigVersion  string
	// AlwaysOnAZs keeps the NAT running in these AZs even with no workloads.
	AlwaysOnAZs map[string]bool
	// RouteTableByAZ maps each AZ to its private route table ID for blue/green cutover.
	RouteTableByAZ map[string]string
	// CutoverReadinessTimeout bounds how long after LaunchTime the reconciler
	// polls ec2:GetConsoleOutput for SNAT readiness before deferring cutover.
	CutoverReadinessTimeout time.Duration
	// CutoverPollInterval controls how often ec2:GetConsoleOutput is polled
	// while waiting for a replacement NAT to report SNAT readiness.
	CutoverPollInterval time.Duration
	// CutoverEIPSettle waits briefly after a fresh EIP attachment before
	// ReplaceRoute so the VPC dataplane propagates the new EIP mapping.
	CutoverEIPSettle time.Duration
	// DefaultInstanceType is the primary instance type for AZs without an
	// override when InstanceTypes is empty.
	DefaultInstanceType string
	// InstanceTypes is the ordered preference list of NAT instance types for
	// launch and start fallback.
	InstanceTypes []string
	// InstanceTypeByAZ maps an AZ to its preferred primary instance type override,
	// tried ahead of InstanceTypes.
	InstanceTypeByAZ map[string]string
}

// HandleRequest is the Lambda entry point.
func (h *Handler) HandleRequest(ctx context.Context, event Event) error {
	defer timed("handler total")()
	return h.handle(ctx, event)
}

func (h *Handler) handle(ctx context.Context, event Event) error {
	if event.Action == "cleanup" {
		log.Println("Running destroy-time cleanup")
		h.cleanupAll(ctx)
		return nil
	}
	if event.Action == "sweep" {
		if event.Async {
			// Sent by Terraform on apply: enqueue asynchronously so Lambda's
			// durable retry config handles transient EC2 failures instead of
			// failing terraform apply synchronously.
			log.Println("Queueing asynchronous sweep of all AZs")
			return h.queueSweep(ctx)
		}
		log.Println("Running sweep of all AZs")
		return h.sweepAllAZs(ctx)
	}

	log.Printf("instance=%s state=%s", event.InstanceID, event.State)

	triggerInst, az, vpc := h.resolveAZ(ctx, event.InstanceID)
	// Trust event state over EC2 API (eventual consistency)
	if triggerInst != nil {
		triggerInst.StateName = event.State
	}
	if az == "" {
		// Instance gone from API or wrong VPC/ignored — sweep all AZs.
		return h.sweepAllAZs(ctx)
	}

	return h.reconcile(ctx, az, vpc, event, triggerInst)
}

// resolveAZ looks up the trigger instance to determine which AZ to reconcile.
// Returns the instance itself (for use in reconcile) plus its AZ and VPC.
// Returns (nil, "", "") if the instance is gone, wrong VPC, or has the ignore tag.
func (h *Handler) resolveAZ(ctx context.Context, instanceID string) (*Instance, string, string) {
	defer timed("resolve_az")()
	inst := h.getInstance(ctx, instanceID)
	if inst == nil {
		return nil, "", ""
	}
	if inst.VpcID != h.TargetVPC {
		return nil, "", ""
	}
	if hasTag(inst.Tags, h.IgnoreTagKey, h.IgnoreTagValue) {
		return nil, "", ""
	}
	return inst, inst.AZ, inst.VpcID
}

// sweepAllAZs reconciles every AZ that has a launch template configured.
func (h *Handler) sweepAllAZs(ctx context.Context) error {
	defer timed("sweep_all_azs")()
	azs, err := h.findConfiguredAZs(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, az := range azs {
		if err := h.reconcile(ctx, az, h.TargetVPC, Event{}, nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reconcile observes the current state of workloads, NATs, and EIPs in an AZ,
// then takes the next convergence step toward desired state.
func (h *Handler) reconcile(ctx context.Context, az, vpc string, event Event, triggerInst *Instance) error {
	defer timed("reconcile")()

	workloads := h.findWorkloads(ctx, az, vpc)
	nats := h.findNATs(ctx, az, vpc)
	eips := h.findEIPs(ctx, az)

	// --- Handle EC2 eventual consistency for NAT instances ---
	// If the trigger instance is a NAT that findNATs() missed (because tags
	// haven't propagated yet), add it to the list. This prevents the Lambda
	// from trying to create a duplicate NAT when processing a newly-created
	// NAT's pending/running event.
	if triggerInst != nil && hasTag(triggerInst.Tags, h.NATTagKey, h.NATTagValue) {
		found := false
		for _, n := range nats {
			if n.InstanceID == triggerInst.InstanceID {
				found = true
				break
			}
		}
		if !found && (triggerInst.StateName == "pending" || triggerInst.StateName == "running" ||
			triggerInst.StateName == "stopping" || triggerInst.StateName == "stopped") {
			log.Printf("Adding trigger NAT %s to nats list (eventual consistency)", triggerInst.InstanceID)
			nats = append([]*Instance{triggerInst}, nats...)
		}
	}

	// Trust event state over EC2 filter lag for the triggering NAT instance.
	for _, n := range nats {
		if n.InstanceID == event.InstanceID && event.State != "" {
			n.StateName = event.State
		}
	}

	needNAT := len(workloads) > 0 || h.AlwaysOnAZs[az]

	// Partition NATs into current-config vs outdated-config so blue/green
	// replacement can keep an active outdated NAT running until the current
	// replacement is ready and routed. Exclude outdated NATs already retiring
	// (shutting-down/terminated) so normal creation runs on their final event.
	var currentNATs, outdatedNATs []*Instance
	for _, n := range nats {
		if h.isCurrentConfig(n) {
			currentNATs = append(currentNATs, n)
		} else if n.StateName != "shutting-down" && n.StateName != "terminated" {
			outdatedNATs = append(outdatedNATs, n)
		}
	}

	if needNAT {
		if len(outdatedNATs) > 0 {
			return h.reconcileReplacement(ctx, az, vpc, workloads, currentNATs, outdatedNATs, eips)
		}

		// Steady state: at most one current NAT.
		if len(currentNATs) > 1 {
			currentNATs = h.terminateDuplicateNATs(ctx, az, currentNATs)
		}

		var nat *Instance
		if len(currentNATs) > 0 {
			nat = currentNATs[0]
		}

		if nat == nil || nat.StateName == "shutting-down" || nat.StateName == "terminated" {
			log.Printf("Creating NAT in %s (workloads=%d)", az, len(workloads))
			_, err := h.createNATWithErr(ctx, az, vpc)
			return err
		}
		if nat.StateName == "stopped" {
			log.Printf("Starting NAT %s", nat.InstanceID)
			return h.startNAT(ctx, az, nat)
		}
		if nat.StateName == "stopping" {
			log.Printf("NAT %s is stopping, waiting for next event", nat.InstanceID)
			return nil
		}

		// NAT is pending or running.
		if nat.StateName == "running" {
			needsEIP := len(eips) == 0 || (getPublicENI(nat) != nil && !natHasEIP(nat))
			if needsEIP {
				log.Printf("NAT %s running with no EIP, allocating", nat.InstanceID)
				if !h.allocateAndAttachEIP(ctx, nat, az) {
					return nil
				}
			}
			// Self-heal route table if it points to an idle slot (e.g. after spot replacement).
			if !h.ensureRouteToNAT(ctx, az, nat) {
				return fmt.Errorf("failed to reconcile route in %s to NAT %s", az, nat.InstanceID)
			}
			if len(eips) > 1 {
				log.Printf("Multiple EIPs (%d) in %s, releasing stale extras", len(eips), az)
				h.releaseStaleEIPs(ctx, eips, nat)
				return nil
			}
		}

		if nat.StateName == "pending" {
			log.Printf("Reconcile %s: waiting (workloads=%d, nat=pending, eips=%d)",
				az, len(workloads), len(eips))
		} else {
			log.Printf("Reconcile %s: converged (workloads=%d, nat=%s, eips=%d)",
				az, len(workloads), natState(nat), len(eips))
		}
		return nil
	}

	// --- Scale-down (!needNAT) ---
	// Terminate any outdated NATs (no value keeping an outdated stopped NAT)
	// and stop any running/pending current NATs.
	anyActive := false
	for _, old := range outdatedNATs {
		log.Printf("No workloads in %s, terminating outdated NAT %s", az, old.InstanceID)
		h.terminateInstance(ctx, old.InstanceID)
		anyActive = true
	}
	if len(currentNATs) > 1 {
		currentNATs = h.terminateDuplicateNATs(ctx, az, currentNATs)
	}
	if len(currentNATs) > 0 {
		nat := currentNATs[0]
		if nat.StateName == "running" || nat.StateName == "pending" {
			log.Printf("No workloads in %s, stopping NAT %s", az, nat.InstanceID)
			h.stopInstance(ctx, nat.InstanceID)
			return nil
		}
		if nat.StateName == "stopping" {
			log.Printf("Reconcile %s: waiting (workloads=0, nat=stopping, eips=%d)",
				az, len(eips))
			return nil
		}
		if natSupportsEgress(nat.StateName) {
			anyActive = true
		}
	}
	if anyActive {
		return nil
	}

	if len(eips) > 0 {
		log.Printf("No workloads and NAT inactive, releasing %d EIP(s) in %s", len(eips), az)
		h.releaseEIPs(ctx, eips)
		return nil
	}

	var nat *Instance
	if len(currentNATs) > 0 {
		nat = currentNATs[0]
	}
	log.Printf("Reconcile %s: converged (workloads=0, nat=%s, eips=0)", az, natState(nat))
	return nil
}

// reconcileReplacement performs a make-before-break (blue/green) replacement
// when an active outdated NAT exists and a second ENI slot + route table are
// configured. New connections cut over with 0ms blackout; pre-existing
// long-lived TCP connections must reconnect because the replacement uses a new
// EIP and fresh conntrack table. Falls back to terminate-first when the
// outdated NAT is idle or single-slot legacy mode is used.
func (h *Handler) reconcileReplacement(
	ctx context.Context,
	az, vpc string,
	workloads []*Instance,
	currentNATs, outdatedNATs []*Instance,
	eips []ec2types.Address,
) error {
	if len(outdatedNATs) > 1 {
		outdatedNATs = h.terminateDuplicateNATs(ctx, az, outdatedNATs)
	}
	if len(currentNATs) > 1 {
		currentNATs = h.terminateDuplicateNATs(ctx, az, currentNATs)
	}

	oldNAT := outdatedNATs[0]

	// Replacement already launched — drive it to ready, cut over route, then retire oldNAT.
	if len(currentNATs) > 0 {
		newNAT := currentNATs[0]
		switch newNAT.StateName {
		case "pending", "stopping":
			log.Printf("Blue/green replacement %s is %s in %s; keeping %s active",
				newNAT.InstanceID, newNAT.StateName, az, oldNAT.InstanceID)
			return nil
		case "stopped":
			log.Printf("Starting stopped replacement NAT %s in %s", newNAT.InstanceID, az)
			return h.startNAT(ctx, az, newNAT)
		case "running":
			var eipAttachedAt time.Time
			if !natHasEIP(newNAT) {
				log.Printf("Allocating EIP for replacement NAT %s in %s", newNAT.InstanceID, az)
				if !h.allocateAndAttachEIP(ctx, newNAT, az) {
					return fmt.Errorf("failed to attach EIP to replacement NAT %s in %s", newNAT.InstanceID, az)
				}
				eipAttachedAt = time.Now()
			}
			// Verify the replacement NAT completed SNAT setup on its serial
			// console while oldNAT continues serving live traffic. Skip when
			// newNAT is already the active route target (e.g. config rollback
			// retiring an unrouted failed replacement).
			if !h.isActivelyRouted(ctx, az, newNAT) {
				if err := h.waitForNATReady(ctx, newNAT, eipAttachedAt); err != nil {
					log.Printf("Readiness check failed for %s (%v); keeping outdated NAT %s active",
						newNAT.InstanceID, err, oldNAT.InstanceID)
					return err
				}
			}
			if !h.ensureRouteToNAT(ctx, az, newNAT) {
				log.Printf("Route cutover to %s failed; keeping outdated NAT %s active",
					newNAT.InstanceID, oldNAT.InstanceID)
				return fmt.Errorf("failed to switch route in %s to replacement NAT %s", az, newNAT.InstanceID)
			}
			log.Printf("Blue/green cutover complete in %s: terminating outdated NAT %s (active=%s)",
				az, oldNAT.InstanceID, newNAT.InstanceID)
			h.terminateInstance(ctx, oldNAT.InstanceID)
			h.releaseNATsEIP(ctx, eips, oldNAT)
			return nil
		}
	}

	// No replacement launched yet. Use blue/green if oldNAT is actively serving
	// traffic and an alternate slot + route table are available.
	if natSupportsEgress(oldNAT.StateName) && h.RouteTableByAZ[az] != "" {
		altSlot := otherSlot(natSlot(oldNAT))
		ltID, version, err := h.resolveLT(ctx, az, vpc, altSlot)
		if err != nil {
			log.Printf("Launch template lookup failed for slot %s in %s (%v); keeping active NAT %s running",
				altSlot, az, err, oldNAT.InstanceID)
			return fmt.Errorf("resolve launch template for slot %s in %s: %w", altSlot, az, err)
		}
		if ltID == "" {
			log.Printf("No launch template found for slot %s in %s; keeping active NAT %s running",
				altSlot, az, oldNAT.InstanceID)
			return fmt.Errorf("no launch template found for slot %s in %s", altSlot, az)
		}
		log.Printf("NAT %s (slot %s) has outdated config in %s (workloads=%d); launching blue/green replacement in slot %s",
			oldNAT.InstanceID, natSlot(oldNAT), az, len(workloads), altSlot)
		if _, err := h.runNATFromLT(ctx, az, altSlot, ltID, version); err != nil {
			log.Printf("Blue/green replacement launch failed in %s; keeping active NAT %s running", az, oldNAT.InstanceID)
			return fmt.Errorf("failed to launch blue/green replacement in %s slot %s: %w", az, altSlot, err)
		}
		return nil
	}

	// Fallback: oldNAT is idle (stopped/stopping) or single-slot legacy mode.
	log.Printf("NAT %s has outdated config, terminating for replacement", oldNAT.InstanceID)
	h.terminateInstance(ctx, oldNAT.InstanceID)
	return nil
}

func natState(nat *Instance) string {
	if nat == nil {
		return "none"
	}
	return nat.StateName
}

func natSupportsEgress(state string) bool {
	return state == "running" || state == "pending"
}
