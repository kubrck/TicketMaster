package config

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl"
	"github.com/segmentio/kafka-go/sasl/plain"
	"github.com/segmentio/kafka-go/sasl/scram"
)

// DefaultGeminiURL is Gemini's OpenAI-style API.
const DefaultGeminiURL = "https://generativelanguage.googleapis.com/v1beta/openai"

type Config struct {
	Server    ServerConfig
	Database  DatabaseConfig
	Redis     RedisConfig
	Kafka     KafkaConfig
	JWT       JWTConfig
	Booking   BookingConfig
	Queue     QueueConfig
	WebSocket WebSocketConfig
	Razorpay  RazorpayConfig
	// GoogleClientID is the OAuth web client ID that Google sign-in tokens must be issued for; empty turns Google sign-in off.
	GoogleClientID string
	// GeminiAPIKey runs the booking assistant; empty turns the assistant off.
	GeminiAPIKey string
	GeminiURL    string
}

type ServerConfig struct {
	Port               string
	GinMode            string
	ReadTimeoutSec     int
	WriteTimeoutSec    int
	IdleTimeoutSec     int
	ShutdownTimeoutSec int
}

type DatabaseConfig struct {
	URL          string
	Host         string
	Port         string
	User         string
	Password     string
	Name         string
	SSLMode      string
	ReadHost     string
	ReadPort     string
	ReadUser     string
	ReadPassword string
	ReadURL      string
}

func (d DatabaseConfig) DSN() string {
	if d.URL != "" {
		return d.URL
	}
	return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
		d.Host, d.Port, d.User, d.Password, d.Name, d.SSLMode)
}

func (d DatabaseConfig) ReadDSN() string {
	if d.ReadURL != "" {
		return d.ReadURL
	}
	if d.ReadHost == "" {
		return ""
	}

	readHost := d.ReadHost
	readPort := d.ReadPort
	if readPort == "" {
		readPort = d.Port
	}
	readUser := d.ReadUser
	if readUser == "" {
		readUser = d.User
	}
	readPassword := d.ReadPassword
	if readPassword == "" {
		readPassword = d.Password
	}

	return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
		readHost, readPort, readUser, readPassword, d.Name, d.SSLMode)
}

type RedisConfig struct {
	URL      string
	Host     string
	Port     string
	Password string
	DB       int
}

func (r RedisConfig) Addr() string {
	return fmt.Sprintf("%s:%s", r.Host, r.Port)
}

type KafkaConfig struct {
	Brokers                []string
	BookingEventsTopic     string
	BookingEventsDLQTopic  string
	BookingCommandsTopic   string
	PurchaseCommandsTopic  string
	BookingDLQTopic        string
	PurchaseDLQTopic       string
	ClientID               string
	RequiredAcks           string
	Async                  bool
	TopicPartitions        int
	TopicReplicationFactor int
	// Dialer (readers, consumer groups) and Transport (writers, admin client) carry the
	// SASL/TLS settings, so every Kafka connection authenticates the same way.
	Dialer    *kafkago.Dialer
	Transport *kafkago.Transport
}

type JWTConfig struct {
	Secret      string
	ExpiryHours int
}

func (j JWTConfig) ExpiryDuration() time.Duration {
	return time.Duration(j.ExpiryHours) * time.Hour
}

type BookingConfig struct {
	ReservationTimeoutMinutes    int
	AdmissionWindowSec           int
	AdmissionEventLimit          int
	AdmissionClientLimit         int
	ExpiryReleaseConcurrency     int
	ExpiryReleasePartitionCount  int
	ExpiryReleasePartitionOffset int
}

func (b BookingConfig) ReservationTimeout() time.Duration {
	return time.Duration(b.ReservationTimeoutMinutes) * time.Minute
}

func (b BookingConfig) AdmissionWindow() time.Duration {
	return time.Duration(b.AdmissionWindowSec) * time.Second
}

// WebSocketConfig holds WebSocket configuration.
type WebSocketConfig struct {
	AllowedOrigins []string
}

type QueueConfig struct {
	MaxRetries               int
	MonitorIntervalSec       int
	AlertBookingQueueLength  int64
	AlertPurchaseQueueLength int64
	AlertBookingPending      int64
	AlertPurchasePending     int64
	AlertBookingDLQ          int64
	AlertPurchaseDLQ         int64
}

// IsOriginAllowed checks if an origin is allowed for WebSocket connections.
func (w WebSocketConfig) IsOriginAllowed(origin string) bool {
	if len(w.AllowedOrigins) == 0 {
		return true
	}
	for _, allowed := range w.AllowedOrigins {
		if allowed == "*" || allowed == origin {
			return true
		}
	}
	return false
}

// RazorpayConfig holds the Razorpay payment gateway's API keys (test keys start rzp_test_).
type RazorpayConfig struct {
	KeyID         string
	KeySecret     string
	WebhookSecret string
	Currency      string
}

// IsConfigured reports whether real payments are on; otherwise they are simulated.
func (r RazorpayConfig) IsConfigured() bool {
	return r.KeyID != "" && r.KeySecret != ""
}

func Load() (*Config, error) {
	_ = godotenv.Load()

	config := &Config{
		Server: ServerConfig{
			Port:               getEnv("PORT", "8080"),
			GinMode:            getEnv("GIN_MODE", "release"),
			ReadTimeoutSec:     getEnvAsInt("HTTP_READ_TIMEOUT_SEC", 10),
			WriteTimeoutSec:    getEnvAsInt("HTTP_WRITE_TIMEOUT_SEC", 15),
			IdleTimeoutSec:     getEnvAsInt("HTTP_IDLE_TIMEOUT_SEC", 60),
			ShutdownTimeoutSec: getEnvAsInt("HTTP_SHUTDOWN_TIMEOUT_SEC", 10),
		},
		Database: DatabaseConfig{
			URL:          firstEnv("DATABASE_URL", "POSTGRES_URL"),
			Host:         getEnv("DB_HOST", "localhost"),
			Port:         getEnv("DB_PORT", "5432"),
			User:         getEnv("DB_USER", "postgres"),
			Password:     getEnv("DB_PASSWORD", "postgres"),
			Name:         getEnv("DB_NAME", "event_ticketing"),
			SSLMode:      getEnv("DB_SSLMODE", "disable"),
			ReadHost:     getEnv("DB_READ_HOST", ""),
			ReadPort:     getEnv("DB_READ_PORT", ""),
			ReadUser:     getEnv("DB_READ_USER", ""),
			ReadPassword: getEnv("DB_READ_PASSWORD", ""),
			ReadURL:      getEnv("DB_READ_URL", ""),
		},
		Redis: RedisConfig{
			URL:      firstEnv("REDIS_URL", "RAILWAY_REDIS_URL"),
			Host:     getEnv("REDIS_HOST", "localhost"),
			Port:     getEnv("REDIS_PORT", "6379"),
			Password: getEnv("REDIS_PASSWORD", ""),
			DB:       getEnvAsInt("REDIS_DB", 0),
		},
		Kafka: KafkaConfig{
			Brokers:                getKafkaBrokers(),
			BookingEventsTopic:     getEnv("KAFKA_BOOKING_EVENTS_TOPIC", "booking-events"),
			BookingEventsDLQTopic:  getEnv("KAFKA_BOOKING_EVENTS_DLQ_TOPIC", "booking-events-dlq"),
			BookingCommandsTopic:   getEnv("KAFKA_BOOKING_COMMANDS_TOPIC", "booking-commands"),
			PurchaseCommandsTopic:  getEnv("KAFKA_PURCHASE_COMMANDS_TOPIC", "purchase-commands"),
			BookingDLQTopic:        getEnv("KAFKA_BOOKING_DLQ_TOPIC", "booking-commands-dlq"),
			PurchaseDLQTopic:       getEnv("KAFKA_PURCHASE_DLQ_TOPIC", "purchase-commands-dlq"),
			ClientID:               getEnv("KAFKA_CLIENT_ID", "ticketmaster-api"),
			RequiredAcks:           strings.ToLower(getEnv("KAFKA_REQUIRED_ACKS", "leader")),
			Async:                  getEnvAsBool("KAFKA_ASYNC", true),
			TopicPartitions:        getEnvAsInt("KAFKA_TOPIC_PARTITIONS", 6),
			TopicReplicationFactor: getEnvAsInt("KAFKA_TOPIC_REPLICATION_FACTOR", 1),
		},
		JWT: JWTConfig{
			Secret:      getEnv("JWT_SECRET", "your-super-secret-jwt-key-change-this-in-production"),
			ExpiryHours: getEnvAsInt("JWT_EXPIRY_HOURS", 24),
		},
		Booking: BookingConfig{
			ReservationTimeoutMinutes:    getEnvAsInt("RESERVATION_TIMEOUT_MINUTES", 10),
			AdmissionWindowSec:           getEnvAsInt("BOOKING_ADMISSION_WINDOW_SEC", 60),
			AdmissionEventLimit:          getEnvAsInt("BOOKING_ADMISSION_EVENT_LIMIT", 5000),
			AdmissionClientLimit:         getEnvAsInt("BOOKING_ADMISSION_CLIENT_LIMIT", 10),
			ExpiryReleaseConcurrency:     getEnvAsInt("EXPIRY_RELEASE_CONCURRENCY", 4),
			ExpiryReleasePartitionCount:  getEnvAsInt("EXPIRY_RELEASE_PARTITION_COUNT", 0),
			ExpiryReleasePartitionOffset: getEnvAsInt("EXPIRY_RELEASE_PARTITION_OFFSET", 0),
		},
		Queue: QueueConfig{
			MaxRetries:               getEnvAsInt("QUEUE_MAX_RETRIES", 3),
			MonitorIntervalSec:       getEnvAsInt("QUEUE_MONITOR_INTERVAL_SEC", 15),
			AlertBookingQueueLength:  getEnvAsInt64("QUEUE_ALERT_BOOKING_QUEUE_LENGTH", 5000),
			AlertPurchaseQueueLength: getEnvAsInt64("QUEUE_ALERT_PURCHASE_QUEUE_LENGTH", 5000),
			AlertBookingPending:      getEnvAsInt64("QUEUE_ALERT_BOOKING_PENDING", 1000),
			AlertPurchasePending:     getEnvAsInt64("QUEUE_ALERT_PURCHASE_PENDING", 1000),
			AlertBookingDLQ:          getEnvAsInt64("QUEUE_ALERT_BOOKING_DLQ", 10),
			AlertPurchaseDLQ:         getEnvAsInt64("QUEUE_ALERT_PURCHASE_DLQ", 10),
		},
		WebSocket: WebSocketConfig{
			AllowedOrigins: getEnvAsStringSlice("WEBSOCKET_ALLOWED_ORIGINS", []string{}),
		},
		Razorpay: RazorpayConfig{
			KeyID:         getEnv("RAZORPAY_KEY_ID", ""),
			KeySecret:     getEnv("RAZORPAY_KEY_SECRET", ""),
			WebhookSecret: getEnv("RAZORPAY_WEBHOOK_SECRET", ""),
			Currency:      getEnv("RAZORPAY_CURRENCY", "INR"),
		},
		GoogleClientID: getEnv("GOOGLE_CLIENT_ID", ""),
		GeminiAPIKey:   getEnv("GEMINI_API_KEY", ""),
		GeminiURL:      getEnv("GEMINI_URL", DefaultGeminiURL),
	}

	var err error
	if config.Kafka.Dialer, config.Kafka.Transport, err = kafkaSecurity(
		getEnv("KAFKA_SASL_MECHANISM", ""), getEnv("KAFKA_USERNAME", ""), getEnv("KAFKA_PASSWORD", ""),
		getEnvAsBool("KAFKA_TLS", false), getEnv("KAFKA_CA_CERT", ""),
	); err != nil {
		return nil, err
	}

	return config, nil
}

// kafkaSecurity builds the connection settings for a managed Kafka (e.g. Aiven: SCRAM-SHA-512
// over TLS with the service's CA). All empty means plaintext, as in local Docker.
func kafkaSecurity(mechanism, username, password string, useTLS bool, caPEM string) (*kafkago.Dialer, *kafkago.Transport, error) {
	var mech sasl.Mechanism
	var err error
	switch strings.ToLower(mechanism) {
	case "":
	case "plain":
		mech = plain.Mechanism{Username: username, Password: password}
	case "scram-sha-256":
		mech, err = scram.Mechanism(scram.SHA256, username, password)
	case "scram-sha-512":
		mech, err = scram.Mechanism(scram.SHA512, username, password)
	default:
		return nil, nil, fmt.Errorf("KAFKA_SASL_MECHANISM %q: want plain, scram-sha-256 or scram-sha-512", mechanism)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("kafka sasl: %w", err)
	}

	var tlsConfig *tls.Config
	if useTLS || caPEM != "" {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		if caPEM != "" {
			pool := x509.NewCertPool()
			// Env UIs often store the PEM's newlines as a literal \n.
			if !pool.AppendCertsFromPEM([]byte(strings.ReplaceAll(caPEM, `\n`, "\n"))) {
				return nil, nil, fmt.Errorf("KAFKA_CA_CERT holds no valid PEM certificate")
			}
			tlsConfig.RootCAs = pool
		}
	}

	dialer := &kafkago.Dialer{Timeout: 10 * time.Second, DualStack: true, SASLMechanism: mech, TLS: tlsConfig}
	return dialer, &kafkago.Transport{SASL: mech, TLS: tlsConfig}, nil
}

func getKafkaBrokers() []string {
	for _, key := range []string{"KAFKA_BROKERS", "KAFKA_URL", "KAFKA_PRIVATE_URL", "KAFKA_PUBLIC_URL", "KAFKA_BROKER_URL"} {
		brokers := parseKafkaBrokerList(os.Getenv(key))
		if len(brokers) > 0 {
			return brokers
		}
	}
	return []string{}
}

func parseKafkaBrokerList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	var brokers []string
	for _, rawBroker := range strings.Split(value, ",") {
		broker := normalizeKafkaBroker(rawBroker)
		if broker != "" {
			brokers = append(brokers, broker)
		}
	}
	return brokers
}

func normalizeKafkaBroker(value string) string {
	broker := strings.TrimSpace(value)
	if broker == "" {
		return ""
	}

	if strings.Contains(broker, "://") {
		if parsed, err := url.Parse(broker); err == nil && parsed.Host != "" {
			broker = parsed.Host
		}
	}

	return strings.TrimPrefix(broker, "//")
}

func getEnvAsStringSlice(key string, defaultValue []string) []string {
	valueStr := os.Getenv(key)
	if valueStr == "" {
		return defaultValue
	}
	var result []string
	for _, v := range strings.Split(valueStr, ",") {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

func getEnvAsInt(key string, defaultValue int) int {
	valueStr := os.Getenv(key)
	if valueStr == "" {
		return defaultValue
	}
	value, err := strconv.Atoi(valueStr)
	if err != nil {
		return defaultValue
	}
	return value
}

func getEnvAsInt64(key string, defaultValue int64) int64 {
	valueStr := os.Getenv(key)
	if valueStr == "" {
		return defaultValue
	}
	value, err := strconv.ParseInt(valueStr, 10, 64)
	if err != nil {
		return defaultValue
	}
	return value
}

func getEnvAsBool(key string, defaultValue bool) bool {
	valueStr := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if valueStr == "" {
		return defaultValue
	}
	switch valueStr {
	case "1", "true", "yes", "y", "on":
		return true
	case "0", "false", "no", "n", "off":
		return false
	default:
		return defaultValue
	}
}
