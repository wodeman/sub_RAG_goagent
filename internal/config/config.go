package config

import (
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

const (
	RAGProviderDashScope   = "dashscope"
	RAGProviderSiliconFlow = "siliconflow"
)

type AgentConfig struct {
	RuntimeMode   string `yaml:"runtime_mode"`
	ChatEndpoint  string `yaml:"chat_endpoint"`
	ChatModel     string `yaml:"chat_model"`
	ChatAPIKey    string `yaml:"chat_api_key"`
	MaxWorkers    int    `yaml:"max_workers"`
	ContextWindow int    `yaml:"context_window"`
	OutputReserve int    `yaml:"output_reserve"`
}

type ProviderConfig struct {
	Protocol string `yaml:"protocol"`
}

type Config struct {
	Provider                ProviderConfig `yaml:"provider"`
	Agent                   AgentConfig    `yaml:"agent"`
	Listen                  string         `yaml:"listen"`
	MySQLDSN                string         `yaml:"mysql_dsn"`
	RedisAddr               string         `yaml:"redis_addr"`
	RedisPassword           string         `yaml:"redis_password"`
	MinIOEndpoint           string         `yaml:"minio_endpoint"`
	MinIOAccessKey          string         `yaml:"minio_access_key"`
	MinIOSecretKey          string         `yaml:"minio_secret_key"`
	MinIOBucket             string         `yaml:"minio_bucket"`
	MinIOTLS                bool           `yaml:"minio_tls"`
	RabbitMQURL             string         `yaml:"rabbitmq_url"`
	JWTSecret               string         `yaml:"jwt_secret"`
	AccessTTL               time.Duration  `yaml:"access_ttl"`
	RefreshTTL              time.Duration  `yaml:"refresh_ttl"`
	CookieSecure            bool           `yaml:"cookie_secure"`
	MaxUploadBytes          int64          `yaml:"max_upload_bytes"`
	QdrantURL               string         `yaml:"qdrant_url"`
	QdrantAPIKey            string         `yaml:"qdrant_api_key"`
	DashScopeURL            string         `yaml:"dashscope_url"`
	DashScopeAPIKey         string         `yaml:"dashscope_api_key"`
	RAGProvider             string         `yaml:"rag_provider"`
	SiliconFlowAPIKey       string         `yaml:"siliconflow_api_key"`
	HybridEnabled           bool           `yaml:"hybrid_enabled"`
	BM25MaxWorkspaces       int64          `yaml:"bm25_max_workspaces"`
	BM25MaxChunks           int64          `yaml:"bm25_max_chunks"`
	BM25MaxSourceChars      int64          `yaml:"bm25_max_source_chars"`
	BM25RefreshMS           int64          `yaml:"bm25_refresh_ms"`
	RerankEnabled           bool           `yaml:"rerank_enabled"`
	RerankTimeoutMS         int64          `yaml:"rerank_timeout_ms"`
	RerankWeight            float64        `yaml:"rerank_weight"`
	RerankInstruct          string         `yaml:"rerank_instruct"`
	RerankAPIKey            string         `yaml:"rerank_api_key"`
	RerankEndpoint          string         `yaml:"rerank_endpoint"`
	RerankModel             string         `yaml:"rerank_model"`
	EvaluationToken         string         `yaml:"rag_evaluation_token"`
	HexgentRuntimeURL       string         `yaml:"hexgent_runtime_url"`
	HexgentIntegrationToken string         `yaml:"hexgent_integration_token"`
	HexgentLifecycleToken   string         `yaml:"hexgent_lifecycle_token"`
	HexgentCapabilityToken  string         `yaml:"hexgent_capability_token"`
}

func Load(path string) (Config, error) {
	cfg := Config{HybridEnabled: true, RerankWeight: 1, BM25RefreshMS: 60_000, HexgentRuntimeURL: "http://127.0.0.1:8000"}
	file, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer file.Close()
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}

	value := reflect.ValueOf(&cfg).Elem()
	for i := range value.NumField() {
		key := "HEX_WORKSPACE_" + strings.ToUpper(value.Type().Field(i).Tag.Get("yaml"))
		raw, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		field := value.Field(i)
		switch field.Interface().(type) {
		case time.Duration:
			var duration time.Duration
			duration, err = time.ParseDuration(raw)
			field.SetInt(int64(duration))
		case int64:
			var number int64
			number, err = strconv.ParseInt(raw, 10, 64)
			field.SetInt(number)
		case float64:
			var number float64
			number, err = strconv.ParseFloat(raw, 64)
			field.SetFloat(number)
		case bool:
			var enabled bool
			enabled, err = strconv.ParseBool(raw)
			field.SetBool(enabled)
		case string:
			field.SetString(raw)
		}
		if err != nil {
			return cfg, fmt.Errorf("invalid %s", key)
		}
	}
	for _, binding := range []struct {
		target *string
		env    string
	}{
		{&cfg.Provider.Protocol, "HEX_WORKSPACE_PROVIDER_PROTOCOL"},
		{&cfg.Agent.RuntimeMode, "HEX_WORKSPACE_AGENT_RUNTIME_MODE"},
		{&cfg.Agent.ChatEndpoint, "HEX_WORKSPACE_AGENT_CHAT_ENDPOINT"},
		{&cfg.Agent.ChatModel, "HEX_WORKSPACE_AGENT_CHAT_MODEL"},
		{&cfg.Agent.ChatAPIKey, "HEX_WORKSPACE_AGENT_CHAT_API_KEY"},
	} {
		if raw, ok := os.LookupEnv(binding.env); ok {
			*binding.target = raw
		}
	}
	for _, binding := range []struct {
		target *int
		env    string
	}{
		{&cfg.Agent.MaxWorkers, "HEX_WORKSPACE_AGENT_MAX_WORKERS"},
		{&cfg.Agent.ContextWindow, "HEX_WORKSPACE_AGENT_CONTEXT_WINDOW"},
		{&cfg.Agent.OutputReserve, "HEX_WORKSPACE_AGENT_OUTPUT_RESERVE"},
	} {
		if raw, ok := os.LookupEnv(binding.env); ok {
			*binding.target, err = strconv.Atoi(raw)
			if err != nil || *binding.target < 0 {
				return cfg, fmt.Errorf("invalid %s", binding.env)
			}
		}
	}
	if cfg.Agent.MaxWorkers < 0 {
		return cfg, fmt.Errorf("invalid agent.max_workers")
	}
	if cfg.Agent.ContextWindow == 0 {
		cfg.Agent.ContextWindow = 32768
	}
	if cfg.Agent.OutputReserve == 0 {
		cfg.Agent.OutputReserve = 4096
	}
	if cfg.Agent.ContextWindow <= cfg.Agent.OutputReserve || cfg.Agent.OutputReserve < 1 {
		return cfg, fmt.Errorf("invalid agent.context_window or agent.output_reserve")
	}
	cfg.Provider.Protocol = strings.ToLower(strings.TrimSpace(cfg.Provider.Protocol))
	switch cfg.Provider.Protocol {
	case "":
		cfg.Provider.Protocol = "chat_completions"
	case "chat_completions", "responses":
	default:
		return cfg, fmt.Errorf("invalid provider.protocol")
	}
	cfg.Agent.RuntimeMode = strings.ToLower(strings.TrimSpace(cfg.Agent.RuntimeMode))
	switch cfg.Agent.RuntimeMode {
	case "":
		cfg.Agent.RuntimeMode = "inprocess"
	case "remote", "inprocess":
	default:
		return cfg, fmt.Errorf("invalid agent.runtime_mode")
	}
	if cfg.Listen == "" || cfg.MySQLDSN == "" || cfg.RedisAddr == "" || cfg.MinIOEndpoint == "" ||
		cfg.MinIOBucket == "" || cfg.MinIOAccessKey == "" || cfg.MinIOSecretKey == "" || cfg.RabbitMQURL == "" ||
		cfg.JWTSecret == "" || cfg.AccessTTL < time.Second || cfg.RefreshTTL < time.Second ||
		cfg.MaxUploadBytes <= 0 || cfg.MaxUploadBytes > 1<<40 {
		return cfg, fmt.Errorf("missing or invalid server configuration")
	}
	if cfg.DashScopeAPIKey == "" {
		cfg.DashScopeAPIKey = os.Getenv("DASHSCOPE_API_KEY")
	}
	cfg.RAGProvider = strings.ToLower(strings.TrimSpace(cfg.RAGProvider))
	switch cfg.RAGProvider {
	case "", RAGProviderDashScope:
		cfg.RAGProvider = RAGProviderDashScope
	case RAGProviderSiliconFlow:
		cfg.SiliconFlowAPIKey = strings.TrimSpace(cfg.SiliconFlowAPIKey)
		if cfg.SiliconFlowAPIKey == "" {
			cfg.SiliconFlowAPIKey = strings.TrimSpace(os.Getenv("SILICONFLOW_API_KEY"))
		}
		if cfg.SiliconFlowAPIKey == "" {
			return cfg, fmt.Errorf("missing SiliconFlow API key")
		}
	default:
		return cfg, fmt.Errorf("invalid RAG provider")
	}
	for _, binding := range []struct {
		target *string
		name   string
	}{
		{&cfg.RerankAPIKey, "DASHSCOPE_RERANK_API_KEY"},
		{&cfg.RerankEndpoint, "DASHSCOPE_RERANK_ENDPOINT"},
		{&cfg.RerankModel, "DASHSCOPE_RERANK_MODEL"},
		{&cfg.HexgentRuntimeURL, "HEXGENT_RUNTIME_URL"},
		{&cfg.HexgentIntegrationToken, "HEXGENT_WORKSPACE_INTEGRATION_TOKEN"},
		{&cfg.HexgentLifecycleToken, "HEXGENT_WORKSPACE_LIFECYCLE_TOKEN"},
		{&cfg.HexgentCapabilityToken, "HEXGENT_WORKSPACE_CAPABILITY_TOKEN"},
	} {
		if raw, ok := os.LookupEnv(binding.name); ok {
			*binding.target = raw
		}
	}
	if _, set := os.LookupEnv("HEX_WORKSPACE_RAG_EVALUATION_TOKEN"); !set && cfg.EvaluationToken == "" {
		cfg.EvaluationToken = os.Getenv("HEXWORKSPACE_RAG_EVALUATION_TOKEN")
	}
	return cfg, nil
}
