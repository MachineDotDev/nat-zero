package main

import (
	"context"
	"fmt"
	"strings"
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
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			if aws.ToString(params.InstanceId) != "i-nat-new" {
				t.Errorf("expected GetConsoleOutput on i-nat-new, got %s", aws.ToString(params.InstanceId))
			}
			if !aws.ToBool(params.Latest) {
				t.Error("expected Latest=true on GetConsoleOutput")
			}
			order = append(order, "GetConsoleOutput")
			return consoleOutput("NAT_ZERO_SNAT_READY boot_id=boot-1 public=ens34 private=ens35\n", nil), nil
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

		wantOrder := []string{"AllocateAddress", "AssociateAddress", "GetConsoleOutput", "ReplaceRoute", "TerminateInstances", "ReleaseAddress"}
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
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			return consoleOutput("NAT_ZERO_SNAT_READY boot_id=boot-1 public=ens5 private=ens6\n", nil), nil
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
	t.Run("unhealthy replacement failing SNAT never switches route or terminates old NAT", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		newNAT := makeTestInstance("i-nat-bad", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", "2.2.2.2"))
		newNAT.LaunchTime = aws.Time(time.Now())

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
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			return consoleOutput("Missing expected private interface\nNAT_ZERO_SNAT_FAILED exit_code=1\n", nil), nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}
		h.CutoverReadinessTimeout = 5 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond

		err := h.HandleRequest(context.Background(), Event{InstanceID: "i-nat-bad", State: "running"})
		if err == nil || !strings.Contains(err.Error(), "SNAT failure") {
			t.Fatalf("expected SNAT failure error, got %v", err)
		}
		if mock.callCount("GetConsoleOutput") != 1 {
			t.Errorf("expected immediate abort on explicit failure marker (1 poll), got %d", mock.callCount("GetConsoleOutput"))
		}
		if mock.callCount("ReplaceRoute") != 0 {
			t.Error("must NOT call ReplaceRoute for failed replacement NAT")
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Error("must NOT terminate healthy old NAT when replacement fails SNAT")
		}
		if mock.callCount("ReleaseAddress") != 0 {
			t.Error("must NOT release old EIP when replacement fails SNAT")
		}
	})

	t.Run("rollback to already actively routed NAT skips console readiness and retires failed replacement", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		healthyV1 := makeTestInstance("i-nat-v1", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		failedV2 := makeTestInstance("i-nat-v2-bad", "running", testVPC, testAZ, []ec2types.Tag{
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
					return describeResponse(healthyV1, failedV2), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{
				Addresses: []ec2types.Address{
					{AllocationId: aws.String("eipalloc-v1"), AssociationId: aws.String("eipassoc-v1"), NetworkInterfaceId: aws.String("eni-pub-a"), PublicIp: aws.String("1.1.1.1")},
					{AllocationId: aws.String("eipalloc-v2"), AssociationId: aws.String("eipassoc-v2"), NetworkInterfaceId: aws.String("eni-pub-b"), PublicIp: aws.String("2.2.2.2")},
				},
			}, nil
		}
		mock.DescribeRouteTablesFn = func(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
			// Healthy v1 is already the active route target.
			return routeTableOutput("rtb-priv-a", "eni-priv-a", ec2types.RouteStateActive), nil
		}
		var terminated []string
		mock.TerminateInstancesFn = func(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
			terminated = append(terminated, params.InstanceIds...)
			return &ec2.TerminateInstancesOutput{}, nil
		}
		var released []string
		mock.ReleaseAddressFn = func(ctx context.Context, params *ec2.ReleaseAddressInput, optFns ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error) {
			released = append(released, aws.ToString(params.AllocationId))
			return &ec2.ReleaseAddressOutput{}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v1"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected rollback error: %v", err)
		}
		if mock.callCount("GetConsoleOutput") != 0 {
			t.Errorf("expected GetConsoleOutput skipped for already actively routed NAT, got %d", mock.callCount("GetConsoleOutput"))
		}
		if mock.callCount("ReplaceRoute") != 0 {
			t.Errorf("expected no ReplaceRoute when already routed, got %d", mock.callCount("ReplaceRoute"))
		}
		if len(terminated) != 1 || terminated[0] != "i-nat-v2-bad" {
			t.Errorf("expected only failed replacement terminated, got %v", terminated)
		}
		if len(released) != 1 || released[0] != "eipalloc-v2" {
			t.Errorf("expected only failed replacement EIP released, got %v", released)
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

func TestParseRouteTableMapAndReadinessTimeout(t *testing.T) {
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
	if got := parseCutoverReadinessTimeout(""); got != defaultCutoverReadinessTimeout {
		t.Errorf("expected default readiness timeout %s, got %s", defaultCutoverReadinessTimeout, got)
	}
	if got := parseCutoverReadinessTimeout("0"); got != defaultCutoverReadinessTimeout {
		t.Errorf("expected non-positive readiness timeout to fall back to default %s, got %s", defaultCutoverReadinessTimeout, got)
	}
	if got := parseCutoverReadinessTimeout("45"); got != 45*time.Second {
		t.Errorf("expected 45s readiness timeout, got %s", got)
	}
	if got := parseCutoverReadinessTimeout("-5"); got != defaultCutoverReadinessTimeout {
		t.Errorf("expected invalid negative timeout to fall back to default, got %s", got)
	}
}

func TestParseConsoleReadiness(t *testing.T) {
	launchTime := time.Unix(1_700_000_100, 0).UTC()
	cases := []struct {
		name       string
		raw        string
		launchTime time.Time
		wantStatus consoleReadiness
		wantSubstr string
	}{
		{
			name:       "explicit NAT_ZERO_SNAT_READY sentinel",
			raw:        "[  OK  ] Reached target network-online.target.\r\nConfigured SNAT: public=ens34 private=ens35\r\nNAT_ZERO_SNAT_READY ts=1700000112 boot_id=abc-123 public=ens34 private=ens35\r\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessReady,
			wantSubstr: "NAT_ZERO_SNAT_READY",
		},
		{
			name:       "explicit sentinel preserved when systemd Finished follows",
			raw:        "NAT_ZERO_SNAT_READY ts=1700000112 boot_id=abc-123 public=ens5 private=ens6\n[\x1b[0;32m  OK  \x1b[0m] Finished \x1b[0;1;39msnat.service\x1b[0m - Configure deterministic IPv4 SNAT for NAT instance.\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessReady,
			wantSubstr: "NAT_ZERO_SNAT_READY",
		},
		{
			name:       "legacy nat-zero AMI systemd ANSI Finished line",
			raw:        "[\x1b[0;32m  OK  \x1b[0m] Finished \x1b[0;1;39msnat.service\x1b[0m - Configure deterministic IPv4 SNAT for NAT instance.\r\nAmazon Linux 2023 (Minimal)\r\nlogin: ",
			launchTime: launchTime,
			wantStatus: consoleReadinessReady,
			wantSubstr: "Finished snat.service",
		},
		{
			name:       "legacy systemd Finished description without unit name",
			raw:        "[  OK  ] Finished Configure deterministic IPv4 SNAT for NAT instance.\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessReady,
			wantSubstr: "Configure deterministic IPv4 SNAT",
		},
		{
			name:       "explicit NAT_ZERO_SNAT_FAILED sentinel",
			raw:        "Missing expected private interface\nNAT_ZERO_SNAT_FAILED ts=1700000112 exit_code=1\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessFailed,
			wantSubstr: "NAT_ZERO_SNAT_FAILED",
		},
		{
			name:       "systemd Failed to start snat.service with ANSI",
			raw:        "[\x1b[0;1;31mFAILED\x1b[0m] Failed to start \x1b[0;1;39msnat.service\x1b[0m - Configure deterministic IPv4 SNAT for NAT instance.\r\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessFailed,
			wantSubstr: "Failed to start snat.service",
		},
		{
			name:       "latest boot outcome wins when buffer contains prior boot",
			raw:        "NAT_ZERO_SNAT_READY ts=1700000010 boot_id=old-boot public=ens5 private=ens6\n[    0.000000] Booting Linux on physical CPU 0x0\nNAT_ZERO_SNAT_FAILED ts=1700000115 exit_code=1\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessFailed,
			wantSubstr: "NAT_ZERO_SNAT_FAILED",
		},
		{
			name:       "prior boot ready marker cleared when new boot starts kernel",
			raw:        "NAT_ZERO_SNAT_READY boot_id=old-boot public=ens5 private=ens6\n[  OK  ] Finished snat.service - Configure deterministic IPv4 SNAT for NAT instance.\n[    0.000000] Linux version 6.1.102-amzn2023.aarch64\nWelcome to Amazon Linux 2023!\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessPending,
		},
		{
			name:       "prior boot ready marker cleared when snat.service restarts",
			raw:        "[  OK  ] Finished snat.service - Configure deterministic IPv4 SNAT for NAT instance.\n         Starting snat.service - Configure deterministic IPv4 SNAT for NAT instance...\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessPending,
		},
		{
			name:       "prior boot sentinel timestamp older than launchTime is rejected",
			raw:        "NAT_ZERO_SNAT_READY ts=1700000010 boot_id=old-boot public=ens5 private=ens6\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessPending,
		},
		{
			name:       "new boot ready marker after prior boot kernel reset passes",
			raw:        "NAT_ZERO_SNAT_READY ts=1700000010 boot_id=old-boot public=ens5 private=ens6\n[    0.000000] Booting Linux on physical CPU 0x0\nNAT_ZERO_SNAT_READY ts=1700000114 boot_id=new-boot public=ens34 private=ens35\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessReady,
			wantSubstr: "boot_id=new-boot",
		},
		{
			name:       "current boot failure is not overwritten by later ready or retry in same boot",
			raw:        "NAT_ZERO_SNAT_FAILED ts=1700000112 exit_code=1\n         Starting snat.service - Configure deterministic IPv4 SNAT for NAT instance...\nNAT_ZERO_SNAT_READY ts=1700000115 boot_id=same-boot public=ens5 private=ens6\n[  OK  ] Finished snat.service - Configure deterministic IPv4 SNAT for NAT instance.\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessFailed,
			wantSubstr: "NAT_ZERO_SNAT_FAILED",
		},
		{
			name:       "prior boot failure is cleared by kernel boot boundary",
			raw:        "NAT_ZERO_SNAT_FAILED ts=1700000010 exit_code=1\n[    0.000000] Booting Linux on physical CPU 0x0\nNAT_ZERO_SNAT_READY ts=1700000114 boot_id=new-boot public=ens34 private=ens35\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessReady,
			wantSubstr: "boot_id=new-boot",
		},
		{
			name:       "stock AL2023 without snat.service stays pending",
			raw:        "[  OK  ] Reached target multi-user.target - Multi-User System.\nAmazon Linux 2023\nip-10-0-1-10 login: \n",
			launchTime: launchTime,
			wantStatus: consoleReadinessPending,
		},
		{
			name:       "Starting snat.service without Finished stays pending",
			raw:        "         Starting snat.service - Configure deterministic IPv4 SNAT for NAT instance...\n",
			launchTime: launchTime,
			wantStatus: consoleReadinessPending,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, line := parseConsoleReadiness(tc.raw, tc.launchTime)
			if got != tc.wantStatus {
				t.Fatalf("parseConsoleReadiness() status = %v, want %v (line=%q)", got, tc.wantStatus, line)
			}
			if tc.wantSubstr != "" && !strings.Contains(line, tc.wantSubstr) {
				t.Fatalf("expected matched line %q to contain %q", line, tc.wantSubstr)
			}
		})
	}
}

func TestWaitForNATReady(t *testing.T) {
	t.Run("polls through empty console output until NAT_ZERO_SNAT_READY appears", func(t *testing.T) {
		mock := &mockEC2{}
		calls := 0
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			calls++
			switch calls {
			case 1:
				return &ec2.GetConsoleOutputOutput{}, nil
			case 2:
				return consoleOutput("[    1.000] systemd[1]: Starting snat.service...\n", nil), nil
			default:
				return consoleOutput("NAT_ZERO_SNAT_READY boot_id=b1 public=ens34 private=ens35\n", nil), nil
			}
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 2 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-new", LaunchTime: time.Now()}

		if err := h.waitForNATReady(context.Background(), inst, time.Time{}); err != nil {
			t.Fatalf("expected readiness check to pass, got %v", err)
		}
		if calls != 3 {
			t.Errorf("expected 3 GetConsoleOutput polls, got %d", calls)
		}
	})

	t.Run("ignores stale pre-launch console output until fresh timestamp arrives", func(t *testing.T) {
		mock := &mockEC2{}
		launchTime := time.Now()
		staleTS := launchTime.Add(-2 * time.Minute)
		freshTS := launchTime.Add(2 * time.Second)
		calls := 0
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			calls++
			if calls == 1 {
				return consoleOutput("NAT_ZERO_SNAT_READY boot_id=old-boot\n", &staleTS), nil
			}
			return consoleOutput("NAT_ZERO_SNAT_READY boot_id=new-boot\n", &freshTS), nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 2 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-restarted", LaunchTime: launchTime}

		if err := h.waitForNATReady(context.Background(), inst, time.Time{}); err != nil {
			t.Fatalf("expected fresh console output to pass, got %v", err)
		}
		if calls != 2 {
			t.Errorf("expected stale output to be ignored and re-polled (2 calls), got %d", calls)
		}
	})

	t.Run("ignores prior-boot ready sentinel in current-timestamp console buffer until current boot completes", func(t *testing.T) {
		mock := &mockEC2{}
		launchTime := time.Now()
		currentTS := launchTime.Add(3 * time.Second)
		calls := 0
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			calls++
			if calls == 1 {
				// Buffer has a current timestamp from early boot messages, but
				// only the previous boot's ready sentinel has appeared so far.
				raw := fmt.Sprintf(
					"NAT_ZERO_SNAT_READY ts=%d boot_id=old-boot public=ens5 private=ens6\n[    0.000000] Booting Linux on physical CPU 0x0\nWelcome to Amazon Linux 2023!\n",
					launchTime.Add(-2*time.Minute).Unix(),
				)
				return consoleOutput(raw, &currentTS), nil
			}
			raw := fmt.Sprintf(
				"NAT_ZERO_SNAT_READY ts=%d boot_id=old-boot public=ens5 private=ens6\n[    0.000000] Booting Linux on physical CPU 0x0\nNAT_ZERO_SNAT_READY ts=%d boot_id=new-boot public=ens5 private=ens6\n",
				launchTime.Add(-2*time.Minute).Unix(),
				launchTime.Add(5*time.Second).Unix(),
			)
			return consoleOutput(raw, &currentTS), nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 2 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-restarted-buffer", LaunchTime: launchTime}

		if err := h.waitForNATReady(context.Background(), inst, time.Time{}); err != nil {
			t.Fatalf("expected current boot sentinel to pass, got %v", err)
		}
		if calls != 2 {
			t.Errorf("expected prior-boot sentinel in current-timestamp buffer to be rejected on poll 1 (2 calls), got %d", calls)
		}
	})

	t.Run("falls back to Latest=false when UnsupportedOperation is returned", func(t *testing.T) {
		mock := &mockEC2{}
		var latestFlags []bool
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			latestFlags = append(latestFlags, aws.ToBool(params.Latest))
			if aws.ToBool(params.Latest) {
				return nil, &apiError{code: "UnsupportedOperation", message: "Latest console output not supported"}
			}
			return consoleOutput("NAT_ZERO_SNAT_READY boot_id=b1 public=eth0 private=eth1\n", nil), nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 2 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-legacy", LaunchTime: time.Now()}

		if err := h.waitForNATReady(context.Background(), inst, time.Time{}); err != nil {
			t.Fatalf("expected fallback to buffered output to pass, got %v", err)
		}
		if fmt.Sprint(latestFlags) != "[true false]" {
			t.Errorf("expected Latest flags [true false], got %v", latestFlags)
		}
	})

	t.Run("aborts immediately on UnauthorizedOperation without polling", func(t *testing.T) {
		mock := &mockEC2{}
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			return nil, &apiError{code: "UnauthorizedOperation", message: "not authorized"}
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 2 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-auth", LaunchTime: time.Now()}

		if err := h.waitForNATReady(context.Background(), inst, time.Time{}); err == nil {
			t.Fatal("expected UnauthorizedOperation error")
		}
		if mock.callCount("GetConsoleOutput") != 1 {
			t.Errorf("expected immediate abort (1 call), got %d", mock.callCount("GetConsoleOutput"))
		}
	})

	t.Run("aged unhealthy instance does single non-blocking check and fails immediately", func(t *testing.T) {
		mock := &mockEC2{}
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			return consoleOutput("Amazon Linux 2023\nlogin: \n", nil), nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 60 * time.Second
		h.CutoverPollInterval = 2 * time.Second
		inst := &Instance{InstanceID: "i-aged-bad", LaunchTime: time.Now().Add(-90 * time.Second)}

		start := time.Now()
		err := h.waitForNATReady(context.Background(), inst, time.Time{})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected timeout error for aged non-SNAT instance")
		}
		if mock.callCount("GetConsoleOutput") != 1 {
			t.Errorf("expected exactly 1 single-shot check for aged instance, got %d", mock.callCount("GetConsoleOutput"))
		}
		if elapsed > 200*time.Millisecond {
			t.Errorf("expected immediate return without sleeping for aged instance, took %s", elapsed)
		}
	})

	t.Run("defers cleanly when Lambda deadline is within buffer", func(t *testing.T) {
		mock := &mockEC2{}
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			return &ec2.GetConsoleOutputOutput{}, nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 60 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-fresh", LaunchTime: time.Now()}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		err := h.waitForNATReady(ctx, inst, time.Time{})
		if err == nil || !strings.Contains(err.Error(), "insufficient Lambda time") {
			t.Fatalf("expected insufficient Lambda time error, got %v", err)
		}
		if time.Since(start) > 200*time.Millisecond {
			t.Errorf("expected immediate deferral when within deadline buffer, waited %s", time.Since(start))
		}
	})

	t.Run("defers cutover when slow GetConsoleOutput returns ready inside deadline buffer", func(t *testing.T) {
		mock := &mockEC2{}
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			time.Sleep(60 * time.Millisecond)
			return consoleOutput("NAT_ZERO_SNAT_READY boot_id=b1 public=ens5 private=ens6\n", nil), nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 60 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		inst := &Instance{InstanceID: "i-slow-api", LaunchTime: time.Now()}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second+30*time.Millisecond)
		defer cancel()
		err := h.waitForNATReady(ctx, inst, time.Time{})
		if err == nil || !strings.Contains(err.Error(), "insufficient Lambda time") {
			t.Fatalf("expected insufficient Lambda time error after slow console read, got %v", err)
		}
		if mock.callCount("GetConsoleOutput") != 1 {
			t.Errorf("expected 1 GetConsoleOutput call before deferring cutover, got %d", mock.callCount("GetConsoleOutput"))
		}
	})

	t.Run("waits for EIP settle remainder when freshly attached and console already ready", func(t *testing.T) {
		mock := &mockEC2{}
		mock.GetConsoleOutputFn = func(ctx context.Context, params *ec2.GetConsoleOutputInput, optFns ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
			return consoleOutput("NAT_ZERO_SNAT_READY boot_id=b1 public=ens5 private=ens6\n", nil), nil
		}

		h := newTestHandler(mock)
		h.CutoverReadinessTimeout = 2 * time.Second
		h.CutoverPollInterval = 5 * time.Millisecond
		h.CutoverEIPSettle = 50 * time.Millisecond
		inst := &Instance{InstanceID: "i-fast", LaunchTime: time.Now()}

		start := time.Now()
		if err := h.waitForNATReady(context.Background(), inst, start); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
			t.Errorf("expected EIP settle wait >= 40ms, got %s", elapsed)
		}
	})
}
