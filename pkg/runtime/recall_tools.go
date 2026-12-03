package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/chathistory"
	"github.com/docker/docker-agent/pkg/tools/builtin/recallmemory"
)

const (
	ToolNameSearchChatHistory = chathistory.ToolNameSearchChatHistory
	ToolNameRecallMemory      = recallmemory.ToolNameRecallMemory

	recallToolMaxLimit      = chathistory.MaxLimit
	recallToolMaxQueryLen   = 512
	recallToolMaxHitChars   = 1000
	recallToolSearchTimeout = 10 * time.Second
)

type chatHistorySearchResult struct {
	ThreadID  string  `json:"thread_id"`
	MessageID string  `json:"message_id"`
	Role      string  `json:"role"`
	Retrieval string  `json:"retrieval"`
	Content   string  `json:"content"`
	Score     float64 `json:"score"`
}

type recallMemorySearchResult struct {
	Key       string      `json:"key"`
	Text      string      `json:"text"`
	Category  string      `json:"category,omitempty"`
	Retrieval string      `json:"retrieval"`
	Tier      memory.Tier `json:"tier"`
	Score     float64     `json:"score"`
}

type recallSourceValidator interface {
	ValidateRecallSource(ctx context.Context, ref session.RecallSourceRef) (bool, error)
}

func decodeStrictToolArgs(raw string, dst any) error {
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing data in arguments")
	}
	return nil
}

func recallRetrievalMode(hit memory.SearchHit) string {
	_, text := hit.Ranks["bm25"]
	vectors := false
	for key := range hit.Ranks {
		if strings.HasPrefix(key, "vec:") {
			vectors = true
			break
		}
	}
	switch {
	case text && vectors:
		return "hybrid"
	case vectors:
		return "vector"
	default:
		return "full_text"
	}
}

func (r *LocalRuntime) recallQueryVectors(ctx context.Context, sess *session.Session, a *agent.Agent, query string) map[string][]float64 {
	model := a.Recall().EmbeddingModel
	if model == nil {
		return nil
	}
	space := recallEmbeddingModelSpace(model)
	if space == "" {
		return nil
	}
	// Leave time for lexical retrieval if the provider stalls.
	embedCtx, cancel := context.WithTimeout(ctx, recallToolSearchTimeout/2)
	defer cancel()
	vec, err := r.embedRecallText(embedCtx, sess, a, model, query)
	if err != nil || len(vec) == 0 {
		return nil
	}
	return map[string][]float64{space: vec}
}

func (r *LocalRuntime) handleSearchChatHistory(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
	if sess == nil {
		return tools.ResultError("chat history search requires an active session"), nil
	}
	a := r.resolveSessionAgentContext(ctx, sess)
	if a == nil || a.Recall() == nil || a.Recall().Store == nil || !a.Recall().ChatHistoryTool {
		return tools.ResultError("search_chat_history is not enabled for this agent"), nil
	}
	recall := a.Recall()
	scope := strings.TrimSpace(recallScope(sess, a))
	if scope == "" {
		return tools.ResultError("chat history search scope is unavailable"), nil
	}

	validator, hasValidator := r.sessionStore.(recallSourceValidator)
	if !hasValidator {
		return tools.ResultError("chat history search source validation is unavailable"), nil
	}

	var args chathistory.SearchChatHistoryArgs
	if err := decodeStrictToolArgs(tc.Function.Arguments, &args); err != nil {
		return tools.ResultError("invalid arguments for search_chat_history"), nil
	}
	query := strings.TrimSpace(filterRecallText(args.Query))
	if query == "" {
		return tools.ResultError("query is required"), nil
	}
	if len(query) > recallToolMaxQueryLen {
		query = truncateRecallString(query, recallToolMaxQueryLen)
	}

	var crossThread bool
	switch strings.TrimSpace(args.Scope) {
	case "", "current":
		crossThread = false
	case "cross_thread":
		if !recall.CrossThread || !recallCrossScope(sess, a) {
			return tools.ResultError("cross-thread chat history search is not permitted for this session"), nil
		}
		crossThread = true
	default:
		return tools.ResultError(`invalid scope (must be "current" or "cross_thread")`), nil
	}

	limit := chathistory.ClampLimit(args.Limit)
	searchCtx, cancel := context.WithTimeout(ctx, recallToolSearchTimeout)
	defer cancel()

	vecQueries := r.recallQueryVectors(searchCtx, sess, a, query)

	threadFilter := sess.ID
	if crossThread {
		threadFilter = ""
	}

	hits, err := recall.Store.Search(searchCtx, memory.SearchQuery{
		Scope:         scope,
		Text:          query,
		Kind:          memory.KindChat,
		ThreadID:      threadFilter,
		VectorQueries: vecQueries,
		Limit:         min(limit*2, recallToolMaxLimit*2),
	})
	if err != nil {
		return tools.ResultError("chat history search failed: " + sanitizeRecallError(err)), nil
	}

	certifiedThreads := map[string]bool{sess.ID: true}
	results := make([]chatHistorySearchResult, 0, min(len(hits), limit))
	for _, hit := range hits {
		if len(results) >= limit {
			break
		}
		if hit.Kind != memory.KindChat || hit.ThreadID == "" || hit.MessageID == "" {
			continue
		}
		// Enforce thread default and authority isolation.
		if !crossThread && hit.ThreadID != sess.ID {
			continue
		}
		if hit.Metadata["scope"] != scope || hit.Metadata["source_hash"] == "" {
			continue
		}

		if hit.ThreadID != sess.ID {
			ok, checked := certifiedThreads[hit.ThreadID]
			if !checked {
				ok = r.certifyRecallHitThreadScope(searchCtx, sess, hit.ThreadID, a, scope)
				certifiedThreads[hit.ThreadID] = ok
			}
			if !ok {
				continue
			}
		}
		msgID, parseErr := strconv.ParseInt(hit.MessageID, 10, 64)
		if parseErr != nil || msgID <= 0 {
			continue
		}
		valid, valErr := validator.ValidateRecallSource(searchCtx, session.RecallSourceRef{
			SessionID:   hit.ThreadID,
			MessageID:   msgID,
			ContentHash: hit.Metadata["source_hash"],
			Revision:    hit.Revision,
		})
		if valErr != nil || !valid {
			continue
		}
		content := filterRecallText(hit.Content)
		if content == "" {
			continue
		}
		results = append(results, chatHistorySearchResult{
			ThreadID:  hit.ThreadID,
			MessageID: hit.MessageID,
			Role:      hit.Metadata["role"], Retrieval: recallRetrievalMode(hit),
			Content: truncateRecallString(content, recallToolMaxHitChars),
			Score:   hit.Score,
		})
	}

	return tools.ResultJSON(results), nil
}

func (r *LocalRuntime) certifyRecallHitThreadScope(ctx context.Context, current *session.Session, threadID string, a *agent.Agent, expectedScope string) bool {
	if r.sessionStore == nil || threadID == "" || expectedScope == "" || a == nil {
		return false
	}
	meta, err := session.ReadSessionMetadata(ctx, r.sessionStore, threadID)
	if err != nil || meta == nil || meta.ID != threadID {
		return false
	}
	source, _ := current.Attribute("docker-agent.actor.source")
	targetSource, _ := meta.Attribute("docker-agent.actor.source")
	return source == targetSource && recallCrossScope(meta, a) && recallScope(meta, a) == expectedScope
}

func (r *LocalRuntime) handleRecallMemory(ctx context.Context, sess *session.Session, tc tools.ToolCall, _ EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
	if sess == nil {
		return tools.ResultError("memory recall requires an active session"), nil
	}
	a := r.resolveSessionAgentContext(ctx, sess)
	if a == nil || a.Recall() == nil || a.Recall().Store == nil || !a.Recall().MemoryRecallTool {
		return tools.ResultError("recall_memory is not enabled for this agent"), nil
	}
	recall := a.Recall()
	scope := strings.TrimSpace(recallFactScope(sess, a))
	if scope == "" {
		return tools.ResultError("memory recall scope is unavailable"), nil
	}

	var args recallmemory.Args
	if err := decodeStrictToolArgs(tc.Function.Arguments, &args); err != nil {
		return tools.ResultError("invalid arguments for recall_memory"), nil
	}
	query := strings.TrimSpace(filterRecallText(args.Query))
	if query == "" {
		return tools.ResultError("query is required"), nil
	}
	if len(query) > recallToolMaxQueryLen {
		query = truncateRecallString(query, recallToolMaxQueryLen)
	}

	tier := memory.Tier(strings.TrimSpace(args.Tier))
	switch tier {
	case "":
		tier = memory.TierLongTerm
	case recallmemory.TierAll:
		tier = ""
	case memory.TierContext, memory.TierLongTerm:
	default:
		return tools.ResultError("invalid tier: use long_term, context, or all"), nil
	}

	limit := recallmemory.ClampLimit(args.Limit)
	searchCtx, cancel := context.WithTimeout(ctx, recallToolSearchTimeout)
	defer cancel()

	vecQueries := r.recallQueryVectors(searchCtx, sess, a, query)

	hits, err := recall.Store.Search(searchCtx, memory.SearchQuery{
		Scope:         scope,
		Text:          query,
		Kind:          memory.KindFact,
		Category:      strings.TrimSpace(args.Category),
		Tier:          tier,
		VectorQueries: vecQueries,
		Limit:         min(limit*2, recallToolMaxLimit*2),
	})
	if err != nil {
		return tools.ResultError("memory recall failed: " + sanitizeRecallError(err)), nil
	}

	results := make([]recallMemorySearchResult, 0, min(len(hits), limit))
	for _, hit := range hits {
		if len(results) >= limit {
			break
		}
		if hit.Kind != memory.KindFact || strings.TrimSpace(hit.Key) == "" {
			continue
		}
		// Revalidate fact against the store in the trusted scope.
		fact, factErr := recall.Store.GetFact(searchCtx, scope, hit.Key)
		if factErr != nil || fact.Revision != hit.Revision || (tier != "" && fact.Tier != tier) {
			continue
		}
		text := filterRecallText(fact.Text)
		if text == "" {
			continue
		}
		results = append(results, recallMemorySearchResult{
			Key:      fact.Key,
			Text:     truncateRecallString(text, recallToolMaxHitChars),
			Category: fact.Category,
			Tier:     fact.Tier, Retrieval: recallRetrievalMode(hit),
			Score: hit.Score,
		})
	}

	return tools.ResultJSON(results), nil
}
