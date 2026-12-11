package kafka

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"event-ticketing-system/internal/config"

	kafkago "github.com/segmentio/kafka-go"
)

const topicEnsureTimeout = 10 * time.Second

func EnsureTopics(ctx context.Context, cfg *config.Config) error {
	if cfg == nil || len(cfg.Kafka.Brokers) == 0 {
		return nil
	}

	ensureCtx, cancel := context.WithTimeout(ctx, topicEnsureTimeout)
	defer cancel()

	// The admin client sends CreateTopics to the controller, which a plain broker connection doesn't.
	client := &kafkago.Client{Addr: kafkago.TCP(cfg.Kafka.Brokers...), Transport: cfg.Kafka.Transport}
	meta, err := client.Metadata(ensureCtx, &kafkago.MetadataRequest{})
	if err != nil {
		return fmt.Errorf("read kafka topics: %w", err)
	}
	existingTopics := make(map[string]struct{}, len(meta.Topics))
	for _, topic := range meta.Topics {
		existingTopics[topic.Name] = struct{}{}
	}

	topicConfigs := missingTopicConfigs(cfg, existingTopics)
	if len(topicConfigs) == 0 {
		return nil
	}

	resp, err := client.CreateTopics(ensureCtx, &kafkago.CreateTopicsRequest{Topics: topicConfigs})
	if err != nil {
		return fmt.Errorf("create kafka topics: %w", err)
	}
	for _, topic := range topicConfigs {
		if topicErr := resp.Errors[topic.Topic]; topicErr != nil && !errors.Is(topicErr, kafkago.TopicAlreadyExists) {
			return fmt.Errorf("create kafka topic %s: %w", topic.Topic, topicErr)
		}
		log.Printf("Kafka topic ensured: %s partitions=%d replication_factor=%d", topic.Topic, topic.NumPartitions, topic.ReplicationFactor)
	}
	return nil
}

func missingTopicConfigs(cfg *config.Config, existingTopics map[string]struct{}) []kafkago.TopicConfig {
	names := []string{
		cfg.Kafka.BookingEventsTopic,
		cfg.Kafka.BookingEventsDLQTopic,
		cfg.Kafka.BookingCommandsTopic,
		cfg.Kafka.PurchaseCommandsTopic,
		cfg.Kafka.BookingDLQTopic,
		cfg.Kafka.PurchaseDLQTopic,
	}

	partitions := cfg.Kafka.TopicPartitions
	if partitions <= 0 {
		partitions = 6
	}

	replicationFactor := cfg.Kafka.TopicReplicationFactor
	if replicationFactor <= 0 {
		replicationFactor = 1
	}

	topicConfigs := make([]kafkago.TopicConfig, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}

		if _, ok := existingTopics[name]; ok {
			continue
		}

		topicConfigs = append(topicConfigs, kafkago.TopicConfig{
			Topic:             name,
			NumPartitions:     partitions,
			ReplicationFactor: replicationFactor,
		})
	}

	return topicConfigs
}
