package dto

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// DecisionsRequest follows OpenAI's POST /v1/decisions schema. Input remains
// raw JSON so message roles, tool history and cache breakpoints survive relay.
type DecisionsRequest struct {
	Model              string             `json:"model"`
	Input              json.RawMessage    `json:"input"`
	Questions          []DecisionQuestion `json:"questions"`
	PromptCacheKey     *string            `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions json.RawMessage    `json:"prompt_cache_options,omitempty"`
	SafetyIdentifier   *string            `json:"safety_identifier,omitempty"`
}

type DecisionQuestion struct {
	Type         string           `json:"type"`
	Instructions json.RawMessage  `json:"instructions"`
	Name         *string          `json:"name,omitempty"`
	Choices      []DecisionChoice `json:"choices,omitempty"`
	Levels       []DecisionLevel  `json:"levels,omitempty"`
}

type DecisionChoice struct {
	Value       any     `json:"value"`
	Description *string `json:"description,omitempty"`
}

type DecisionLevel struct {
	Label       *string `json:"label"`
	Description *string `json:"description,omitempty"`
}

// decisionContentForCounting separates actual image parts from text. JSON evidence
// is opaque, even when it contains keys named "type" or "image_url".
func decisionContentForCounting(raw json.RawMessage, meta *types.TokenCountMeta) json.RawMessage {
	if kitutil.GetJsonType(raw) != "array" {
		return raw
	}
	var parts []json.RawMessage
	if err := kitutil.Unmarshal(raw, &parts); err != nil {
		return raw
	}
	changed := false
	for i, part := range parts {
		var image struct {
			Type   string `json:"type"`
			URL    string `json:"image_url"`
			Detail string `json:"detail"`
		}
		if kitutil.Unmarshal(part, &image) != nil || image.Type != "input_image" || image.URL == "" {
			continue
		}
		meta.Files = append(meta.Files, types.NewImageFileMeta(types.NewFileSourceFromData(image.URL, ""), image.Detail))
		var fields map[string]json.RawMessage
		_ = kitutil.Unmarshal(part, &fields)
		delete(fields, "image_url")
		parts[i], _ = kitutil.Marshal(fields)
		changed = true
	}
	if !changed {
		return raw
	}
	content, _ := kitutil.Marshal(parts)
	return content
}

func (r *DecisionsRequest) GetTokenCountMeta() *types.TokenCountMeta {
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	input := r.Input
	if kitutil.GetJsonType(input) == "array" {
		var items []map[string]json.RawMessage
		if kitutil.Unmarshal(input, &items) == nil {
			for _, item := range items {
				field := "content"
				switch kitutil.JsonRawMessageToString(item["type"]) {
				case "", "message":
					if kitutil.JsonRawMessageToString(item["role"]) != "user" {
						continue
					}
				case "function_call_output", "custom_tool_call_output":
					field = "output"
				default:
					continue
				}
				if value, ok := item[field]; ok {
					item[field] = decisionContentForCounting(value, meta)
				}
			}
			input, _ = kitutil.Marshal(items)
		}
	}
	questions := slices.Clone(r.Questions)
	for i := range questions {
		questions[i].Instructions = decisionContentForCounting(questions[i].Instructions, meta)
	}
	payload, _ := kitutil.Marshal(struct {
		Input     json.RawMessage    `json:"input"`
		Questions []DecisionQuestion `json:"questions"`
	}{input, questions})
	meta.CombineText = string(payload)
	return meta
}

func (r *DecisionsRequest) IsStream(*http.Request) bool { return false }

func (r *DecisionsRequest) SetModelName(model string) { r.Model = model }

type DecisionsResponse struct {
	Model   string           `json:"model"`
	Answers []DecisionAnswer `json:"answers"`
	Usage   *DecisionUsage   `json:"usage"`
}

type DecisionAnswer struct {
	Type          string                `json:"type"`
	Name          *string               `json:"name"`
	Probability   *float64              `json:"probability,omitempty"`
	Choice        any                   `json:"choice,omitempty"`
	Score         *float64              `json:"score,omitempty"`
	Confidence    *float64              `json:"confidence,omitempty"`
	Probabilities []DecisionProbability `json:"probabilities,omitempty"`
}

type DecisionProbability struct {
	Value       any     `json:"value"`
	Probability float64 `json:"probability"`
	Label       *string `json:"label,omitempty"`
}

// Pointers distinguish missing usage from an explicitly free/zero-token result.
// Keep this wire DTO separate from Usage, whose JSON includes host-only fields.
type DecisionUsage struct {
	InputTokens        *int `json:"input_tokens"`
	OutputTokens       *int `json:"output_tokens"`
	TotalTokens        int  `json:"total_tokens"`
	InputTokensDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}
