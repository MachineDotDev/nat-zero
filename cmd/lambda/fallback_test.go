package main

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	awslambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

func TestParseInstanceTypesAndOverrides(t *testing.T) {
	t.Run("parseInstanceTypes trims and deduplicates preserving order", func(t *testing.T) {
		got := parseInstanceTypes(" c8gn.medium , c7g.medium,c8gn.medium, ,t4g.small ")
		want := []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
		if empty := parseInstanceTypes("  "); len(empty) != 0 {
			t.Fatalf("expected empty slice, got %#v", empty)
		}
	})

	t.Run("parseInstanceTypeByAZ parses and trims overrides", func(t *testing.T) {
		got := parseInstanceTypeByAZ(`{" eu-south-2c ":" c7g.medium "," ":"t4g.nano","us-east-1a":"  "}`)
		want := map[string]string{"eu-south-2c": "c7g.medium"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
		if empty := parseInstanceTypeByAZ(" "); len(empty) != 0 {
			t.Fatalf("expected empty map, got %#v", empty)
		}
		if invalid := parseInstanceTypeByAZ("{bad json"); len(invalid) != 0 {
			t.Fatalf("expected empty map on invalid JSON, got %#v", invalid)
		}
	})

	t.Run("instanceTypesForAZ places per-AZ override first without duplicates", func(t *testing.T) {
		h := &Handler{
			InstanceTypes:    []string{"c8gn.medium", "c7g.medium", "t4g.small"},
			InstanceTypeByAZ: map[string]string{"eu-south-2c": "c7g.medium"},
		}
		if got, want := h.instanceTypesForAZ("eu-south-2a"), []string{"c8gn.medium", "c7g.medium", "t4g.small"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("eu-south-2a: got %v, want %v", got, want)
		}
		if got, want := h.instanceTypesForAZ("eu-south-2c"), []string{"c7g.medium", "c8gn.medium", "t4g.small"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("eu-south-2c: got %v, want %v", got, want)
		}
	})

	t.Run("instanceTypesForAZ with override and default preserves override-only behavior", func(t *testing.T) {
		h := &Handler{
			DefaultInstanceType: "c8gn.medium",
			InstanceTypeByAZ:    map[string]string{"eu-south-2c": "c7g.medium"},
		}
		if got, want := h.instanceTypesForAZ("eu-south-2a"), []string{"c8gn.medium"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("eu-south-2a: got %v, want %v", got, want)
		}
		if got, want := h.instanceTypesForAZ("eu-south-2c"), []string{"c7g.medium"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("eu-south-2c: got %v, want %v (must not fall back to DefaultInstanceType)", got, want)
		}
	})
}

func TestIsCurrentConfigWithFallbackPolicy(t *testing.T) {
	cfgTags := []ec2types.Tag{{Key: aws.String("ConfigVersion"), Value: aws.String("v1")}}

	t.Run("keeps NAT running on preferred or allowed fallback type", func(t *testing.T) {
		h := newTestHandler(nil)
		h.ConfigVersion = "v1"
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		for _, it := range []string{"c8gn.medium", "c7g.medium"} {
			inst := &Instance{AZ: testAZ, InstanceType: it, Tags: cfgTags}
			if !h.isCurrentConfig(inst) {
				t.Fatalf("expected instance type %s to satisfy policy", it)
			}
		}
	})

	t.Run("marks NAT outdated when its current fallback type is removed from policy", func(t *testing.T) {
		h := newTestHandler(nil)
		h.ConfigVersion = "v1"
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		inst := &Instance{AZ: testAZ, InstanceType: "t4g.small", Tags: cfgTags}
		if h.isCurrentConfig(inst) {
			t.Fatal("expected NAT running removed fallback type t4g.small to be treated as outdated")
		}
	})

	t.Run("marks NAT outdated when instance_types is cleared and NAT runs removed fallback type", func(t *testing.T) {
		h := newTestHandler(nil)
		h.ConfigVersion = "v1"
		h.DefaultInstanceType = "c8gn.medium"
		h.InstanceTypeByAZ = map[string]string{"eu-south-2c": "c7g.medium"}

		// Non-overridden AZ running removed fallback c7g.medium must be replaced.
		removedFallback := &Instance{AZ: "eu-south-2a", InstanceType: "c7g.medium", Tags: cfgTags}
		if h.isCurrentConfig(removedFallback) {
			t.Fatal("expected NAT running removed fallback c7g.medium in eu-south-2a to be outdated after clearing instance_types")
		}
		// Non-overridden AZ running the legacy default c8gn.medium remains current.
		legacyDefault := &Instance{AZ: "eu-south-2a", InstanceType: "c8gn.medium", Tags: cfgTags}
		if !h.isCurrentConfig(legacyDefault) {
			t.Fatal("expected NAT running legacy default c8gn.medium in eu-south-2a to remain current")
		}
		// Overridden AZ running its override c7g.medium remains current.
		overridden := &Instance{AZ: "eu-south-2c", InstanceType: "c7g.medium", Tags: cfgTags}
		if !h.isCurrentConfig(overridden) {
			t.Fatal("expected NAT running per-AZ override c7g.medium in eu-south-2c to remain current")
		}
	})

	t.Run("reconcile terminates NAT whose fallback type was removed from instance_types", func(t *testing.T) {
		mock := &mockEC2{}
		workTags := []ec2types.Tag{{Key: aws.String("App"), Value: aws.String("web")}}
		natTags := []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
		}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		natInst := makeTestInstance("i-nat1", "running", testVPC, testAZ, natTags, nil)
		natInst.InstanceType = ec2types.InstanceType("t4g.small")

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(natInst), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v1"
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mock.callCount("TerminateInstances") != 1 {
			t.Fatalf("expected TerminateInstances=1 for NAT on removed fallback type, got %d", mock.callCount("TerminateInstances"))
		}
	})
}

func TestCreateNATFallback(t *testing.T) {
	setupLT := func(mock *mockEC2) {
		mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
			return &ec2.DescribeLaunchTemplatesOutput{
				LaunchTemplates: []ec2types.LaunchTemplate{{
					LaunchTemplateId:    aws.String("lt-123"),
					LatestVersionNumber: aws.Int64(3),
				}},
			}, nil
		}
	}

	t.Run("uses preferred instance type on first attempt", func(t *testing.T) {
		mock := &mockEC2{}
		setupLT(mock)
		var tried []string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			tried = append(tried, string(params.InstanceType))
			return &ec2.RunInstancesOutput{
				Instances: []ec2types.Instance{{InstanceId: aws.String("i-pref")}},
			}, nil
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		got := h.createNAT(context.Background(), testAZ, testVPC)
		if got != "i-pref" {
			t.Fatalf("expected i-pref, got %q", got)
		}
		if !reflect.DeepEqual(tried, []string{"c8gn.medium"}) {
			t.Fatalf("expected only preferred type tried, got %v", tried)
		}
	})

	t.Run("respects per-AZ override ahead of fallback list", func(t *testing.T) {
		mock := &mockEC2{}
		setupLT(mock)
		var tried []string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			it := string(params.InstanceType)
			tried = append(tried, it)
			if it == "c7g.medium" {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return &ec2.RunInstancesOutput{
				Instances: []ec2types.Instance{{InstanceId: aws.String("i-az-fallback")}},
			}, nil
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		h.InstanceTypeByAZ = map[string]string{testAZ: "c7g.medium"}

		if got := h.createNAT(context.Background(), testAZ, testVPC); got != "i-az-fallback" {
			t.Fatalf("expected i-az-fallback, got %q", got)
		}
		if !reflect.DeepEqual(tried, []string{"c7g.medium", "c8gn.medium"}) {
			t.Fatalf("expected override first then fallback list, got %v", tried)
		}
	})

	t.Run("falls back in preference order on capacity and unsupported errors", func(t *testing.T) {
		mock := &mockEC2{}
		setupLT(mock)
		var tried []string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			it := string(params.InstanceType)
			tried = append(tried, it)
			if aws.ToString(params.LaunchTemplate.Version) != "3" {
				t.Errorf("expected LT version 3 on attempt %s, got %q", it, aws.ToString(params.LaunchTemplate.Version))
			}
			if len(params.TagSpecifications) == 0 || aws.ToString(params.TagSpecifications[0].Tags[0].Value) != "cfg-v1" {
				t.Errorf("expected ConfigVersion tag preserved on attempt %s", it)
			}
			switch it {
			case "c8gn.medium":
				return nil, &apiError{code: "Unsupported", message: "not supported in AZ"}
			case "c7g.medium":
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "insufficient capacity"}
			case "t4g.small":
				return &ec2.RunInstancesOutput{
					Instances: []ec2types.Instance{{InstanceId: aws.String("i-fallback")}},
				}, nil
			default:
				return nil, fmt.Errorf("unexpected instance type %s", it)
			}
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "cfg-v1"
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}

		got := h.createNAT(context.Background(), testAZ, testVPC)
		if got != "i-fallback" {
			t.Fatalf("expected i-fallback, got %q", got)
		}
		want := []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		if !reflect.DeepEqual(tried, want) {
			t.Fatalf("expected attempts %v, got %v", want, tried)
		}
	})

	t.Run("returns empty when all candidate types fail", func(t *testing.T) {
		mock := &mockEC2{}
		setupLT(mock)
		var tried []string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			tried = append(tried, string(params.InstanceType))
			return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		if got := h.createNAT(context.Background(), testAZ, testVPC); got != "" {
			t.Fatalf("expected empty instance ID, got %q", got)
		}
		want := []string{"c8gn.medium", "c7g.medium"}
		if !reflect.DeepEqual(tried, want) {
			t.Fatalf("expected attempts %v, got %v", want, tried)
		}
	})

	for _, code := range []string{
		"UnauthorizedOperation",
		"InvalidNetworkInterfaceID.InUse",
		"RequestLimitExceeded",
		"InternalError",
		"ServiceUnavailable",
		"SomeUnknownError",
	} {
		t.Run("stops immediately on non-fallback error "+code, func(t *testing.T) {
			mock := &mockEC2{}
			setupLT(mock)
			mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				return nil, &apiError{code: code, message: "fatal"}
			}

			h := newTestHandler(mock)
			h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}

			if got := h.createNAT(context.Background(), testAZ, testVPC); got != "" {
				t.Fatalf("expected empty result, got %q", got)
			}
			if mock.callCount("RunInstances") != 1 {
				t.Fatalf("expected 1 RunInstances call on %s, got %d", code, mock.callCount("RunInstances"))
			}
		})
	}

	t.Run("falls back on instance-type parameter error but stops on unrelated parameter error", func(t *testing.T) {
		t.Run("instance-type parameter error falls back", func(t *testing.T) {
			mock := &mockEC2{}
			setupLT(mock)
			var tried []string
			mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				it := string(params.InstanceType)
				tried = append(tried, it)
				if it == "c8gn.medium" {
					return nil, &apiError{code: "InvalidParameterCombination", message: "Instance type c8gn.medium does not support requested network interface count"}
				}
				return &ec2.RunInstancesOutput{
					Instances: []ec2types.Instance{{InstanceId: aws.String("i-ok")}},
				}, nil
			}
			h := newTestHandler(mock)
			h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}
			if got := h.createNAT(context.Background(), testAZ, testVPC); got != "i-ok" {
				t.Fatalf("expected i-ok, got %q", got)
			}
			if !reflect.DeepEqual(tried, []string{"c8gn.medium", "c7g.medium"}) {
				t.Fatalf("expected fallback attempts, got %v", tried)
			}
		})

		for _, tc := range []struct {
			name string
			err  error
		}{
			{
				name: "unrelated TagSpecifications InvalidParameterValue",
				err:  &apiError{code: "InvalidParameterValue", message: "Value (bad-tag) for parameter TagSpecifications is invalid"},
			},
			{
				name: "busy network interface InvalidParameterValue",
				err:  &apiError{code: "InvalidParameterValue", message: "Network interface eni-123 is currently in use"},
			},
			{
				name: "cross-AZ network interface InvalidParameterCombination",
				err:  &apiError{code: "InvalidParameterCombination", message: "Network interface eni-123 is in a different availability zone than subnet"},
			},
		} {
			t.Run("stops immediately on "+tc.name, func(t *testing.T) {
				mock := &mockEC2{}
				setupLT(mock)
				mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
					return nil, tc.err
				}
				h := newTestHandler(mock)
				h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}
				if got := h.createNAT(context.Background(), testAZ, testVPC); got != "" {
					t.Fatalf("expected empty result, got %q", got)
				}
				if mock.callCount("RunInstances") != 1 {
					t.Fatalf("expected 1 RunInstances call on %s, got %d", tc.name, mock.callCount("RunInstances"))
				}
			})
		}
	})

	t.Run("stops immediately when context is canceled", func(t *testing.T) {
		mock := &mockEC2{}
		setupLT(mock)
		ctx, cancel := context.WithCancel(context.Background())
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			cancel()
			return nil, context.Canceled
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}
		if got := h.createNAT(ctx, testAZ, testVPC); got != "" {
			t.Fatalf("expected empty result, got %q", got)
		}
		if mock.callCount("RunInstances") != 1 {
			t.Fatalf("expected 1 RunInstances call after cancel, got %d", mock.callCount("RunInstances"))
		}
	})
}

func TestStartNATFallback(t *testing.T) {
	t.Run("starts without modifying when initial StartInstances succeeds", func(t *testing.T) {
		mock := &mockEC2{}
		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}
		nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

		if err := h.startNAT(context.Background(), testAZ, nat); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mock.callCount("StartInstances") != 1 {
			t.Fatalf("expected 1 StartInstances call, got %d", mock.callCount("StartInstances"))
		}
		if mock.callCount("ModifyInstanceAttribute") != 0 {
			t.Fatalf("expected 0 ModifyInstanceAttribute calls, got %d", mock.callCount("ModifyInstanceAttribute"))
		}
	})

	t.Run("modifies and restarts through fallback list on capacity errors", func(t *testing.T) {
		mock := &mockEC2{}
		currentType := "c8gn.medium"
		var modifiedTo []string
		var startedWith []string

		mock.ModifyInstanceAttributeFn = func(ctx context.Context, params *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error) {
			next := aws.ToString(params.InstanceType.Value)
			modifiedTo = append(modifiedTo, next)
			currentType = next
			return &ec2.ModifyInstanceAttributeOutput{}, nil
		}
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			startedWith = append(startedWith, currentType)
			if currentType != "t4g.small" {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return &ec2.StartInstancesOutput{}, nil
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

		h.startNAT(context.Background(), testAZ, nat)

		wantMod := []string{"c7g.medium", "t4g.small"}
		if !reflect.DeepEqual(modifiedTo, wantMod) {
			t.Fatalf("expected ModifyInstanceAttribute sequence %v, got %v", wantMod, modifiedTo)
		}
		wantStart := []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		if !reflect.DeepEqual(startedWith, wantStart) {
			t.Fatalf("expected StartInstances sequence %v, got %v", wantStart, startedWith)
		}
	})

	t.Run("skips candidate whose ModifyInstanceAttribute fails and succeeds on next", func(t *testing.T) {
		mock := &mockEC2{}
		currentType := "c8gn.medium"
		var modifiedTo []string

		mock.ModifyInstanceAttributeFn = func(ctx context.Context, params *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error) {
			next := aws.ToString(params.InstanceType.Value)
			modifiedTo = append(modifiedTo, next)
			if next == "c7g.medium" {
				return nil, &apiError{code: "InvalidParameterCombination", message: "Instance type c7g.medium is not supported for this architecture"}
			}
			currentType = next
			return &ec2.ModifyInstanceAttributeOutput{}, nil
		}
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			if currentType == "c8gn.medium" {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return &ec2.StartInstancesOutput{}, nil
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

		h.startNAT(context.Background(), testAZ, nat)

		wantMod := []string{"c7g.medium", "t4g.small"}
		if !reflect.DeepEqual(modifiedTo, wantMod) {
			t.Fatalf("expected ModifyInstanceAttribute sequence %v, got %v", wantMod, modifiedTo)
		}
		if mock.callCount("StartInstances") != 2 {
			t.Fatalf("expected 2 StartInstances calls, got %d", mock.callCount("StartInstances"))
		}
	})

	t.Run("stopped fallback NAT retries from preferred type first", func(t *testing.T) {
		mock := &mockEC2{}
		currentType := "c7g.medium"
		var modifiedTo []string

		mock.ModifyInstanceAttributeFn = func(ctx context.Context, params *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error) {
			next := aws.ToString(params.InstanceType.Value)
			modifiedTo = append(modifiedTo, next)
			currentType = next
			return &ec2.ModifyInstanceAttributeOutput{}, nil
		}
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			if currentType == "c8gn.medium" {
				return &ec2.StartInstancesOutput{}, nil
			}
			return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		nat := &Instance{InstanceID: "i-nat1", InstanceType: "c7g.medium", StateName: "stopped"}

		h.startNAT(context.Background(), testAZ, nat)

		if !reflect.DeepEqual(modifiedTo, []string{"c8gn.medium"}) {
			t.Fatalf("expected preferred type c8gn.medium tried first, got %v", modifiedTo)
		}
	})

	for _, code := range []string{
		"IncorrectInstanceState",
		"UnauthorizedOperation",
		"InvalidInstanceID.NotFound",
		"RequestLimitExceeded",
		"InternalError",
		"ServiceUnavailable",
		"SomeUnknownError",
	} {
		t.Run("does not modify instance on non-fallback start error "+code, func(t *testing.T) {
			mock := &mockEC2{}
			mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
				return nil, &apiError{code: code, message: "not a type error"}
			}

			h := newTestHandler(mock)
			h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}
			nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

			h.startNAT(context.Background(), testAZ, nat)

			if mock.callCount("ModifyInstanceAttribute") != 0 {
				t.Fatalf("expected 0 ModifyInstanceAttribute calls on %s, got %d", code, mock.callCount("ModifyInstanceAttribute"))
			}
		})
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "UnauthorizedOperation", err: &apiError{code: "UnauthorizedOperation", message: "denied"}},
		{name: "InternalError", err: &apiError{code: "InternalError", message: "transient AWS error"}},
		{name: "unrelated InvalidParameterValue", err: &apiError{code: "InvalidParameterValue", message: "Tagging is not enabled for this request"}},
	} {
		t.Run("stops immediately if ModifyInstanceAttribute returns "+tc.name, func(t *testing.T) {
			mock := &mockEC2{}
			mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			mock.ModifyInstanceAttributeFn = func(ctx context.Context, params *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error) {
				return nil, tc.err
			}

			h := newTestHandler(mock)
			h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
			nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

			if err := h.startNAT(context.Background(), testAZ, nat); err == nil {
				t.Fatalf("expected error propagated on %s so Lambda retries", tc.name)
			}

			if mock.callCount("ModifyInstanceAttribute") != 1 {
				t.Fatalf("expected 1 ModifyInstanceAttribute call before stopping on %s, got %d", tc.name, mock.callCount("ModifyInstanceAttribute"))
			}
		})
	}

	t.Run("stops fallback loop and returns error if retry StartInstances returns InternalError", func(t *testing.T) {
		mock := &mockEC2{}
		attempts := 0
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			attempts++
			if attempts == 1 {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return nil, &apiError{code: "InternalError", message: "transient backend error"}
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium", "t4g.small"}
		nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

		if err := h.startNAT(context.Background(), testAZ, nat); err == nil {
			t.Fatal("expected retry InternalError propagated so Lambda retries")
		}

		if mock.callCount("ModifyInstanceAttribute") != 1 {
			t.Fatalf("expected 1 ModifyInstanceAttribute call before stopping on retry InternalError, got %d", mock.callCount("ModifyInstanceAttribute"))
		}
		if mock.callCount("StartInstances") != 2 {
			t.Fatalf("expected 2 StartInstances calls, got %d", mock.callCount("StartInstances"))
		}
	})

	t.Run("does not modify when only current type is configured", func(t *testing.T) {
		mock := &mockEC2{}
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium"}
		nat := &Instance{InstanceID: "i-nat1", InstanceType: "c8gn.medium", StateName: "stopped"}

		h.startNAT(context.Background(), testAZ, nat)

		if mock.callCount("ModifyInstanceAttribute") != 0 {
			t.Fatalf("expected 0 ModifyInstanceAttribute calls, got %d", mock.callCount("ModifyInstanceAttribute"))
		}
	})

	t.Run("reconcile recovers stopped NAT via ModifyInstanceAttribute", func(t *testing.T) {
		mock := &mockEC2{}
		workTags := []ec2types.Tag{{Key: aws.String("App"), Value: aws.String("web")}}
		natTags := []ec2types.Tag{{Key: aws.String("nat-zero:managed"), Value: aws.String("true")}}
		workInst := makeTestInstance("i-work1", "pending", testVPC, testAZ, workTags, nil)
		natInst := makeTestInstance("i-nat1", "stopped", testVPC, testAZ, natTags, nil)
		natInst.InstanceType = ec2types.InstanceType("c8gn.medium")

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(natInst), nil
				}
			}
			return describeResponse(workInst), nil
		}
		mock.DescribeAddressesFn = func(ctx context.Context, params *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
			return &ec2.DescribeAddressesOutput{}, nil
		}

		currentType := "c8gn.medium"
		mock.ModifyInstanceAttributeFn = func(ctx context.Context, params *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error) {
			currentType = aws.ToString(params.InstanceType.Value)
			return &ec2.ModifyInstanceAttributeOutput{}, nil
		}
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			if currentType == "c8gn.medium" {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return &ec2.StartInstancesOutput{}, nil
		}

		h := newTestHandler(mock)
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "pending"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if currentType != "c7g.medium" {
			t.Fatalf("expected NAT resized to c7g.medium, got %q", currentType)
		}
		if mock.callCount("ModifyInstanceAttribute") != 1 {
			t.Fatalf("expected 1 ModifyInstanceAttribute call, got %d", mock.callCount("ModifyInstanceAttribute"))
		}
		if mock.callCount("StartInstances") != 2 {
			t.Fatalf("expected 2 StartInstances calls, got %d", mock.callCount("StartInstances"))
		}
	})

	t.Run("HandleRequest propagates transient start and launch errors for Lambda retry", func(t *testing.T) {
		workTags := []ec2types.Tag{{Key: aws.String("App"), Value: aws.String("web")}}
		natTags := []ec2types.Tag{{Key: aws.String("nat-zero:managed"), Value: aws.String("true")}}
		workInst := makeTestInstance("i-work1", "pending", testVPC, testAZ, workTags, nil)

		t.Run("stopped NAT transient StartInstances error propagates", func(t *testing.T) {
			mock := &mockEC2{}
			natInst := makeTestInstance("i-nat1", "stopped", testVPC, testAZ, natTags, nil)
			natInst.InstanceType = ec2types.InstanceType("c8gn.medium")

			mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
				if len(params.InstanceIds) > 0 {
					return describeResponse(workInst), nil
				}
				for _, f := range params.Filters {
					if aws.ToString(f.Name) == "tag:nat-zero:managed" {
						return describeResponse(natInst), nil
					}
				}
				return describeResponse(workInst), nil
			}
			mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
				return nil, &apiError{code: "InternalError", message: "transient error"}
			}

			h := newTestHandler(mock)
			h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

			if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "pending"}); err == nil {
				t.Fatal("expected HandleRequest to propagate transient StartInstances error")
			}
			if mock.callCount("ModifyInstanceAttribute") != 0 {
				t.Fatalf("expected 0 ModifyInstanceAttribute calls on transient error, got %d", mock.callCount("ModifyInstanceAttribute"))
			}
		})

		t.Run("missing NAT exhausted RunInstances error propagates", func(t *testing.T) {
			mock := &mockEC2{}
			mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
				if len(params.InstanceIds) > 0 {
					return describeResponse(workInst), nil
				}
				for _, f := range params.Filters {
					if aws.ToString(f.Name) == "tag:nat-zero:managed" {
						return describeResponse(), nil
					}
				}
				return describeResponse(workInst), nil
			}
			mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
				return &ec2.DescribeLaunchTemplatesOutput{
					LaunchTemplates: []ec2types.LaunchTemplate{{
						LaunchTemplateId:    aws.String("lt-123"),
						LatestVersionNumber: aws.Int64(1),
					}},
				}, nil
			}
			mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}

			h := newTestHandler(mock)
			h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

			if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "pending"}); err == nil {
				t.Fatal("expected HandleRequest to propagate exhausted RunInstances error")
			}
		})

		t.Run("launch template lookup error propagates while absent template returns nil", func(t *testing.T) {
			mock := &mockEC2{}
			mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
				if len(params.InstanceIds) > 0 {
					return describeResponse(workInst), nil
				}
				for _, f := range params.Filters {
					if aws.ToString(f.Name) == "tag:nat-zero:managed" {
						return describeResponse(), nil
					}
				}
				return describeResponse(workInst), nil
			}
			mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
				return nil, &apiError{code: "RequestLimitExceeded", message: "throttled"}
			}

			h := newTestHandler(mock)
			if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "pending"}); err == nil {
				t.Fatal("expected HandleRequest to propagate DescribeLaunchTemplates lookup error")
			}

			// Genuinely absent launch template (unconfigured AZ) still returns nil.
			mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
				return &ec2.DescribeLaunchTemplatesOutput{}, nil
			}
			if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "pending"}); err != nil {
				t.Fatalf("expected nil for absent launch template, got %v", err)
			}
		})

		t.Run("sweep propagates DescribeLaunchTemplates discovery errors", func(t *testing.T) {
			mock := &mockEC2{}
			mock.DescribeLaunchTemplatesFn = func(ctx context.Context, params *ec2.DescribeLaunchTemplatesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplatesOutput, error) {
				return nil, &apiError{code: "InternalError", message: "ec2 outage"}
			}

			h := newTestHandler(mock)
			if err := h.HandleRequest(context.Background(), Event{Action: "sweep"}); err == nil {
				t.Fatal("expected sweep to propagate findConfiguredAZs error")
			}
		})

		t.Run("async sweep enqueues Event self-invocation without running sweep synchronously", func(t *testing.T) {
			mock := &mockEC2{}
			lm := &mockLambda{}

			h := newTestHandler(mock)
			h.Lambda = lm
			h.FunctionName = "test-nat-nat-zero"

			if err := h.HandleRequest(context.Background(), Event{Action: "sweep", Async: true}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mock.callCount("DescribeLaunchTemplates") != 0 {
				t.Fatalf("expected no synchronous sweep calls, got %d", mock.callCount("DescribeLaunchTemplates"))
			}
			if len(lm.Calls) != 1 {
				t.Fatalf("expected 1 Lambda.Invoke call, got %d", len(lm.Calls))
			}
			req := lm.Calls[0]
			if aws.ToString(req.FunctionName) != "test-nat-nat-zero" {
				t.Errorf("expected FunctionName test-nat-nat-zero, got %q", aws.ToString(req.FunctionName))
			}
			if req.InvocationType != awslambdatypes.InvocationTypeEvent {
				t.Errorf("expected InvocationType Event, got %q", req.InvocationType)
			}
			if string(req.Payload) != `{"action":"sweep"}` {
				t.Errorf("expected payload {\"action\":\"sweep\"}, got %s", string(req.Payload))
			}

			lm.InvokeFn = func(ctx context.Context, params *awslambda.InvokeInput, optFns ...func(*awslambda.Options)) (*awslambda.InvokeOutput, error) {
				return nil, fmt.Errorf("AccessDeniedException")
			}
			if err := h.HandleRequest(context.Background(), Event{Action: "sweep", Async: true}); err == nil {
				t.Fatal("expected queueSweep error to propagate")
			}
		})
	})
}

func TestBlueGreenReplacementWithFallback(t *testing.T) {
	workTags := []ec2types.Tag{{Key: aws.String("App"), Value: aws.String("web")}}

	t.Run("replacement falls back across instance types on alternate slot preserving NatSlot and ConfigVersion tags", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		oldNAT.InstanceType = ec2types.InstanceType("c8gn.medium")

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

		var tried []string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			if aws.ToString(params.LaunchTemplate.LaunchTemplateId) != "lt-slot-b" {
				t.Errorf("expected replacement on lt-slot-b, got %q", aws.ToString(params.LaunchTemplate.LaunchTemplateId))
			}
			if len(params.TagSpecifications) == 0 {
				t.Fatal("expected TagSpecifications on replacement launch")
			}
			tags := params.TagSpecifications[0].Tags
			if tagValue(tags, "ConfigVersion") != "v2" || tagValue(tags, "NatSlot") != "b" {
				t.Errorf("expected ConfigVersion=v2 and NatSlot=b tags, got %#v", tags)
			}
			it := string(params.InstanceType)
			tried = append(tried, it)
			if it == "c8gn.xlarge" {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return &ec2.RunInstancesOutput{
				Instances: []ec2types.Instance{{InstanceId: aws.String("i-nat-b-fallback")}},
			}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}
		h.InstanceTypes = []string{"c8gn.xlarge", "c7g.medium"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(tried, []string{"c8gn.xlarge", "c7g.medium"}) {
			t.Fatalf("expected fallback sequence [c8gn.xlarge c7g.medium], got %v", tried)
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Errorf("expected old NAT to remain running during blue/green fallback, got %d terminations", mock.callCount("TerminateInstances"))
		}
	})

	t.Run("removing running NAT fallback type triggers blue/green replacement instead of immediate termination", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		oldNAT.InstanceType = ec2types.InstanceType("t4g.small")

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
		var launchedType, launchedLT string
		mock.RunInstancesFn = func(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
			launchedLT = aws.ToString(params.LaunchTemplate.LaunchTemplateId)
			launchedType = string(params.InstanceType)
			return &ec2.RunInstancesOutput{
				Instances: []ec2types.Instance{{InstanceId: aws.String("i-nat-new")}},
			}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v1"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if launchedLT != "lt-slot-b" || launchedType != "c8gn.medium" {
			t.Fatalf("expected blue/green replacement on lt-slot-b with c8gn.medium, got lt=%q type=%q", launchedLT, launchedType)
		}
		if mock.callCount("TerminateInstances") != 0 {
			t.Errorf("expected old NAT kept alive while blue/green replacement boots, got %d terminations", mock.callCount("TerminateInstances"))
		}
	})

	t.Run("stopped replacement NAT uses startNAT fallback", func(t *testing.T) {
		mock := &mockEC2{}
		workInst := makeTestInstance("i-work1", "running", testVPC, testAZ, workTags, nil)
		oldNAT := makeTestInstance("i-nat-old", "running", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v1")},
			{Key: aws.String("NatSlot"), Value: aws.String("a")},
		}, makeDualENIs("eni-pub-a", "eni-priv-a", "1.1.1.1"))
		newNAT := makeTestInstance("i-nat-new", "stopped", testVPC, testAZ, []ec2types.Tag{
			{Key: aws.String("nat-zero:managed"), Value: aws.String("true")},
			{Key: aws.String("ConfigVersion"), Value: aws.String("v2")},
			{Key: aws.String("NatSlot"), Value: aws.String("b")},
		}, makeDualENIs("eni-pub-b", "eni-priv-b", ""))
		newNAT.InstanceType = ec2types.InstanceType("c8gn.medium")

		mock.DescribeInstancesFn = func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			if len(params.InstanceIds) > 0 {
				return describeResponse(workInst), nil
			}
			for _, f := range params.Filters {
				if aws.ToString(f.Name) == "tag:nat-zero:managed" {
					return describeResponse(oldNAT, newNAT), nil
				}
			}
			return describeResponse(workInst), nil
		}

		currentType := "c8gn.medium"
		mock.ModifyInstanceAttributeFn = func(ctx context.Context, params *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error) {
			currentType = aws.ToString(params.InstanceType.Value)
			return &ec2.ModifyInstanceAttributeOutput{}, nil
		}
		mock.StartInstancesFn = func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
			if currentType == "c8gn.medium" {
				return nil, &apiError{code: "InsufficientInstanceCapacity", message: "no capacity"}
			}
			return &ec2.StartInstancesOutput{}, nil
		}

		h := newTestHandler(mock)
		h.ConfigVersion = "v2"
		h.RouteTableByAZ = map[string]string{testAZ: "rtb-priv-a"}
		h.InstanceTypes = []string{"c8gn.medium", "c7g.medium"}

		if err := h.HandleRequest(context.Background(), Event{InstanceID: "i-work1", State: "running"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if currentType != "c7g.medium" {
			t.Fatalf("expected stopped replacement NAT resized to c7g.medium, got %q", currentType)
		}
		if mock.callCount("ModifyInstanceAttribute") != 1 || mock.callCount("StartInstances") != 2 {
			t.Fatalf("expected 1 ModifyInstanceAttribute and 2 StartInstances calls, got mod=%d start=%d",
				mock.callCount("ModifyInstanceAttribute"), mock.callCount("StartInstances"))
		}
	})
}
