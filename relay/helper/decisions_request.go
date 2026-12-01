package helper

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func GetAndValidateDecisionsRequest(c *gin.Context) (*dto.DecisionsRequest, error) {
	request := &dto.DecisionsRequest{}
	if err := common.UnmarshalBodyReusable(c, request); err != nil {
		return nil, err
	}
	if err := ValidateDecisionsRequest(request); err != nil {
		return nil, err
	}
	return request, nil
}

// ValidateDecisionsRequest also runs after channel parameter overrides, before
// conversion. Decisions has no max_tokens, stream or batch multiplier fields.
func ValidateDecisionsRequest(request *dto.DecisionsRequest) error {
	if request.Model == "" {
		return errors.New("model is required")
	}
	if !decisionTextFits(request.Model, 1<<20) {
		return errors.New("model exceeds 1048576 characters")
	}
	if len(request.Questions) < 1 || len(request.Questions) > 400 {
		return errors.New("questions must contain between 1 and 400 questions")
	}
	if request.PromptCacheKey != nil && !decisionTextFits(*request.PromptCacheKey, 64) {
		return errors.New("prompt_cache_key must contain at most 64 characters")
	}
	if request.SafetyIdentifier != nil && !decisionTextFits(*request.SafetyIdentifier, 128) {
		return errors.New("safety_identifier must contain at most 128 characters")
	}
	if opts := gjson.ParseBytes(request.PromptCacheOptions); opts.Type != gjson.Null {
		if !opts.IsObject() {
			return errors.New("prompt_cache_options must be an object")
		}
		if mode := opts.Get("mode"); mode.Type != gjson.Null && mode.Str != "implicit" && mode.Str != "explicit" {
			return errors.New("prompt_cache_options.mode must be implicit or explicit")
		}
		if ttl := opts.Get("ttl"); ttl.Exists() && ttl.Str != "30m" {
			return errors.New("prompt_cache_options.ttl must be 30m")
		}
	}
	images := 0
	for i, question := range request.Questions {
		if err := validateDecisionContent(gjson.ParseBytes(question.Instructions), "instructions", &images); err != nil {
			return fmt.Errorf("questions[%d].instructions: %w", i, err)
		}
		if question.Name != nil && !decisionTextFits(*question.Name, 1<<20) {
			return fmt.Errorf("questions[%d].name exceeds 1048576 characters", i)
		}
		switch question.Type {
		case "predicate":
		case "choice":
			if len(question.Choices) < 2 || len(question.Choices) > 255 {
				return fmt.Errorf("questions[%d].choices must contain between 2 and 255 choices", i)
			}
			seen := make(map[any]bool, len(question.Choices))
			for _, choice := range question.Choices {
				if choice.Description != nil && !decisionTextFits(*choice.Description, 1<<20) {
					return fmt.Errorf("questions[%d] choice description exceeds 1048576 characters", i)
				}
				switch value := choice.Value.(type) {
				case string:
					if !decisionTextFits(value, 1<<20) {
						return fmt.Errorf("questions[%d] choice value exceeds 1048576 characters", i)
					}
				case bool:
				default:
					return fmt.Errorf("questions[%d] choice values must be strings or booleans", i)
				}
				if seen[choice.Value] {
					return fmt.Errorf("questions[%d] choice values must be unique", i)
				}
				seen[choice.Value] = true
			}
		case "score":
			if len(question.Levels) < 2 || len(question.Levels) > 10 {
				return fmt.Errorf("questions[%d].levels must contain between 2 and 10 levels", i)
			}
			for _, level := range question.Levels {
				if level.Label == nil {
					return fmt.Errorf("questions[%d] level labels are required", i)
				}
				if !decisionTextFits(*level.Label, 1<<20) || (level.Description != nil && !decisionTextFits(*level.Description, 1<<20)) {
					return fmt.Errorf("questions[%d] level label or description exceeds 1048576 characters", i)
				}
			}
		default:
			return fmt.Errorf("questions[%d].type must be predicate, choice or score", i)
		}
	}

	input := gjson.ParseBytes(request.Input)
	if input.Type == gjson.String {
		return validateDecisionContent(input, "user", &images)
	}
	if !input.IsArray() {
		return errors.New("input must be a string or an array")
	}
	if input.Get("#").Int() > 131072 {
		return errors.New("input must contain at most 131072 items")
	}
	calls := make(map[string]string)
	for i, item := range input.Array() {
		if !item.IsObject() {
			return fmt.Errorf("input[%d] must be an object", i)
		}
		kind := item.Get("type")
		if !kind.Exists() || kind.Type == gjson.String && kind.Str == "message" {
			role := item.Get("role").Str
			switch role {
			case "user", "system", "developer", "assistant":
			default:
				return fmt.Errorf("input[%d] has an invalid message role", i)
			}
			if phase := item.Get("phase"); phase.Type != gjson.Null && (role != "assistant" || (phase.Str != "commentary" && phase.Str != "final_answer")) {
				return fmt.Errorf("input[%d] has an invalid message phase", i)
			}
			if err := validateDecisionContent(item.Get("content"), role, &images); err != nil {
				return fmt.Errorf("input[%d].content: %w", i, err)
			}
			continue
		}
		switch kind.Str {
		case "function_call", "custom_tool_call":
			id := item.Get("call_id").Str
			field := "arguments"
			if kind.Str == "custom_tool_call" {
				field = "input"
			}
			if id == "" || !decisionTextFits(id, 64) || item.Get("name").Str == "" || item.Get(field).Type != gjson.String {
				return fmt.Errorf("input[%d] requires a call_id, name and string %s", i, field)
			}
			calls[id] = kind.Str
		case "function_call_output", "custom_tool_call_output":
			if calls[item.Get("call_id").Str] != strings.TrimSuffix(kind.Str, "_output") {
				return fmt.Errorf("input[%d].call_id must match the preceding tool call", i)
			}
			if err := validateDecisionContent(item.Get("output"), "tool", &images); err != nil {
				return fmt.Errorf("input[%d].output: %w", i, err)
			}
		default:
			return fmt.Errorf("input[%d] has an unsupported item type", i)
		}
	}
	return nil
}

func decisionTextFits(text string, maxChars int) bool {
	return len(text) <= maxChars || utf8.RuneCountInString(text) <= maxChars
}

var decisionPartTypes = map[string][]string{
	"user":         {"input_text", "input_image", "input_json"},
	"instructions": {"input_text", "input_image", "input_json"},
	"system":       {"input_text"},
	"developer":    {"input_text"},
	"assistant":    {"output_text", "refusal"},
	"tool":         {"input_text", "input_image"},
}

// scope is the message role, a tool output, or per-question instructions.
func validateDecisionContent(content gjson.Result, scope string, images *int) error {
	if content.Type == gjson.String {
		limit := 10 << 20
		if scope == "instructions" {
			limit = 1 << 20
		}
		if !decisionTextFits(content.Str, limit) {
			return fmt.Errorf("text exceeds %d characters", limit)
		}
		return nil
	}
	if !content.IsArray() {
		return errors.New("expected a string or an array of content parts")
	}
	partCount := content.Get("#").Int()
	if partCount > 16384 || (scope == "instructions" && partCount == 0) {
		return errors.New("invalid number of content parts")
	}
	for i, part := range content.Array() {
		kind := part.Get("type").Str
		if !slices.Contains(decisionPartTypes[scope], kind) {
			return fmt.Errorf("part %d: %q is not supported in %s", i, kind, scope)
		}
		if bp := part.Get("prompt_cache_breakpoint"); bp.Type != gjson.Null {
			if scope == "instructions" || (kind != "input_image" && kind != "input_text") {
				return fmt.Errorf("prompt_cache_breakpoint is not supported on part %d", i)
			}
			if mode := bp.Get("mode"); !bp.IsObject() || (mode.Exists() && mode.Str != "explicit") {
				return fmt.Errorf("invalid prompt_cache_breakpoint on part %d", i)
			}
		}
		switch kind {
		case "input_text", "output_text", "refusal":
			field := "text"
			if kind == "refusal" {
				field = "refusal"
			}
			text := part.Get(field)
			if text.Type != gjson.String || !decisionTextFits(text.Str, 10<<20) {
				return fmt.Errorf("part %d requires a string %s of at most 10485760 characters", i, field)
			}
		case "input_image":
			url := part.Get("image_url").Str
			if !strings.HasPrefix(url, "data:") && !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
				return fmt.Errorf("part %d requires a data or HTTP(S) image_url", i)
			}
			detail := part.Get("detail")
			if detail.Type != gjson.Null && detail.Str != "low" && detail.Str != "high" && detail.Str != "auto" && detail.Str != "original" {
				return fmt.Errorf("part %d has an invalid image detail", i)
			}
			*images++
			if *images > 128 {
				return errors.New("input and questions may contain at most 128 images in total")
			}
		case "input_json":
			data := part.Get("data")
			if !data.IsObject() && !data.IsArray() {
				return fmt.Errorf("part %d requires a JSON object or array of objects in data", i)
			}
			if len(data.Raw) > 256<<10 && len(data.Get("@ugly").Raw) > 256<<10 {
				return fmt.Errorf("part %d exceeds 256 KiB of compact JSON", i)
			}
			count := 0
			if err := validateDecisionJSON(data, 0, &count); err != nil {
				return fmt.Errorf("part %d: %w", i, err)
			}
		}
	}
	return nil
}

func validateDecisionJSON(value gjson.Result, depth int, count *int) error {
	*count++
	if *count > 10000 {
		return errors.New("input_json exceeds 10000 values")
	}
	if !value.IsObject() && !value.IsArray() {
		return nil
	}
	if depth >= 32 {
		return errors.New("input_json exceeds 32 container levels")
	}
	var err error
	value.ForEach(func(_, child gjson.Result) bool {
		if depth == 0 && value.IsArray() && !child.IsObject() {
			err = errors.New("input_json array elements must be objects")
		} else {
			err = validateDecisionJSON(child, depth+1, count)
		}
		return err == nil
	})
	return err
}
