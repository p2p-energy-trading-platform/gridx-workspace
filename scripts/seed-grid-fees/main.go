package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	gridv1 "github.com/p2p-energy-trading-platform/go-sdk/v2/gen/gridx/grid/v1"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"
)

const (
	defaultTopic     = "grid.transfer"
	defaultBroker    = "localhost:9092"
	defaultGridFile  = "../../iot-simulation/config/grids.yaml"
	defaultFeeConfig = "config.yaml"
	infraEnvFile     = "../../gridx-infra/.env"
)

type gridsFile struct {
	Grids []struct {
		GridID string `yaml:"grid_id"`
	} `yaml:"grids"`
}

type feeConfig struct {
	AllowedPairs []routeConfig `yaml:"allowed_pairs"`
}

type routeConfig struct {
	SellerGridID  string `yaml:"seller_grid_id"`
	BuyerGridID   string `yaml:"buyer_grid_id"`
	GridFeePerKwh int64  `yaml:"grid_fee_per_kwh"`
}

type ruleState struct {
	allowed bool
	fee     int64
	version uint32
}

func main() {
	brokerDefault, err := kafkaBrokerFromEnvFile(infraEnvFile)
	if err != nil {
		log.Fatal(err)
	}

	var (
		brokers  = flag.String("brokers", envOr("KAFKA_BROKERS", brokerDefault), "Comma-separated Kafka broker addresses")
		topic    = flag.String("topic", envOr("KAFKA_GRID_TRANSFER_TOPIC", defaultTopic), "Grid transfer rules topic")
		gridPath = flag.String("grids", defaultGridFile, "Path to iot-simulation/config/grids.yaml")
		cfgPath  = flag.String("config", defaultFeeConfig, "Path to the development tariff and allowed-pairs configuration")
	)
	flag.Parse()

	if err := run(*brokers, *topic, *gridPath, *cfgPath); err != nil {
		log.Fatal(err)
	}
}

func run(brokers, topic, gridPath, cfgPath string) error {
	if strings.TrimSpace(brokers) == "" {
		return errors.New("at least one Kafka broker is required")
	}
	if strings.TrimSpace(topic) == "" {
		return errors.New("Kafka topic cannot be empty")
	}

	gridIDs, err := loadGridIDs(gridPath)
	if err != nil {
		return err
	}

	cfg, err := loadFeeConfig(cfgPath)
	if err != nil {
		return err
	}

	desired, err := buildDesiredRules(gridIDs, cfg)
	if err != nil {
		return err
	}

	brokerList := splitCSV(brokers)
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokerList...),
		kgo.ClientID("gridx-grid-fee-seeder"),
		kgo.ProduceRequestTimeout(10*time.Second),
	)
	if err != nil {
		return fmt.Errorf("create Kafka client: %w", err)
	}
	defer client.Close()

	admin := kadm.NewClient(client)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := ensureCompactedTopic(ctx, admin, topic); err != nil {
		return err
	}

	existing, err := readExistingRules(ctx, brokers, topic, admin)
	if err != nil {
		return err
	}

	records, err := buildRecords(desired, existing, topic, time.Now().UTC())
	if err != nil {
		return err
	}

	if len(records) == 0 {
		log.Printf("Grid transfer rules are already up to date; nothing to publish")
		return nil
	}

	results := client.ProduceSync(ctx, records...)
	if err := results.FirstErr(); err != nil {
		return fmt.Errorf("publish grid transfer rules: %w", err)
	}

	log.Printf("Published %d grid transfer rule(s) to topic %q", len(records), topic)
	return nil
}

func loadGridIDs(path string) (map[string]struct{}, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read grids file %q: %w", path, err)
	}

	var file gridsFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse grids file %q: %w", path, err)
	}

	if len(file.Grids) == 0 {
		return nil, errors.New("grids file contains no grids")
	}

	ids := make(map[string]struct{}, len(file.Grids))
	for _, grid := range file.Grids {
		id := strings.TrimSpace(grid.GridID)
		if id == "" {
			return nil, errors.New("grids file contains an empty grid_id")
		}
		if _, exists := ids[id]; exists {
			return nil, fmt.Errorf("duplicate grid_id %q in grids file", id)
		}
		ids[id] = struct{}{}
	}

	return ids, nil
}

func loadFeeConfig(path string) (feeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return feeConfig{}, fmt.Errorf("read fee configuration %q: %w", path, err)
	}

	var cfg feeConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return feeConfig{}, fmt.Errorf("parse fee configuration %q: %w", path, err)
	}

	return cfg, nil
}

func buildDesiredRules(gridIDs map[string]struct{}, cfg feeConfig) (map[string]ruleState, error) {
	if len(cfg.AllowedPairs) == 0 {
		return nil, errors.New("fee configuration contains no allowed_pairs")
	}

	desired := make(map[string]ruleState, len(cfg.AllowedPairs))
	for _, pair := range cfg.AllowedPairs {
		seller := strings.TrimSpace(pair.SellerGridID)
		buyer := strings.TrimSpace(pair.BuyerGridID)
		fee := pair.GridFeePerKwh

		if fee < 0 {
			return nil, fmt.Errorf("grid fee for allowed pair %q -> %q cannot be negative", seller, buyer)
		}

		if seller == "" || buyer == "" {
			return nil, errors.New("allowed pair contains an empty grid ID")
		}
		if seller == buyer {
			return nil, fmt.Errorf("grid %q cannot transfer to itself", seller)
		}
		if _, ok := gridIDs[seller]; !ok {
			return nil, fmt.Errorf("seller grid %q is not defined in grids.yaml", seller)
		}
		if _, ok := gridIDs[buyer]; !ok {
			return nil, fmt.Errorf("buyer grid %q is not defined in grids.yaml", buyer)
		}

		key := seller + ":" + buyer
		if _, exists := desired[key]; exists {
			return nil, fmt.Errorf("duplicate allowed pair %q", key)
		}

		desired[key] = ruleState{
			allowed: true,
			fee:     fee,
		}
	}

	return desired, nil
}

func ensureCompactedTopic(ctx context.Context, admin *kadm.Client, topic string) error {
	details, err := admin.ListTopics(ctx, topic)
	if err != nil {
		return fmt.Errorf("list Kafka topic %q: %w", topic, err)
	}

	if _, exists := details[topic]; !exists {
		configs := map[string]*string{
			"cleanup.policy": stringPtr("compact"),
		}
		if _, err := admin.CreateTopic(ctx, 1, 1, configs, topic); err != nil {
			// A concurrent creator may have created it after ListTopics.
			details, listErr := admin.ListTopics(ctx, topic)
			if listErr != nil {
				return fmt.Errorf("create topic %q: %w", topic, err)
			}
			if _, exists := details[topic]; !exists {
				return fmt.Errorf("create topic %q: %w", topic, err)
			}
		}
	}

	responses, err := admin.AlterTopicConfigs(ctx, []kadm.AlterConfig{
		{
			Name:  "cleanup.policy",
			Value: stringPtr("compact"),
		},
	}, topic)
	if err != nil {
		return fmt.Errorf("set compact cleanup policy on topic %q: %w", topic, err)
	}
	_, err = responses.On(topic, func(response *kadm.AlterConfigsResponse) error {
		if response.Err != nil {
			return fmt.Errorf("configure topic %q: %w", topic, response.Err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("configure compacted topic %q: %w", topic, err)
	}

	return nil
}

func readExistingRules(
	ctx context.Context,
	brokers string,
	topic string,
	admin *kadm.Client,
) (map[string]ruleState, error) {
	startOffsets, err := admin.ListStartOffsets(ctx, topic)
	if err != nil {
		return nil, fmt.Errorf("list start offsets for %q: %w", topic, err)
	}
	endOffsets, err := admin.ListEndOffsets(ctx, topic)
	if err != nil {
		return nil, fmt.Errorf("list end offsets for %q: %w", topic, err)
	}

	starts := make(map[int32]kgo.Offset)
	startPositions := make(map[int32]int64)
	ends := make(map[int32]int64)

	for partition, start := range startOffsets[topic] {
		if start.Err != nil {
			return nil, fmt.Errorf("read start offset for partition %d: %w", partition, start.Err)
		}
		end, ok := endOffsets.Lookup(topic, partition)
		if !ok {
			return nil, fmt.Errorf("missing end offset for partition %d", partition)
		}
		if end.Err != nil {
			return nil, fmt.Errorf("read end offset for partition %d: %w", partition, end.Err)
		}
		if end.Offset < 0 || start.Offset < 0 {
			return nil, fmt.Errorf("invalid offsets for partition %d", partition)
		}

		starts[partition] = kgo.NewOffset().At(start.Offset)
		startPositions[partition] = start.Offset
		ends[partition] = end.Offset
	}

	if len(starts) == 0 {
		return map[string]ruleState{}, nil
	}

	consumer, err := kgo.NewClient(
		kgo.SeedBrokers(splitCSV(brokers)...),
		kgo.ClientID("gridx-grid-fee-seeder-reader"),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
			topic: starts,
		}),
		kgo.FetchMaxWait(250*time.Millisecond),
	)
	if err != nil {
		return nil, fmt.Errorf("create Kafka reader: %w", err)
	}
	defer consumer.Close()

	existing := make(map[string]ruleState)
	done := make(map[int32]bool)

	for partition, end := range ends {
		if startPositions[partition] >= end {
			done[partition] = true
		}
	}

	for !allDone(done, ends) {
		pollCtx, pollCancel := context.WithTimeout(ctx, 2*time.Second)
		fetches := consumer.PollFetches(pollCtx)
		pollCancel()

		if ctx.Err() != nil {
			return nil, fmt.Errorf("reading existing rules from %q: %w", topic, ctx.Err())
		}
		if fetches.IsClientClosed() {
			return nil, errors.New("Kafka reader closed before existing rules were read")
		}

		var fetchErr error
		fetches.EachError(func(fetchTopic string, partition int32, err error) {
			if fetchTopic == topic && err != nil && fetchErr == nil {
				fetchErr = fmt.Errorf(
					"Kafka fetch error for %s partition %d: %w",
					fetchTopic, partition, err,
				)
			}
		})
		if fetchErr != nil {
			return nil, fetchErr
		}

		var readErr error
		fetches.EachPartition(func(partitionFetch kgo.FetchTopicPartition) {
			if readErr != nil || partitionFetch.Topic != topic || done[partitionFetch.Partition] {
				return
			}

			end, exists := ends[partitionFetch.Partition]
			if !exists {
				return
			}

			for _, record := range partitionFetch.Records {
				if record.Offset >= end || record.Value == nil {
					continue
				}

				var rule gridv1.GridTransferRule
				if err := proto.Unmarshal(record.Value, &rule); err != nil {
					readErr = fmt.Errorf(
						"decode GridTransferRule at %s/%d/%d: %w",
						topic, record.Partition, record.Offset, err,
					)
					return
				}

				if rule.SellerGridId == "" || rule.BuyerGridId == "" {
					readErr = fmt.Errorf(
						"invalid GridTransferRule at %s/%d/%d: missing grid ID",
						topic, record.Partition, record.Offset,
					)
					return
				}

				key := rule.SellerGridId + ":" + rule.BuyerGridId
				existing[key] = ruleState{
					allowed: rule.Allowed,
					fee:     rule.GridFeePerKwh,
					version: rule.Version,
				}
			}

			// A partition is complete only after its captured end is reached
			// and a subsequent fetch returns no records.
			if partitionFetch.HighWatermark >= end && len(partitionFetch.Records) == 0 {
				done[partitionFetch.Partition] = true
			}
		})

		if readErr != nil {
			return nil, readErr
		}

		if err := fetches.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("read existing rules from %q: %w", topic, err)
		}
	}

	return existing, nil
}

func buildRecords(
	desired map[string]ruleState,
	existing map[string]ruleState,
	topic string,
	updatedAt time.Time,
) ([]*kgo.Record, error) {
	keys := make(map[string]struct{}, len(desired)+len(existing))
	for key := range desired {
		keys[key] = struct{}{}
	}
	for key := range existing {
		keys[key] = struct{}{}
	}

	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)

	records := make([]*kgo.Record, 0, len(ordered))
	for _, key := range ordered {
		next, configured := desired[key]
		previous, found := existing[key]

		if !configured {
			if !found || !previous.allowed {
				continue
			}
			next = ruleState{
				allowed: false,
				fee:     previous.fee,
			}
		}

		if found && previous.allowed == next.allowed && previous.fee == next.fee {
			continue
		}

		var version uint32 = 1
		if found {
			if previous.version == math.MaxUint32 {
				return nil, fmt.Errorf("rule %q has reached the maximum version", key)
			}
			version = previous.version + 1
		}

		parts := strings.SplitN(key, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid rule key %q", key)
		}

		rule := &gridv1.GridTransferRule{
			SellerGridId:  parts[0],
			BuyerGridId:   parts[1],
			Allowed:       next.allowed,
			GridFeePerKwh: next.fee,
			Version:       version,
			UpdatedAt:     timestamppb.New(updatedAt),
		}

		value, err := proto.Marshal(rule)
		if err != nil {
			return nil, fmt.Errorf("marshal rule %q: %w", key, err)
		}

		records = append(records, &kgo.Record{
			Topic: topic,
			Key:   []byte(key),
			Value: value,
		})
	}

	return records, nil
}

func allDone(done map[int32]bool, ends map[int32]int64) bool {
	for partition := range ends {
		if !done[partition] {
			return false
		}
	}
	return true
}

func splitCSV(value string) []string {
	var result []string
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			result = append(result, item)
		}
	}
	return result
}

func kafkaBrokerFromEnvFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read Kafka settings from %q: %w", path, err)
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "KAFKA_PORT" {
			continue
		}

		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') ||
			(value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		} else if comment := strings.Index(value, "#"); comment >= 0 {
			value = strings.TrimSpace(value[:comment])
		}

		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("invalid KAFKA_PORT in %q", path)
		}
		return fmt.Sprintf("localhost:%d", port), nil
	}

	return "", fmt.Errorf("KAFKA_PORT not found in %q", path)
}

func envOr(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func stringPtr(value string) *string {
	return &value
}
