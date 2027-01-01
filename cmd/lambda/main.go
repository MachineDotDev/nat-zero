package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
)

const (
	defaultCutoverReadinessTimeout = 60 * time.Second
	defaultCutoverPollInterval     = 2 * time.Second
	defaultCutoverEIPSettle        = 3 * time.Second
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// parseAZSet turns a comma-separated AZ list into a set; empty means none.
func parseAZSet(v string) map[string]bool {
	set := map[string]bool{}
	for _, az := range strings.Split(v, ",") {
		if az = strings.TrimSpace(az); az != "" {
			set[az] = true
		}
	}
	return set
}

// parseInstanceTypes turns a comma-separated instance type list into a
// deduplicated ordered slice.
func parseInstanceTypes(v string) []string {
	seen := map[string]bool{}
	var types []string
	for _, t := range strings.Split(v, ",") {
		if t = strings.TrimSpace(t); t != "" && !seen[t] {
			seen[t] = true
			types = append(types, t)
		}
	}
	return types
}

// parseInstanceTypeByAZ parses the JSON AZ -> primary instance type override map.
func parseInstanceTypeByAZ(v string) map[string]string {
	m := map[string]string{}
	v = strings.TrimSpace(v)
	if v == "" {
		return m
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(v), &raw); err != nil {
		log.Printf("Warning: invalid INSTANCE_TYPE_BY_AZ JSON: %v", err)
		return m
	}
	for az, t := range raw {
		az = strings.TrimSpace(az)
		t = strings.TrimSpace(t)
		if az != "" && t != "" {
			m[az] = t
		}
	}
	return m
}

// parseRouteTableMap parses the JSON AZ -> route table ID mapping.
func parseRouteTableMap(v string) map[string]string {
	m := map[string]string{}
	v = strings.TrimSpace(v)
	if v == "" {
		return m
	}
	if err := json.Unmarshal([]byte(v), &m); err != nil {
		log.Printf("Warning: invalid ROUTE_TABLE_BY_AZ JSON: %v", err)
		return map[string]string{}
	}
	return m
}

func parseCutoverReadinessTimeout(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return defaultCutoverReadinessTimeout
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs <= 0 {
		log.Printf("Warning: invalid CUTOVER_READINESS_TIMEOUT_SECONDS=%q, using default %s", v, defaultCutoverReadinessTimeout)
		return defaultCutoverReadinessTimeout
	}
	return time.Duration(secs) * time.Second
}

func main() {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		panic("unable to load AWS config: " + err.Error())
	}

	h := &Handler{
		EC2:                     ec2.NewFromConfig(cfg),
		Lambda:                  awslambda.NewFromConfig(cfg),
		FunctionName:            os.Getenv("AWS_LAMBDA_FUNCTION_NAME"),
		NATTagKey:               envOr("NAT_TAG_KEY", "nat-zero:managed"),
		NATTagValue:             envOr("NAT_TAG_VALUE", "true"),
		IgnoreTagKey:            envOr("IGNORE_TAG_KEY", "nat-zero:ignore"),
		IgnoreTagValue:          envOr("IGNORE_TAG_VALUE", "true"),
		TargetVPC:               os.Getenv("TARGET_VPC_ID"),
		ConfigVersion:           os.Getenv("CONFIG_VERSION"),
		AlwaysOnAZs:             parseAZSet(os.Getenv("ALWAYS_ON_AZS")),
		RouteTableByAZ:          parseRouteTableMap(os.Getenv("ROUTE_TABLE_BY_AZ")),
		CutoverReadinessTimeout: parseCutoverReadinessTimeout(os.Getenv("CUTOVER_READINESS_TIMEOUT_SECONDS")),
		CutoverPollInterval:     defaultCutoverPollInterval,
		CutoverEIPSettle:        defaultCutoverEIPSettle,
		DefaultInstanceType:     strings.TrimSpace(os.Getenv("DEFAULT_INSTANCE_TYPE")),
		InstanceTypes:           parseInstanceTypes(os.Getenv("INSTANCE_TYPES")),
		InstanceTypeByAZ:        parseInstanceTypeByAZ(os.Getenv("INSTANCE_TYPE_BY_AZ")),
	}

	lambda.Start(h.HandleRequest)
}
