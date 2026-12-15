package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadEnvironmentOverride(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	content, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, content, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEX_WORKSPACE_LISTEN", "localhost:8080")
	t.Setenv("HEX_WORKSPACE_ACCESS_TTL", "30m")
	t.Setenv("HEX_WORKSPACE_COOKIE_SECURE", "true")
	t.Setenv("HEX_WORKSPACE_MAX_UPLOAD_BYTES", "4096")
	t.Setenv("HEX_WORKSPACE_BM25_MAX_SOURCE_CHARS", "6000000")
	t.Setenv("HEX_WORKSPACE_RERANK_ENABLED", "true")
	t.Setenv("HEX_WORKSPACE_RERANK_WEIGHT", "0.65")
	t.Setenv("DASHSCOPE_RERANK_API_KEY", "rerank-test")
	t.Setenv("HEX_WORKSPACE_RAG_EVALUATION_TOKEN", "eval-test")
	t.Setenv("HEX_WORKSPACE_AGENT_RUNTIME_MODE", "remote")
	t.Setenv("HEX_WORKSPACE_AGENT_CHAT_ENDPOINT", "http://chat.test/v1/chat/completions")
	t.Setenv("HEX_WORKSPACE_AGENT_CHAT_MODEL", "test-model")
	t.Setenv("HEXGENT_RUNTIME_URL", "http://runtime:8000")
	t.Setenv("HEXGENT_WORKSPACE_INTEGRATION_TOKEN", "integration-test")
	t.Setenv("HEXGENT_WORKSPACE_LIFECYCLE_TOKEN", "lifecycle-test")
	t.Setenv("HEXGENT_WORKSPACE_CAPABILITY_TOKEN", "capability-test")
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "localhost:8080" || cfg.AccessTTL != 30*time.Minute ||
		!cfg.CookieSecure || cfg.MaxUploadBytes != 4096 {
		t.Fatal("configuration did not apply the server overrides")
	}
	if !cfg.HybridEnabled || cfg.BM25MaxSourceChars != 6_000_000 || !cfg.RerankEnabled ||
		cfg.RerankWeight != .65 || cfg.RerankAPIKey != "rerank-test" || cfg.EvaluationToken != "eval-test" {
		t.Fatal("retrieval configuration did not apply the overrides")
	}
	if cfg.HexgentRuntimeURL != "http://runtime:8000" || cfg.HexgentIntegrationToken != "integration-test" ||
		cfg.HexgentLifecycleToken != "lifecycle-test" || cfg.HexgentCapabilityToken != "capability-test" {
		t.Fatal("Hexgent configuration did not apply the overrides")
	}
	if cfg.Agent.RuntimeMode != "remote" || cfg.Agent.ChatEndpoint != "http://chat.test/v1/chat/completions" ||
		cfg.Agent.ChatModel != "test-model" {
		t.Fatal("agent configuration did not apply the overrides")
	}
	t.Setenv("HEX_WORKSPACE_AGENT_RUNTIME_MODE", "")
	if cfg, err := Load(configPath); err != nil || cfg.Agent.RuntimeMode != "inprocess" {
		t.Fatal("agent configuration did not default to inprocess")
	}
	t.Setenv("HEX_WORKSPACE_ACCESS_TTL", "invalid")
	if _, err := Load(configPath); err == nil {
		t.Fatal("invalid override accepted")
	}
}

func TestLoadSiliconFlow(t *testing.T) {
	t.Setenv("HEX_WORKSPACE_RAG_PROVIDER", " SiliconFlow ")
	t.Setenv("HEX_WORKSPACE_SILICONFLOW_API_KEY", "")
	t.Setenv("SILICONFLOW_API_KEY", " siliconflow-test\r\n")
	cfg, err := Load("../../config.example.yaml")
	if err != nil || cfg.RAGProvider != RAGProviderSiliconFlow || cfg.SiliconFlowAPIKey != "siliconflow-test" {
		t.Fatal("SiliconFlow provider or trimmed API key was not loaded")
	}
	t.Setenv("SILICONFLOW_API_KEY", " ")
	if _, err := Load("../../config.example.yaml"); err == nil {
		t.Fatal("SiliconFlow config accepted a missing API key")
	}
}

func TestLoadProviderProtocolAndBudget(t *testing.T) {
	t.Setenv("HEX_WORKSPACE_PROVIDER_PROTOCOL", " Responses ")
	t.Setenv("HEX_WORKSPACE_AGENT_CONTEXT_WINDOW", "12000")
	t.Setenv("HEX_WORKSPACE_AGENT_OUTPUT_RESERVE", "900")
	cfg, err := Load("../../config.example.yaml")
	if err != nil || cfg.Provider.Protocol != "responses" || cfg.Agent.ContextWindow != 12000 || cfg.Agent.OutputReserve != 900 {
		t.Fatalf("protocol or budget override failed: %v", err)
	}
	t.Setenv("HEX_WORKSPACE_PROVIDER_PROTOCOL", "legacy")
	if _, err := Load("../../config.example.yaml"); err == nil {
		t.Fatal("unknown protocol accepted")
	}
	t.Setenv("HEX_WORKSPACE_PROVIDER_PROTOCOL", "")
	t.Setenv("HEX_WORKSPACE_AGENT_OUTPUT_RESERVE", "12000")
	if _, err := Load("../../config.example.yaml"); err == nil {
		t.Fatal("oversized output reserve accepted")
	}
}
