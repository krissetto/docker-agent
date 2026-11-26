package teamdef

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
)

// Only authored, editable data belongs in session.db. Fingerprint the rest so a
// restore never silently substitutes today's protected settings for older ones.
type SavedFields struct {
	Full      json.RawMessage           `json:"full,omitempty"`
	Version   int                       `json:"version"`
	Protected string                    `json:"protected"`
	Agents    map[string]map[string]any `json:"agents"`
	Budget    map[string]any            `json:"budget,omitempty"`
}

// Never copy connection settings, tool parameters, comments, or resolved secrets.
func safeDocument(doc map[string]any) bool {
	for key := range doc {
		if !slices.Contains([]string{"version", "id", "agents", "budget"}, key) {
			return false
		}
	}
	agents, ok := doc["agents"].(map[string]any)
	if !ok {
		return false
	}
	for _, entry := range agents {
		a, ok := entry.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range a {
			switch k {
			case "id", "description", "welcome_message", "instruction", "readonly", "max_iterations", "handoffs", "sub_agents", "force_handoff", "model":
				if !safeValues(v) {
					return false
				}
			case "toolsets":
				sets, ok := v.([]any)
				if !ok {
					return false
				}
				for _, item := range sets {
					ts, ok := item.(map[string]any)
					if !ok {
						return false
					}
					for k, v := range ts {
						if k != "type" && !(k == "models" && ts["type"] == "model_picker") {
							return false
						}
						if !safeValues(v) {
							return false
						}
					}
				}
			case "fallback":
				m, ok := v.(map[string]any)
				if !ok || len(m) != 1 || !safeValues(m["models"]) {
					return false
				}
			default:
				return false
			}
		}
	}
	if b, ok := doc["budget"]; ok {
		budget, ok := b.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range budget {
			if !slices.Contains([]string{"max_time", "max_tokens", "max_cost"}, k) || !safeValues(v) {
				return false
			}
		}
	}
	return true
}

func safeValues(v any) bool {
	switch v := v.(type) {
	case string:
		return !strings.Contains(v, "://")
	case bool, float64, int, int64, uint64:
		return true
	case []any:
		for _, x := range v {
			if _, ok := x.(string); !ok || !safeValues(x) {
				return false
			}
		}
		return true
	}
	return false
}

func captureFields(data []byte) (SavedFields, map[string]any, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return SavedFields{}, nil, errors.New("cannot read team configuration")
	}
	var masked map[string]any
	raw, err := json.Marshal(doc)
	if err != nil {
		return SavedFields{}, nil, err
	}
	if err = json.Unmarshal(raw, &masked); err != nil {
		return SavedFields{}, nil, err
	}
	s := SavedFields{Version: 1, Agents: map[string]map[string]any{}}
	if safeDocument(masked) {
		s.Full = raw
	}
	agents, _ := masked["agents"].(map[string]any)
	for name, val := range agents {
		a, ok := val.(map[string]any)
		if !ok {
			continue
		}
		fields := map[string]any{}
		for _, k := range []string{"description", "welcome_message", "instruction", "model"} {
			v, present := a[k]
			if !present {
				continue
			}
			if str, ok := v.(string); !ok || (k == "model" && safeDisplayModel(str) != str) {
				continue
			}
			fields[k] = v
			delete(a, k)
		}
		s.Agents[name] = fields
	}
	if budget, ok := masked["budget"].(map[string]any); ok {
		s.Budget = map[string]any{}
		for _, k := range []string{"max_tokens", "max_cost", "max_time"} {
			if v, ok := budget[k]; ok && safeValues(v) {
				s.Budget[k] = v
				delete(budget, k)
			}
		}
		if len(budget) == 0 {
			delete(masked, "budget")
		}
	}
	redacted, err := json.Marshal(masked)
	if err != nil {
		return SavedFields{}, nil, err
	}
	s.Protected = fmt.Sprintf("%x", sha256.Sum256(redacted))
	return s, doc, nil
}

func TeamSaveSnapshot(data []byte) ([]byte, error) {
	s, _, err := captureFields(data)
	if err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

// A restricted restore may change only reachable agents' ordinary patch fields.
func (e *Editor) RestoreCandidate(base Revision, actor ActorRef, data, snapshot []byte) ([]byte, []string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.CurrentRevision() != base {
		return nil, nil, errors.New("working revision changed; preview again")
	}
	if err := e.validateActor(actor); err != nil {
		return nil, nil, err
	}
	live, doc, err := captureFields(data)
	if err != nil {
		return nil, nil, err
	}
	var target SavedFields
	if err = json.Unmarshal(snapshot, &target); err != nil || target.Version != 1 {
		return nil, nil, errors.New("unsupported team snapshot")
	}
	if e.mode == EditAuthorityFull && len(target.Full) > 0 && len(live.Full) > 0 && live.Protected != target.Protected {
		var full map[string]any
		if err := json.Unmarshal(target.Full, &full); err != nil || !safeDocument(full) {
			return nil, nil, errors.New("invalid saved configuration")
		}
		candidate, err := yaml.Marshal(full)
		keys := map[string]bool{}
		for k := range doc {
			keys[k] = true
		}
		for k := range full {
			keys[k] = true
		}
		var changed []string
		for k := range keys {
			if !reflect.DeepEqual(doc[k], full[k]) {
				changed = append(changed, k)
			}
		}
		slices.Sort(changed)
		return candidate, changed, err
	}
	if live.Protected != target.Protected {
		return nil, nil, errors.New("protected configuration differs; cannot safely restore this revision")
	}
	root, err := parseRoot(data)
	if err != nil {
		return nil, nil, err
	}
	restricted := e.mode == EditAuthorityRestricted
	if restricted {
		if err = e.actorPresent(root, actor); err != nil {
			return nil, nil, err
		}
	}
	var changes []string
	agents, _ := doc["agents"].(map[string]any)
	for name, to := range target.Agents {
		from, ok := live.Agents[name]
		if !ok {
			return nil, nil, errors.New("agent roster changed")
		}
		a, _ := agents[name].(map[string]any)
		for _, k := range []string{"description", "welcome_message", "instruction", "model"} {
			v, present := to[k]
			old, exists := from[k]
			if present == exists && reflect.DeepEqual(old, v) {
				continue
			}
			if _, protected := a[k]; protected && !exists {
				return nil, nil, errors.New("cannot overwrite protected field")
			}
			str, ok := v.(string)
			if present && !ok {
				return nil, nil, errors.New("unsupported saved field")
			}
			if restricted {
				class := e.sourceClass[stableIDForCurrentKey(root, name)]
				if !e.closure[actor.AgentKey][class] || e.cacheEnabled[class] || (k == "model" && (!present || !e.modelRefs[class][str])) {
					return nil, nil, errors.New("revision exceeds current edit permissions")
				}
			}
			node, err := findAgent(root, name)
			if err != nil {
				return nil, nil, err
			}
			if present {
				setMappingString(node, k, str)
			} else {
				removeMappingEntry(node, k)
			}
			changes = append(changes, "agents."+name+"."+k)
		}
	}
	before, _ := json.Marshal(live.Budget)
	after, _ := json.Marshal(target.Budget)
	if !bytes.Equal(before, after) && !(len(live.Budget) == 0 && len(target.Budget) == 0) {
		if restricted {
			return nil, nil, errors.New("budget restore requires full edit permission")
		}
		budget, _ := doc["budget"].(map[string]any)
		if budget == nil {
			budget = map[string]any{}
		}
		for _, k := range []string{"max_tokens", "max_cost", "max_time"} {
			delete(budget, k)
			if v, ok := target.Budget[k]; ok {
				budget[k] = v
			}
		}
		removeMappingEntry(root, "budget")
		if len(budget) > 0 {
			encoded, err := yaml.Marshal(map[string]any{"budget": budget})
			if err != nil {
				return nil, nil, err
			}
			tmp, err := parseRoot(encoded)
			if err != nil {
				return nil, nil, err
			}
			value := mappingValueMust(tmp, "budget").node.(*ast.MappingNode)
			value.SetIsFlowStyle(true)
			if err = appendMapping(root, "budget", value); err != nil {
				return nil, nil, err
			}
		}
		changes = append(changes, "budget")
	}
	slices.Sort(changes)
	if len(changes) == 0 {
		return data, nil, nil
	}
	candidate, err := encodeYAMLNode(root)
	return candidate, changes, err
}
