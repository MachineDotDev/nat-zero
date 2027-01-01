package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func dualSlotLaunchTemplates(az string) []ec2types.LaunchTemplate {
	return []ec2types.LaunchTemplate{
		{
			LaunchTemplateId:    aws.String("lt-slot-a"),
			LatestVersionNumber: aws.Int64(2),
			Tags: []ec2types.Tag{
				{Key: aws.String("AvailabilityZone"), Value: aws.String(az)},
				{Key: aws.String("VpcId"), Value: aws.String(testVPC)},
				{Key: aws.String("NatSlot"), Value: aws.String("a")},
			},
		},
		{
			LaunchTemplateId:    aws.String("lt-slot-b"),
			LatestVersionNumber: aws.Int64(2),
			Tags: []ec2types.Tag{
				{Key: aws.String("AvailabilityZone"), Value: aws.String(az)},
				{Key: aws.String("VpcId"), Value: aws.String(testVPC)},
				{Key: aws.String("NatSlot"), Value: aws.String("b")},
			},
		},
	}
}

func makeDualENIs(pubID, privID, publicIP string) []ec2types.InstanceNetworkInterface {
	var assoc *ec2types.InstanceNetworkInterfaceAssociation
	if publicIP != "" {
		assoc = &ec2types.InstanceNetworkInterfaceAssociation{PublicIp: aws.String(publicIP)}
	}
	return []ec2types.InstanceNetworkInterface{
		makeENI(pubID, 0, "10.0.1.10", assoc),
		makeENI(privID, 1, "10.0.2.10", nil),
	}
}

func routeTableOutput(rtbID, eniID string, state ec2types.RouteState) *ec2.DescribeRouteTablesOutput {
	return &ec2.DescribeRouteTablesOutput{
		RouteTables: []ec2types.RouteTable{{
			RouteTableId: aws.String(rtbID),
			Routes: []ec2types.Route{{
				DestinationCidrBlock: aws.String("0.0.0.0/0"),
				NetworkInterfaceId:   aws.String(eniID),
				State:                state,
			}},
		}},
	}
}

func TestBlueGreenReplacement(t *testing.T) {
	workTags := []ec2types.Tag{{Key: aws.String("App"), Value: aws.String("runner")}}

	t.Run("outdated running NAT on slot a launches slot b without terminating slot a", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{
				Addresses: []ec2types.Address{{
					AllocationId:       aws.String("eipalloc-old"),
					NetworkInterfaceId: aws.String("eni-pub-a"),
					PublicIp:           aws.String("1.1.1.1"),
				}},
			}, nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return &ec2.DescribeLaunchTemplatesOutput{LaunchTemplates: dualSlotLaunchTemplates(testAZ)}, nil
		}

		var launchedLT string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			launchedLT = aws.ToString(params.LaunchTemplate.LaunchTemplateId)
			return &ec2.RunInstancesOutput{
				Instances: []ec2types.Instance{{InstanceId: aws.String("i-nat-new")}},
			}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if launchedLT != "lt-slot-b" {
			t.Errorf("expected replacement launched in lt-slot-b, got %q", launchedLT)
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Errorf("expected old NAT to remain running (0 terminations), got %d", mock.callCount("TerminateInstances"))
		}
		if mock.callCount("ReplaceRoute") != 0 {
			t.Errorf("expected no route switch before new NAT is running, got %d", mock.callCount("ReplaceRoute"))
		}
	})

	t.Run("replacement pending keeps old NAT serving traffic", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		newNAT := makeTestInstance("i-nat-new", "pending", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", ""))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(newNAT), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT, newNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-new", State: "pending"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mock.callCount("RunInstances") != 0 || mock.callCount("TerminateInstances") != 0 ||
			mock.callCount("ReplaceRoute") != 0 || mock.callCount("AllocateAddress") != 0 {
			t.Errorf("expected no mutating calls while replacement is pending, got calls=%v", mock.Calls)
		}
	})

	t.Run("replacement running attaches EIP switches route terminates old NAT and releases old EIP only", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		newNAT := makeTestInstance("i-nat-new", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", ""))

		var order []string
		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(newNAT), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT, newNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{
				Addresses: []ec2types.Address{{
					AllocationId:       aws.String("eipalloc-old"),
					AssociationId:      aws.String("eipassoc-old"),
					NetworkInterfaceId: aws.String("eni-pub-a"),
					PublicIp:           aws.String("1.1.1.1"),
				}},
			}, nil
		}
		mock.AllocateAddressFn = func(ctx context.Context, params *ec2.AllocateAddressInput, optFns ...func(*ec2.Options)) (*ec2.AllocateAddressOutput, error) {
			order = append(order, "AllocateAddress")
			return &ec2.AllocateAddressOutput{AllocationId: aws.String("eipalloc-new"), PublicIp: aws.String("2.2.2.2")}, nil
		}
		mock.AssociateAddressFn = func(ctx context.Context, params *ec2.AssociateAddressInput, optFns ...func(*ec2.Options)) (*ec2.AssociateAddressOutput, error) {
			if aws.ToString(params.NetworkInterfaceId) != "eni-pub-b" {
				t.Errorf("expected AssociateAddress on eni-pub-b, got %s", aws.ToString(params.NetworkInterfaceId))
			}
			order = append(order, "AssociateAddress")
			return &ec2.AssociateAddressOutput{}, nil
		}
		mock.DescribeRouteTablesFn = func(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
			return routeTableOutput("rtb-priv-a", "eni-priv-a", ec2types.RouteStateActive), nil
		}
		mock.ReplaceRouteFn = func(ctx context.Context, params *ec2.ReplaceRouteInput, optFns ...func(*ec2.Options)) (*ec2.ReplaceRouteOutput, error) {
			if aws.ToString(params.RouteTableId) != "rtb-priv-a" {
				t.Errorf("expected rtb-priv-a, got %s", aws.ToString(params.RouteTableId))
			}
			if aws.ToString(params.NetworkInterfaceId) != "eni-priv-b" {
				t.Errorf("expected route switched to eni-priv-b, got %s", aws.ToString(params.NetworkInterfaceId))
			}
			order = append(order, "ReplaceRoute")
			return &ec2.ReplaceRouteOutput{}, nil
		}
		mock.TerminateInstancesFn = func(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
			if len(params.InstanceIds) != 1 || params.InstanceIds[0] != "i-nat-old" {
				t.Errorf("expected TerminateInstances([i-nat-old]), got %v", params.InstanceIds)
			}
			order = append(order, "TerminateInstances")
			return &ec2.TerminateInstancesOutput{}, nil
		}
		mock.ReleaseAddressFn = func(ctx context.Context, params *ec2.ReleaseAddressInput, optFns ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error) {
			if aws.ToString(params.AllocationId) != "eipalloc-old" {
				t.Errorf("expected only eipalloc-old released, got %s", aws.ToString(params.AllocationId))
			}
			order = append(order, "ReleaseAddress")
			return &ec2.ReleaseAddressOutput{}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-new", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		wantOrder := []string{"AllocateAddress", "AssociateAddress", "ReplaceRoute", "TerminateInstances", "ReleaseAddress"}
		if fmt.Sprint(order) != fmt.Sprint(wantOrder) {
			t.Errorf("expected cutover order %v, got %v", wantOrder, order)
		}
	})

	t.Run("reverse cutover from slot b back to slot a", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-b", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", "2.2.2.2"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return &ec2.DescribeLaunchTemplatesOutput{LaunchTemplates: dualSlotLaunchTemplates(testAZ)}, nil
		}
		var launchedLT string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			launchedLT = aws.ToString(params.LaunchTemplate.LaunchTemplateId)
			return &ec2.RunInstancesOutput{
				Instances: []ec2types.Instance{{InstanceId: aws.String("i-nat-a2")}},
			}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v3"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if launchedLT != "lt-slot-a" {
			t.Errorf("expected reverse replacement launched in lt-slot-a, got %q", launchedLT)
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Error("old slot-b NAT must stay running until slot-a is ready")
		}
	})

	t.Run("capacity error on replacement launch keeps old NAT alive", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return &ec2.DescribeLaunchTemplatesOutput{LaunchTemplates: dualSlotLaunchTemplates(testAZ)}, nil
		}
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			return nil, fmt.Errorf("InsufficientInstanceCapacity")
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err == nil {
			t.Fatal("expected retryable error when replacement fails to launch")
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Error("must NOT terminate active old NAT when replacement fails to launch")
		}
	})

	t.Run("launch template API error retains active old NAT instead of terminating", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return nil, fmt.Errorf("RequestLimitExceeded")
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err == nil {
			t.Fatal("expected retryable error on DescribeLaunchTemplates API failure")
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Error("must NOT fall back to terminate-first on transient LT lookup error")
		}
	})

	t.Run("ReplaceRoute failure keeps old NAT alive and does not release old EIP", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		newNAT := makeTestInstance("i-nat-new", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", "2.2.2.2"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(newNAT), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT, newNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeRouteTablesFn = func(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
			return routeTableOutput("rtb-priv-a", "eni-priv-a", ec2types.RouteStateActive), nil
		}
		mock.ReplaceRouteFn = func(ctx context.Context, params *ec2.ReplaceRouteInput, optFns ...func(*ec2.Options)) (*ec2.ReplaceRouteOutput, error) {
			return nil, fmt.Errorf("UnauthorizedOperation")
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-new", State: "running"}); err == nil {
			t.Fatal("expected retryable error when ReplaceRoute fails")
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Error("must NOT terminate old NAT when ReplaceRoute fails")
		}
		if mock.callCount("ReleaseAddress") != 0 {
			t.Error("must NOT release old EIP when ReplaceRoute fails")
		}
	})

	t.Run("duplicate outdated NATs preserve actively routed running NAT", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		offRouteNAT := makeTestInstance("i-nat-b-offroute", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", "2.2.2.2"))
		routedNAT := makeTestInstance("i-nat-a-routed", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(offRouteNAT, routedNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeRouteTablesFn = func(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
			return routeTableOutput("rtb-priv-a", "eni-priv-a", ec2types.RouteStateActive), nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return &ec2.DescribeLaunchTemplatesOutput{LaunchTemplates: dualSlotLaunchTemplates(testAZ)}, nil
		}
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			return &ec2.RunInstancesOutput{Instances: []ec2types.Instance{{InstanceId: aws.String("i-nat-v3")}}}, nil
		}
		var terminated []string
		mock.TerminateInstancesFn = func(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
			terminated = append(terminated, params.InstanceIds...)
			return &ec2.TerminateInstancesOutput{}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v3"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(terminated) != 1 || terminated[0] != "i-nat-b-offroute" {
			t.Errorf("expected only off-route NAT terminated, got %v", terminated)
		}
	})

	t.Run("terminated outdated NAT excluded so steady-state creates fresh NAT", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, nil)

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(oldNAT), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return &ec2.DescribeLaunchTemplatesOutput{LaunchTemplates: dualSlotLaunchTemplates(testAZ)}, nil
		}
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			return &ec2.RunInstancesOutput{Instances: []ec2types.Instance{{InstanceId: aws.String("i-nat-fresh")}}}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-old", State: "terminated"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mock.callCount("RunInstances") != 1 || mock.callCount("TerminateInstances") != 0 {
			t.Errorf("expected fresh NAT launch without redundant termination, calls=%v", mock.Calls)
		}
	})

	t.Run("stopped outdated NAT terminates directly without launching dual slot", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "stopped", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, nil)

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "pending"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mock.callCount("TerminateInstances") != 1 {
			t.Errorf("expected stopped outdated NAT to terminate directly, got %d", mock.callCount("TerminateInstances"))
		}
		if mock.callCount("RunInstances") != 0 {
			t.Error("expected no immediate RunInstances for stopped outdated NAT")
		}
	})

	t.Run("steady state self-heals route pointing at idle slot", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		natA := makeTestInstance("i-nat-a", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(natA), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(natA), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{
				Addresses: []ec2types.Address{{
					AllocationId:       aws.String("eipalloc-a"),
					NetworkInterfaceId: aws.String("eni-pub-a"),
					PublicIp:           aws.String("1.1.1.1"),
				}},
			}, nil
		}
		mock.DescribeRouteTablesFn = func(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
			// Route still points at old idle slot b!
			return routeTableOutput("rtb-priv-a", "eni-priv-b", ec2types.RouteStateBlackhole), nil
		}
		var targetENI string
		mock.ReplaceRouteFn = func(ctx context.Context, params *ec2.ReplaceRouteInput, optFns ...func(*ec2.Options)) (*ec2.ReplaceRouteOutput, error) {
			targetENI = aws.ToString(params.NetworkInterfaceId)
			return &ec2.ReplaceRouteOutput{}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-a", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if targetENI != "eni-priv-a" {
			t.Errorf("expected route self-healed to eni-priv-a, got %q", targetENI)
		}
	})

	t.Run("steady state propagates ReplaceRoute failure for retry", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		natA := makeTestInstance("i-nat-a", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(natA), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(natA), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{
				Addresses: []ec2types.Address{{
					AllocationId:       aws.String("eipalloc-a"),
					NetworkInterfaceId: aws.String("eni-pub-a"),
					PublicIp:           aws.String("1.1.1.1"),
				}},
			}, nil
		}
		mock.DescribeRouteTablesFn = func(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
			return routeTableOutput("rtb-priv-a", "eni-priv-b", ec2types.RouteStateBlackhole), nil
		}
		mock.ReplaceRouteFn = func(ctx context.Context, params *ec2.ReplaceRouteInput, optFns ...func(*ec2.Options)) (*ec2.ReplaceRouteOutput, error) {
			return nil, fmt.Errorf("RequestLimitExceeded")
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-a", State: "running"}); err == nil {
			t.Fatal("expected retryable error when steady-state ReplaceRoute fails")
		}
	})

	t.Run("missing alternate slot launch template retains active old NAT", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			// Only slot a returned; slot b missing.
			return &ec2.DescribeLaunchTemplatesOutput{LaunchTemplates: dualSlotLaunchTemplates(testAZ)[:1]}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err == nil {
			t.Fatal("expected retryable error when alternate slot launch template is missing")
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Error("must NOT terminate active old NAT when alternate slot launch template is missing")
		}
	})
}

func TestFindConfiguredAZsDeduplicatesDualSlots(t *testing.T) {
	mock := &mockEC2{}
	mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
		return &ec2.DescribeLaunchTemplatesOutput{
			LaunchTemplates: dualSlotLaunchTemplates("us-east-1a"),
		}, nil
	}
	h := newTestHandler(mock)
	azs, err := h.findConfiguredAZs(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(azs) != 1 || azs[0] != "us-east-1a" {
		t.Fatalf("expected deduplicated [us-east-1a], got %v", azs)
	}
}

func TestParseRouteTableMapAndWarmup(t *testing.T) {
	rtbs := parseRouteTableMap(`{"us-east-1a":"rtb-1","us-east-1b":"rtb-2"}`)
	if rtbs["us-east-1a"] != "rtb-1" || rtbs["us-east-1b"] != "rtb-2" {
		t.Errorf("unexpected route table map: %v", rtbs)
	}
	if len(parseRouteTableMap("")) != 0 {
		t.Error("expected empty map for empty input")
	}
	if len(parseRouteTableMap("{bad")) != 0 {
		t.Error("expected empty map for invalid JSON")
	}
	if got := parseCutoverWarmup(""); got != defaultCutoverWarmup {
		t.Errorf("expected default warmup %s, got %s", defaultCutoverWarmup, got)
	}
	if got := parseCutoverWarmup("0"); got != 0 {
		t.Errorf("expected 0s warmup, got %s", got)
	}
	if got := parseCutoverWarmup("15"); got != 15*time.Second {
		t.Errorf("expected 15s warmup, got %s", got)
	}
}

func TestWaitForNATWarmupSkipsAlreadyWarmedInstance(t *testing.T) {
	h := newTestHandler(nil)
	h.CutoverWarmup = 25 * time.Second
	inst := &Instance{InstanceID: "i-warm", LaunchTime: time.Now().Add(-30 * time.Second)}
	start := time.Now()
	if err := h.waitForNATWarmup(context.Background(), inst); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("expected immediate return for already-warmed instance, waited %s", time.Since(start))
	}
}

func TestWaitForNATWarmupDefersWhenDeadlineTooClose(t *testing.T) {
	h := newTestHandler(nil)
	h.CutoverWarmup = 25 * time.Second
	inst := &Instance{InstanceID: "i-fresh", LaunchTime: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.waitForNATWarmup(ctx, inst); err == nil {
		t.Fatal("expected error when Lambda deadline is too close to complete warmup")
	}
}
