package main

import (
	"math"
	"testing"
	"time"

	gridv1 "github.com/p2p-energy-trading-platform/go-sdk/v2/gen/gridx/grid/v1"
	"google.golang.org/protobuf/proto"
)

func TestBuildDesiredRules(t *testing.T) {
	gridIDs := map[string]struct{}{
		"grid01": {},
		"grid02": {},
	}

	cfg := feeConfig{}
	cfg.DevelopmentTariff.GridFeePerKwh = 100
	cfg.AllowedPairs = []routeConfig{
		{SellerGridID: "grid01", BuyerGridID: "grid02"},
	}

	got, err := buildDesiredRules(gridIDs, cfg)
	if err != nil {
		t.Fatalf("buildDesiredRules() error = %v", err)
	}

	rule, ok := got["grid01:grid02"]
	if !ok {
		t.Fatal("expected grid01:grid02 rule")
	}
	if !rule.allowed || rule.fee != 100 || rule.version != 0 {
		t.Fatalf("unexpected desired rule: %+v", rule)
	}
}

func TestBuildDesiredRulesRejectsInvalidPairs(t *testing.T) {
	gridIDs := map[string]struct{}{
		"grid01": {},
		"grid02": {},
	}

	tests := []struct {
		name  string
		pairs []routeConfig
		fee   int64
	}{
		{
			name:  "empty routes",
			pairs: nil,
			fee:   100,
		},
		{
			name: "unknown seller",
			pairs: []routeConfig{
				{SellerGridID: "unknown", BuyerGridID: "grid02"},
			},
			fee: 100,
		},
		{
			name: "unknown buyer",
			pairs: []routeConfig{
				{SellerGridID: "grid01", BuyerGridID: "unknown"},
			},
			fee: 100,
		},
		{
			name: "self route",
			pairs: []routeConfig{
				{SellerGridID: "grid01", BuyerGridID: "grid01"},
			},
			fee: 100,
		},
		{
			name: "duplicate route",
			pairs: []routeConfig{
				{SellerGridID: "grid01", BuyerGridID: "grid02"},
				{SellerGridID: "grid01", BuyerGridID: "grid02"},
			},
			fee: 100,
		},
		{
			name: "negative tariff",
			pairs: []routeConfig{
				{SellerGridID: "grid01", BuyerGridID: "grid02"},
			},
			fee: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := feeConfig{}
			cfg.DevelopmentTariff.GridFeePerKwh = tt.fee
			cfg.AllowedPairs = tt.pairs

			if _, err := buildDesiredRules(gridIDs, cfg); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestBuildRecordsVersioningAndRemoval(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		desired  map[string]ruleState
		existing map[string]ruleState
		want     int
		key      string
		allowed  bool
		fee      int64
		version  uint32
	}{
		{
			name: "new rule",
			desired: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 100},
			},
			existing: map[string]ruleState{},
			want:     1,
			key:      "grid01:grid02",
			allowed:  true,
			fee:      100,
			version:  1,
		},
		{
			name: "changed tariff",
			desired: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 150},
			},
			existing: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 100, version: 3},
			},
			want:    1,
			key:     "grid01:grid02",
			allowed: true,
			fee:     150,
			version: 4,
		},
		{
			name:    "removed route",
			desired: map[string]ruleState{},
			existing: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 100, version: 3},
			},
			want:    1,
			key:     "grid01:grid02",
			allowed: false,
			fee:     100,
			version: 4,
		},
		{
			name: "unchanged rule",
			desired: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 100},
			},
			existing: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 100, version: 3},
			},
			want: 0,
		},
		{
			name: "re-enabled route",
			desired: map[string]ruleState{
				"grid01:grid02": {allowed: true, fee: 100},
			},
			existing: map[string]ruleState{
				"grid01:grid02": {allowed: false, fee: 100, version: 3},
			},
			want:    1,
			key:     "grid01:grid02",
			allowed: true,
			fee:     100,
			version: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			records, err := buildRecords(tt.desired, tt.existing, "grid.transfer", now)
			if err != nil {
				t.Fatalf("buildRecords() error = %v", err)
			}

			if len(records) != tt.want {
				t.Fatalf("got %d records, want %d", len(records), tt.want)
			}
			if tt.want == 0 {
				return
			}

			record := records[0]
			if string(record.Key) != tt.key {
				t.Fatalf("Kafka key = %q, want %q", record.Key, tt.key)
			}
			if record.Topic != "grid.transfer" {
				t.Fatalf("topic = %q, want grid.transfer", record.Topic)
			}

			var rule gridv1.GridTransferRule
			if err := proto.Unmarshal(record.Value, &rule); err != nil {
				t.Fatalf("unmarshal record: %v", err)
			}

			if rule.Allowed != tt.allowed {
				t.Errorf("allowed = %v, want %v", rule.Allowed, tt.allowed)
			}
			if rule.GridFeePerKwh != tt.fee {
				t.Errorf("fee = %d, want %d", rule.GridFeePerKwh, tt.fee)
			}
			if rule.Version != tt.version {
				t.Errorf("version = %d, want %d", rule.Version, tt.version)
			}
			if rule.SellerGridId != "grid01" || rule.BuyerGridId != "grid02" {
				t.Errorf("unexpected grid IDs: %s -> %s", rule.SellerGridId, rule.BuyerGridId)
			}
			if rule.UpdatedAt == nil || !rule.UpdatedAt.AsTime().Equal(now) {
				t.Errorf("updated_at = %v, want %v", rule.UpdatedAt, now)
			}
		})
	}
}

func TestBuildRecordsRejectsVersionOverflow(t *testing.T) {
	desired := map[string]ruleState{
		"grid01:grid02": {allowed: true, fee: 200},
	}
	existing := map[string]ruleState{
		"grid01:grid02": {
			allowed: true,
			fee:     100,
			version: math.MaxUint32,
		},
	}

	if _, err := buildRecords(desired, existing, "grid.transfer", time.Now()); err == nil {
		t.Fatal("expected version overflow error")
	}
}
