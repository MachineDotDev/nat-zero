package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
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

// parseInstanceTypesMap parses the JSON AZ -> ordered instance types mapping.
func parseInstanceTypesMap(v string) map[string][]string {
	m := map[string][]string{}
	v = strings.TrimSpace(v)
	if v == "" {
		return m
	}
	var raw map[string][]string
	if err := json.Unmarshal([]byte(v), &raw); err != nil {
		log.Printf("Warning: invalid INSTANCE_TYPES_BY_AZ JSON: %v", err)
		return m
	}
	for az, types := range raw {
		az = strings.TrimSpace(az)
		if az == "" {
			continue
		}
		seen := map[string]bool{}
		var clean []string
		for _, t := range types {
			t = strings.TrimSpace(t)
			if t != "" && !seen[t] {
				seen[t] = true
				clean = append(clean, t)
			}
		}
		if len(clean) > 0 {
			m[az] = clean
		}
	}
	return m
}

func main() {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		panic("unable to load AWS config: " + err.Error())
	}

	h := &Handler{
		EC2:               ec2.NewFromConfig(cfg),
		NATTagKey:         envOr("NAT_TAG_KEY", "nat-zero:managed"),
		NATTagValue:       envOr("NAT_TAG_VALUE", "true"),
		IgnoreTagKey:      envOr("IGNORE_TAG_KEY", "nat-zero:ignore"),
		IgnoreTagValue:    envOr("IGNORE_TAG_VALUE", "true"),
		TargetVPC:         os.Getenv("TARGET_VPC_ID"),
		ConfigVersion:     os.Getenv("CONFIG_VERSION"),
		AlwaysOnAZs:       parseAZSet(os.Getenv("ALWAYS_ON_AZS")),
		InstanceTypesByAZ: parseInstanceTypesMap(os.Getenv("INSTANCE_TYPES_BY_AZ")),
	}

	lambda.Start(h.HandleRequest)
}
