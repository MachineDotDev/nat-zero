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
)

const defaultCutoverWarmup = 25 * time.Second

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

func parseCutoverWarmup(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return defaultCutoverWarmup
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs < 0 {
		log.Printf("Warning: invalid CUTOVER_WARMUP_SECONDS=%q, using default %s", v, defaultCutoverWarmup)
		return defaultCutoverWarmup
	}
	return time.Duration(secs) * time.Second
}

func main() {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		panic("unable to load AWS config: " + err.Error())
	}

	h := &Handler{
		EC2:            ec2.NewFromConfig(cfg),
		NATTagKey:      envOr("NAT_TAG_KEY", "nat-zero:managed"),
		NATTagValue:    envOr("NAT_TAG_VALUE", "true"),
		IgnoreTagKey:   envOr("IGNORE_TAG_KEY", "nat-zero:ignore"),
		IgnoreTagValue: envOr("IGNORE_TAG_VALUE", "true"),
		TargetVPC:      os.Getenv("TARGET_VPC_ID"),
		ConfigVersion:  os.Getenv("CONFIG_VERSION"),
		AlwaysOnAZs:    parseAZSet(os.Getenv("ALWAYS_ON_AZS")),
		RouteTableByAZ: parseRouteTableMap(os.Getenv("ROUTE_TABLE_BY_AZ")),
		CutoverWarmup:  parseCutoverWarmup(os.Getenv("CUTOVER_WARMUP_SECONDS")),
	}

	lambda.Start(h.HandleRequest)
}
