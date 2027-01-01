package main

import (
	"context"
	"errors"
	"log"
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

// reconcile observes the current state of workloads, NAT, and EIPs in an AZ,
// then takes at most one mutating action to converge toward the desired state.
// triggerInst is the instance that triggered this reconcile (from resolveAZ).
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

	needNAT := len(workloads) > 0 || h.AlwaysOnAZs[az]

	// --- Duplicate NAT cleanup (before anything else) ---
	if len(nats) > 1 {
		nats = h.terminateDuplicateNATs(ctx, nats)
	}

	var nat *Instance
	if len(nats) > 0 {
		nat = nats[0]
		// Trust event state over EC2 API for trigger instance
		if nat.InstanceID == event.InstanceID {
			nat.StateName = event.State
		}
	}

	// --- NAT convergence (one action per invocation) ---
	if needNAT {
		if nat == nil || nat.StateName == "shutting-down" || nat.StateName == "terminated" {
			log.Printf("Creating NAT in %s (workloads=%d)", az, len(workloads))
			_, err := h.createNATWithErr(ctx, az, vpc)
			return err
		}
		if !h.isCurrentConfig(nat) {
			log.Printf("NAT %s has outdated config, terminating for replacement", nat.InstanceID)
			h.terminateInstance(ctx, nat.InstanceID)
			return nil
		}
		if nat.StateName == "stopped" {
			log.Printf("Starting NAT %s", nat.InstanceID)
			return h.startNAT(ctx, az, nat)
		}
		if nat.StateName == "stopping" {
			log.Printf("NAT %s is stopping, waiting for next event", nat.InstanceID)
			return nil
		}
		// nat is pending or running — good
	} else {
		if nat != nil && (nat.StateName == "running" || nat.StateName == "pending") {
			log.Printf("No workloads in %s, stopping NAT %s", az, nat.InstanceID)
			h.stopInstance(ctx, nat.InstanceID)
			return nil
		}
		if nat != nil && nat.StateName == "stopping" {
			log.Printf("Reconcile %s: waiting (workloads=0, nat=stopping, eips=%d)",
				az, len(eips))
			return nil
		}
		// nat is stopped/nil — good
	}

	// --- EIP convergence ---
	natRunning := nat != nil && nat.StateName == "running"
	natActive := nat != nil && natSupportsEgress(nat.StateName)
	if natRunning && len(eips) == 0 {
		log.Printf("NAT %s running with no EIP, allocating", nat.InstanceID)
		h.allocateAndAttachEIP(ctx, nat, az)
		return nil
	}
	if !needNAT && !natActive && len(eips) > 0 {
		log.Printf("No workloads and NAT inactive, releasing %d EIP(s) in %s", len(eips), az)
		h.releaseEIPs(ctx, eips)
		return nil
	}
	if len(eips) > 1 {
		log.Printf("Multiple EIPs (%d) in %s, releasing extras", len(eips), az)
		h.releaseEIPs(ctx, eips[1:])
		return nil
	}

	if nat != nil && nat.StateName == "pending" {
		log.Printf("Reconcile %s: waiting (workloads=%d, nat=pending, eips=%d)",
			az, len(workloads), len(eips))
	} else {
		log.Printf("Reconcile %s: converged (workloads=%d, nat=%s, eips=%d)",
			az, len(workloads), natState(nat), len(eips))
	}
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
