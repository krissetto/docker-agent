package teamloader

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/tools/toolsetpath"
)

// RecallStoreFactory opens a memory.Store for a resolved database path.
// Base teamloader does not import SQLite; callers (such as teamloader/defaults)
// inject the concrete constructor via WithRecallStoreFactory.
type RecallStoreFactory func(path string) (memory.Store, error)

// WithRecallStoreFactory injects the factory used to open persistent recall
// stores for agents that configure recall or recall toolsets.
func WithRecallStoreFactory(factory RecallStoreFactory) Opt {
	return func(opts *loadOptions) error {
		opts.recallStoreFactory = factory
		return nil
	}
}

func buildRecallForAgent(
	ctx context.Context,
	cfg *latest.Config,
	a *latest.AgentConfig,
	agentSource config.Source,
	parentDir string,
	configName string,
	runConfig *config.RuntimeConfig,
	_ environment.Provider,
	loadOpts *loadOptions,
) (*agent.Recall, error) {
	var chatHistoryTool, crossThread, memoryRecallTool bool
	for _, ts := range a.Toolsets {
		switch ts.Type {
		case "chat_history":
			chatHistoryTool = true
			if ts.CrossThread {
				crossThread = true
			}
		case "memory_recall":
			memoryRecallTool = true
		}
	}

	if a.Recall == nil && !chatHistoryTool && !memoryRecallTool {
		return nil, nil
	}

	if loadOpts.recallStoreFactory == nil {
		return nil, errors.New("recall store factory is required (use teamloader/defaults or WithRecallStoreFactory)")
	}

	indexChatHistory := chatHistoryTool
	if a.Recall != nil && a.Recall.IndexChatHistory != nil {
		indexChatHistory = *a.Recall.IndexChatHistory
	}

	namespace := deriveRecallNamespace(agentSource, parentDir, loadOpts.toolsetPoolScope)

	var dbPath string
	if a.Recall != nil && strings.TrimSpace(a.Recall.Path) != "" {
		var err error
		dbPath, err = toolsetpath.Resolve(a.Recall.Path, parentDir, runConfig)
		if err != nil {
			return nil, fmt.Errorf("invalid recall database path: %w", err)
		}
	} else {
		segment := sanitizeRecallSegment(cmp.Or(namespace, configName, "default"))
		dbPath = filepath.Join(paths.GetDataDir(), "recall", segment, "recall.db")
	}

	store, err := loadOpts.recallStoreFactory(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open recall store: %w", err)
	}
	if store == nil {
		return nil, errors.New("recall store factory returned nil")
	}
	if closer, ok := store.(io.Closer); ok && loadOpts.ownedResources != nil {
		*loadOpts.ownedResources = append(*loadOpts.ownedResources, closer)
	}

	var extractionRef, embeddingRef string
	if a.Recall != nil {
		extractionRef = strings.TrimSpace(a.Recall.ExtractionModel)
		embeddingRef = strings.TrimSpace(a.Recall.EmbeddingModel)
	}

	extractionModel, err := resolveRecallModel(ctx, cfg, extractionRef, "extraction_model", runConfig, loadOpts.providerRegistry, loadOpts.modelOpts)
	if err != nil {
		return nil, err
	}
	embeddingModel, err := resolveRecallModel(ctx, cfg, embeddingRef, "embedding_model", runConfig, loadOpts.providerRegistry, loadOpts.modelOpts)
	if err != nil {
		return nil, err
	}

	policyID := computeRecallPolicyID(
		cfg, a, dbPath, namespace, extractionRef, embeddingRef,
		indexChatHistory, chatHistoryTool, crossThread, memoryRecallTool,
		runConfig,
	)

	return &agent.Recall{
		Store:            store,
		Namespace:        namespace,
		PolicyID:         policyID,
		ExtractionModel:  extractionModel,
		EmbeddingModel:   embeddingModel,
		IndexChatHistory: indexChatHistory,
		ChatHistoryTool:  chatHistoryTool,
		CrossThread:      crossThread,
		MemoryRecallTool: memoryRecallTool,
	}, nil
}

// deriveRecallNamespace computes a shared trusted namespace from canonical
// source identity and optional deployment scope (not per-agent, so cross_thread
// chat_history can see opted-in threads of sibling agents in the same source).
// Returns "" when the source identity is unqualified ("default" or empty with
// no parentDir or scope) so cross-thread search fails closed.
func deriveRecallNamespace(src config.Source, parentDir, scope string) string {
	var srcName string
	if src != nil {
		srcName = strings.TrimSpace(src.Name())
	}
	parentDir = strings.TrimSpace(parentDir)
	if parentDir != "" {
		parentDir = filepath.Clean(parentDir)
	}
	scope = strings.TrimSpace(scope)

	if (srcName == "" || srcName == "default") && parentDir == "" && scope == "" {
		return ""
	}
	return "ns:" + recallHashParts(srcName, parentDir, scope)[:32]
}

func resolveRecallModel(
	ctx context.Context,
	cfg *latest.Config,
	ref string,
	fieldName string,
	runConfig *config.RuntimeConfig,
	providerRegistry *provider.Registry,
	modelOpts []options.Opt,
) (provider.Provider, error) {
	if ref == "" {
		return nil, nil
	}

	modelsStore, modelsStoreErr := runConfig.ModelsDevStore()

	modelCfg, exists := cfg.Models[ref]
	if !exists {
		parsed, err := latest.ParseModelRef(ref)
		if err != nil {
			return nil, fmt.Errorf("recall.%s '%s' not found in configuration and is not a valid provider/model format", fieldName, ref)
		}
		modelCfg = parsed
	}
	modelCfg.Name = ref

	if fieldName == "extraction_model" && modelCfg.IsImageOnly() {
		return nil, fmt.Errorf("recall.extraction_model '%s' is an image-only model and cannot be used for text extraction", ref)
	}

	maxTokens := &defaultMaxTokens
	if modelCfg.MaxTokens != nil {
		maxTokens = modelCfg.MaxTokens
	} else if modelsStoreErr == nil {
		m, err := modelsStore.GetModel(ctx, modelsdev.NewID(modelCfg.Provider, modelCfg.Model))
		if err == nil {
			maxTokens = &m.Limit.Output
		}
	}

	opts := []options.Opt{
		options.WithGateway(runConfig.ModelsGateway),
		options.WithEncryptedConfig(runConfig.EncryptedConfig),
		options.WithProviders(cfg.Providers),
	}
	if maxTokens != nil {
		opts = append(opts, options.WithMaxTokens(*maxTokens))
	}
	if modelsStoreErr == nil {
		opts = append(opts, options.WithModelsDevStore(modelsStore))
	}
	opts = append(opts, modelOpts...)

	model, err := providerRegistry.NewWithModels(ctx, &modelCfg, cfg.Models, runConfig.EnvProvider(), opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create recall.%s '%s': %w", fieldName, ref, err)
	}
	if fieldName == "embedding_model" {
		if _, ok := model.(provider.EmbeddingProvider); !ok {
			return nil, fmt.Errorf("recall.embedding_model '%s' provider does not support embeddings", ref)
		}
	}
	return model, nil
}

// computeRecallPolicyID computes a non-reversible SHA-256 fingerprint covering
// the canonical DB path, namespace, producing agent name, model refs, sanitized
// provider/gateway settings (including token key names, never raw secret values),
// and policy flags.
func computeRecallPolicyID(
	cfg *latest.Config,
	a *latest.AgentConfig,
	dbPath, namespace, extractionRef, embeddingRef string,
	indexChatHistory, chatHistoryTool, crossThread, memoryRecallTool bool,
	runConfig *config.RuntimeConfig,
) string {
	parts := []string{
		"v1",
		filepath.Clean(dbPath),
		namespace,
		a.Name,
		extractionRef,
		embeddingRef,
		strconv.FormatBool(indexChatHistory),
		strconv.FormatBool(chatHistoryTool),
		strconv.FormatBool(crossThread),
		strconv.FormatBool(memoryRecallTool),
	}

	if runConfig != nil {
		parts = append(parts, runConfig.ModelsGateway, strconv.FormatBool(runConfig.EncryptedConfig != ""))
	}

	if cfg != nil {
		for _, ref := range []string{extractionRef, embeddingRef} {
			if ref == "" {
				continue
			}
			m, ok := cfg.Models[ref]
			if !ok {
				if parsed, err := latest.ParseModelRef(ref); err == nil {
					m = parsed
				}
			}
			parts = append(parts, m.Provider, m.Model, m.BaseURL, m.TokenKey, strconv.FormatBool(m.BypassModelsGateway))
			if pCfg, ok := cfg.Providers[m.Provider]; ok {
				parts = append(parts, pCfg.APIType, pCfg.BaseURL, pCfg.TokenKey)
			}
		}
	}

	return "pol:" + recallHashParts(parts...)
}

func recallHashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sanitizeRecallSegment(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', ':', '"', '|', '?', '*', '\\', '/':
			return '_'
		}
		if r < 0x20 {
			return '_'
		}
		return r
	}, s)
}
