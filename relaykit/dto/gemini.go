package dto

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"
)

type GeminiChatRequest struct {
	Requests           []GeminiChatRequest        `json:"requests,omitempty"` // For batch requests
	Contents           []GeminiChatContent        `json:"contents"`
	SafetySettings     []GeminiChatSafetySettings `json:"safetySettings,omitempty"`
	GenerationConfig   GeminiChatGenerationConfig `json:"generationConfig"`
	Tools              json.RawMessage            `json:"tools,omitempty"`
	ToolConfig         *ToolConfig                `json:"toolConfig,omitempty"`
	SystemInstructions *GeminiChatContent         `json:"systemInstruction,omitempty"`
	CachedContent      string                     `json:"cachedContent,omitempty"`
	ContinuationToken  json.RawMessage            `json:"continuationToken,omitempty"`
}

// UnmarshalJSON allows GeminiChatRequest to accept both snake_case and camelCase fields.
func (r *GeminiChatRequest) UnmarshalJSON(data []byte) error {
	type Alias GeminiChatRequest
	var aux struct {
		Alias
		SystemInstructionSnake *GeminiChatContent          `json:"system_instruction,omitempty"`
		GenerationConfigCamel  *GeminiChatGenerationConfig `json:"generationConfig"`
		GenerationConfigSnake  *GeminiChatGenerationConfig `json:"generation_config"`
		ContinuationTokenSnake json.RawMessage             `json:"continuation_token,omitempty"`
	}

	if err := kitutil.Unmarshal(data, &aux); err != nil {
		return err
	}

	*r = GeminiChatRequest(aux.Alias)
	if aux.GenerationConfigCamel != nil && aux.GenerationConfigSnake != nil && !reflect.DeepEqual(aux.GenerationConfigCamel, aux.GenerationConfigSnake) {
		return fmt.Errorf("conflicting generationConfig and generation_config")
	}
	if aux.GenerationConfigCamel != nil {
		r.GenerationConfig = *aux.GenerationConfigCamel
	}
	if aux.GenerationConfigSnake != nil {
		r.GenerationConfig = *aux.GenerationConfigSnake
	}

	if aux.SystemInstructionSnake != nil {
		r.SystemInstructions = aux.SystemInstructionSnake
	}
	if aux.ContinuationTokenSnake != nil {
		r.ContinuationToken = aux.ContinuationTokenSnake
	}

	return nil
}

type ToolConfig struct {
	FunctionCallingConfig            *FunctionCallingConfig `json:"functionCallingConfig,omitempty"`
	RetrievalConfig                  *RetrievalConfig       `json:"retrievalConfig,omitempty"`
	IncludeServerSideToolInvocations *bool                  `json:"includeServerSideToolInvocations,omitempty"`
}

type FunctionCallingConfig struct {
	Mode                        FunctionCallingConfigMode `json:"mode,omitempty"`
	AllowedFunctionNames        []string                  `json:"allowedFunctionNames,omitempty"`
	StreamFunctionCallArguments *bool                     `json:"streamFunctionCallArguments,omitempty"`
}
type FunctionCallingConfigMode string

type RetrievalConfig struct {
	LatLng       *LatLng `json:"latLng,omitempty"`
	LanguageCode string  `json:"languageCode,omitempty"`
}

type LatLng struct {
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

// createGeminiFileSource 根据数据内容创建正确类型的 FileSource
func createGeminiFileSource(data string, mimeType string) types.FileSource {
	if strings.HasPrefix(data, "http://") || strings.HasPrefix(data, "https://") {
		return types.NewURLFileSource(data)
	}
	return types.NewBase64FileSource(data, mimeType)
}

func (r *GeminiChatRequest) GetTokenCountMeta() *types.TokenCountMeta {
	var files []*types.FileMeta = make([]*types.FileMeta, 0)

	var maxTokens int

	if r.GenerationConfig.MaxOutputTokens != nil && *r.GenerationConfig.MaxOutputTokens > 0 {
		maxTokens = int(*r.GenerationConfig.MaxOutputTokens)
	}

	var inputTexts []string
	if r.SystemInstructions != nil {
		for _, part := range r.SystemInstructions.Parts {
			if part.Text != "" {
				inputTexts = append(inputTexts, part.Text)
			}
		}
	}
	for _, content := range r.Contents {
		for _, part := range content.Parts {
			if part.Text != "" {
				inputTexts = append(inputTexts, part.Text)
			}
			// Function calls and responses replayed in agent loops are part of the prompt.
			if part.FunctionCall != nil {
				args, _ := kitutil.Marshal(part.FunctionCall.Arguments)
				inputTexts = append(inputTexts, part.FunctionCall.FunctionName, string(args))
			}
			mediaParts := []GeminiPart{part}
			if part.FunctionResponse != nil {
				inputTexts = append(inputTexts, part.FunctionResponse.Name)
				// Count tool output as the text the model reads, not JSON-escaped.
				for _, key := range slices.Sorted(maps.Keys(part.FunctionResponse.Response)) {
					if text, ok := part.FunctionResponse.Response[key].(string); ok {
						inputTexts = append(inputTexts, text)
						continue
					}
					value, _ := kitutil.Marshal(part.FunctionResponse.Response[key])
					inputTexts = append(inputTexts, string(value))
				}
				// Multimodal function responses carry media such as agent screenshots.
				var responseParts []GeminiPart
				if kitutil.Unmarshal(part.FunctionResponse.Parts, &responseParts) == nil {
					mediaParts = append(mediaParts, responseParts...)
				}
			}
			for _, media := range mediaParts {
				var source types.FileSource
				var mimeType string
				if media.InlineData != nil {
					source = media.InlineData.ToFileSource()
					mimeType = media.InlineData.MimeType
				} else if media.FileData != nil && media.FileData.FileUri != "" {
					source = types.NewURLFileSource(media.FileData.FileUri)
					mimeType = media.FileData.MimeType
				}
				if source == nil {
					continue
				}
				var fileType types.FileType
				if strings.HasPrefix(mimeType, "image/") {
					fileType = types.FileTypeImage
				} else if strings.HasPrefix(mimeType, "audio/") {
					fileType = types.FileTypeAudio
				} else if strings.HasPrefix(mimeType, "video/") {
					fileType = types.FileTypeVideo
				} else {
					fileType = types.FileTypeFile
				}
				// Image cost depends on the media resolution; a part's own level
				// overrides the request-wide one.
				detail := string(r.GenerationConfig.MediaResolution)
				var partResolution struct {
					Level string `json:"level"`
				}
				if kitutil.Unmarshal(media.MediaResolution, &partResolution) == nil && partResolution.Level != "" {
					detail = partResolution.Level
				}
				files = append(files, &types.FileMeta{
					FileType: fileType,
					Source:   source,
					Detail:   detail,
				})
			}
		}
	}
	if len(r.Tools) > 0 {
		inputTexts = append(inputTexts, string(r.Tools))
	}

	inputText := strings.Join(inputTexts, "\n")
	return &types.TokenCountMeta{
		CombineText: inputText,
		Files:       files,
		MaxTokens:   maxTokens,
	}
}

func (r *GeminiChatRequest) IsStream(c *http.Request) bool {
	if c == nil {
		return false
	}
	if c.URL.Query().Get("alt") == "sse" {
		return true
	}
	// Native Gemini API uses URL action to indicate streaming:
	// /v1beta/models/{model}:streamGenerateContent
	if strings.Contains(c.URL.Path, "streamGenerateContent") {
		return true
	}
	return false
}

func (r *GeminiChatRequest) SetModelName(modelName string) {
	// GeminiChatRequest does not have a model field, so this method does nothing.
}

func (r *GeminiChatRequest) GetTools() []GeminiChatTool {
	var tools []GeminiChatTool
	if strings.HasPrefix(string(r.Tools), "[") {
		// is array
		if err := kitutil.Unmarshal(r.Tools, &tools); err != nil {
			kitutil.LogError("error_unmarshalling_tools: " + err.Error())
			return nil
		}
	} else if strings.HasPrefix(string(r.Tools), "{") {
		// is object
		singleTool := GeminiChatTool{}
		if err := kitutil.Unmarshal(r.Tools, &singleTool); err != nil {
			kitutil.LogError("error_unmarshalling_single_tool: " + err.Error())
			return nil
		}
		tools = []GeminiChatTool{singleTool}
	}
	return tools
}

func (r *GeminiChatRequest) SetTools(tools []GeminiChatTool) {
	if len(tools) == 0 {
		r.Tools = json.RawMessage("[]")
		return
	}

	// Marshal the tools to JSON
	data, err := kitutil.Marshal(tools)
	if err != nil {
		kitutil.LogError("error_marshalling_tools: " + err.Error())
		return
	}
	r.Tools = data
}

type GeminiThinkingConfig struct {
	IncludeThoughts *bool `json:"includeThoughts,omitempty"`
	ThinkingBudget  *int  `json:"thinkingBudget,omitempty"`
	// TODO Conflict with thinkingbudget.
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

// UnmarshalJSON allows GeminiThinkingConfig to accept both snake_case and camelCase fields.
func (c *GeminiThinkingConfig) UnmarshalJSON(data []byte) error {
	type Alias GeminiThinkingConfig
	var aux struct {
		Alias
		IncludeThoughtsSnake *bool  `json:"include_thoughts,omitempty"`
		ThinkingBudgetSnake  *int   `json:"thinking_budget,omitempty"`
		ThinkingLevelSnake   string `json:"thinking_level,omitempty"`
	}

	if err := kitutil.Unmarshal(data, &aux); err != nil {
		return err
	}

	*c = GeminiThinkingConfig(aux.Alias)

	if aux.IncludeThoughtsSnake != nil {
		c.IncludeThoughts = aux.IncludeThoughtsSnake
	}

	if aux.ThinkingBudgetSnake != nil {
		c.ThinkingBudget = aux.ThinkingBudgetSnake
	}

	if aux.ThinkingLevelSnake != "" {
		c.ThinkingLevel = aux.ThinkingLevelSnake
	}

	return nil
}

func (c *GeminiThinkingConfig) SetThinkingBudget(budget int) {
	c.ThinkingBudget = &budget
}

type GeminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

func (d *GeminiInlineData) ToFileSource() types.FileSource {
	if d == nil || d.Data == "" {
		return nil
	}
	return types.NewFileSourceFromData(d.Data, d.MimeType)
}

// UnmarshalJSON custom unmarshaler for GeminiInlineData to support snake_case and camelCase for MimeType
func (g *GeminiInlineData) UnmarshalJSON(data []byte) error {
	var value struct {
		Data          string  `json:"data"`
		MimeType      *string `json:"mimeType"`
		MimeTypeSnake *string `json:"mime_type"`
	}
	if err := kitutil.Unmarshal(data, &value); err != nil {
		return err
	}
	if value.MimeType != nil && value.MimeTypeSnake != nil && *value.MimeType != *value.MimeTypeSnake {
		return fmt.Errorf("conflicting mimeType and mime_type")
	}
	*g = GeminiInlineData{Data: value.Data}
	if value.MimeType != nil {
		g.MimeType = *value.MimeType
	}
	if value.MimeTypeSnake != nil {
		g.MimeType = *value.MimeTypeSnake
	}
	return nil
}

type FunctionCall struct {
	// ID is optional in the Gemini protocol and identifies the matching function response.
	ID           string             `json:"id,omitempty"`
	FunctionName string             `json:"name"`
	Arguments    any                `json:"args"`
	PartialArgs  []GeminiPartialArg `json:"partialArgs,omitempty"`
	WillContinue *bool              `json:"willContinue,omitempty"`
}

type GeminiPartialArg struct {
	JSONPath     string          `json:"jsonPath"`
	NumberValue  *float64        `json:"numberValue,omitempty"`
	StringValue  *string         `json:"stringValue,omitempty"`
	BoolValue    *bool           `json:"boolValue,omitempty"`
	NullValue    json.RawMessage `json:"nullValue,omitempty"`
	WillContinue *bool           `json:"willContinue,omitempty"`
}

type GeminiFunctionResponse struct {
	Name         string          `json:"name"`
	Response     map[string]any  `json:"response"`
	WillContinue json.RawMessage `json:"willContinue,omitempty"`
	Scheduling   json.RawMessage `json:"scheduling,omitempty"`
	Parts        json.RawMessage `json:"parts,omitempty"`
	ID           json.RawMessage `json:"id,omitempty"`
}

type GeminiPartExecutableCode struct {
	Language string `json:"language,omitempty"`
	Code     string `json:"code,omitempty"`
}

type GeminiPartCodeExecutionResult struct {
	Outcome string `json:"outcome,omitempty"`
	Output  string `json:"output,omitempty"`
}

type GeminiFileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileUri  string `json:"fileUri,omitempty"`
}

func (f *GeminiFileData) UnmarshalJSON(data []byte) error {
	var value struct {
		MimeType      *string `json:"mimeType"`
		FileURI       *string `json:"fileUri"`
		MimeTypeSnake *string `json:"mime_type"`
		FileURISnake  *string `json:"file_uri"`
	}
	if err := kitutil.Unmarshal(data, &value); err != nil {
		return err
	}
	if value.MimeType != nil && value.MimeTypeSnake != nil && *value.MimeType != *value.MimeTypeSnake {
		return fmt.Errorf("conflicting mimeType and mime_type")
	}
	if value.FileURI != nil && value.FileURISnake != nil && *value.FileURI != *value.FileURISnake {
		return fmt.Errorf("conflicting fileUri and file_uri")
	}
	*f = GeminiFileData{}
	if value.MimeType != nil {
		f.MimeType = *value.MimeType
	}
	if value.MimeTypeSnake != nil {
		f.MimeType = *value.MimeTypeSnake
	}
	if value.FileURI != nil {
		f.FileUri = *value.FileURI
	}
	if value.FileURISnake != nil {
		f.FileUri = *value.FileURISnake
	}
	return nil
}

type GeminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	InlineData       *GeminiInlineData       `json:"inlineData,omitempty"`
	FunctionCall     *FunctionCall           `json:"functionCall,omitempty"`
	ThoughtSignature json.RawMessage         `json:"thoughtSignature,omitempty"`
	FunctionResponse *GeminiFunctionResponse `json:"functionResponse,omitempty"`
	// Optional. Media resolution for the input media.
	MediaResolution     json.RawMessage                `json:"mediaResolution,omitempty"`
	MediaProcessing     json.RawMessage                `json:"mediaProcessing,omitempty"`
	VideoMetadata       json.RawMessage                `json:"videoMetadata,omitempty"`
	FileData            *GeminiFileData                `json:"fileData,omitempty"`
	ExecutableCode      *GeminiPartExecutableCode      `json:"executableCode,omitempty"`
	CodeExecutionResult *GeminiPartCodeExecutionResult `json:"codeExecutionResult,omitempty"`
}

// UnmarshalJSON accepts snake_case and camelCase attachment fields.
func (p *GeminiPart) UnmarshalJSON(data []byte) error {
	// Alias to avoid recursion during unmarshalling
	type Alias GeminiPart
	var aux struct {
		Alias
		InlineDataSnake       *GeminiInlineData       `json:"inline_data,omitempty"` // snake_case variant
		FileDataSnake         *GeminiFileData         `json:"file_data,omitempty"`
		FunctionResponseSnake *GeminiFunctionResponse `json:"function_response,omitempty"`
		MediaProcessingSnake  json.RawMessage         `json:"media_processing,omitempty"`
	}

	if err := kitutil.Unmarshal(data, &aux); err != nil {
		return err
	}

	// Assign fields from alias
	*p = GeminiPart(aux.Alias)
	if aux.FunctionResponseSnake != nil {
		if p.FunctionResponse != nil && !reflect.DeepEqual(p.FunctionResponse, aux.FunctionResponseSnake) {
			return fmt.Errorf("conflicting functionResponse and function_response")
		}
		p.FunctionResponse = aux.FunctionResponseSnake
	}
	if aux.FileDataSnake != nil {
		if p.FileData != nil && *p.FileData != *aux.FileDataSnake {
			return fmt.Errorf("conflicting fileData and file_data")
		}
		p.FileData = aux.FileDataSnake
	}
	if p.InlineData != nil && aux.InlineDataSnake != nil && *p.InlineData != *aux.InlineDataSnake {
		return fmt.Errorf("conflicting inlineData and inline_data")
	}

	// Prioritize snake_case for InlineData if present
	if aux.InlineDataSnake != nil {
		p.InlineData = aux.InlineDataSnake
	} else if aux.InlineData != nil { // Fallback to camelCase from Alias
		p.InlineData = aux.InlineData
	}
	if p.FileData != nil && p.InlineData != nil {
		return fmt.Errorf("a Gemini part cannot contain both fileData and inlineData")
	}
	if aux.MediaProcessingSnake != nil {
		p.MediaProcessing = aux.MediaProcessingSnake
	}
	// Other fields like Text, FunctionCall etc. are already populated via aux.Alias

	return nil
}

type GeminiChatContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GeminiPart `json:"parts"`
}

type GeminiChatSafetySettings struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type GeminiChatTool struct {
	GoogleSearch          any             `json:"googleSearch,omitempty"`
	GoogleSearchRetrieval any             `json:"googleSearchRetrieval,omitempty"`
	GoogleMaps            json.RawMessage `json:"googleMaps,omitempty"`
	EnterpriseWebSearch   json.RawMessage `json:"enterpriseWebSearch,omitempty"`
	CodeExecution         any             `json:"codeExecution,omitempty"`
	FunctionDeclarations  any             `json:"functionDeclarations,omitempty"`
	URLContext            any             `json:"urlContext,omitempty"`
	FileSearch            json.RawMessage `json:"fileSearch,omitempty"`
	ComputerUse           json.RawMessage `json:"computerUse,omitempty"`
	Retrieval             json.RawMessage `json:"retrieval,omitempty"`
}

type GeminiChatGenerationConfig struct {
	Temperature                *float64              `json:"temperature,omitempty"`
	TopP                       *float64              `json:"topP,omitempty"`
	TopK                       *float64              `json:"topK,omitempty"`
	MaxOutputTokens            *uint                 `json:"maxOutputTokens,omitempty"`
	CandidateCount             *int                  `json:"candidateCount,omitempty"`
	StopSequences              []string              `json:"stopSequences,omitempty"`
	ResponseMimeType           string                `json:"responseMimeType,omitempty"`
	ResponseSchema             any                   `json:"responseSchema,omitempty"`
	ResponseJsonSchema         json.RawMessage       `json:"responseJsonSchema,omitempty"`
	PresencePenalty            *float32              `json:"presencePenalty,omitempty"`
	FrequencyPenalty           *float32              `json:"frequencyPenalty,omitempty"`
	ResponseLogprobs           *bool                 `json:"responseLogprobs,omitempty"`
	Logprobs                   *int32                `json:"logprobs,omitempty"`
	EnableEnhancedCivicAnswers *bool                 `json:"enableEnhancedCivicAnswers,omitempty"`
	MediaResolution            MediaResolution       `json:"mediaResolution,omitempty"`
	MediaProcessing            json.RawMessage       `json:"mediaProcessing,omitempty"`
	Seed                       *int64                `json:"seed,omitempty"`
	ResponseModalities         []string              `json:"responseModalities,omitempty"`
	ThinkingConfig             *GeminiThinkingConfig `json:"thinkingConfig,omitempty"`
	SpeechConfig               json.RawMessage       `json:"speechConfig,omitempty"` // RawMessage to allow flexible speech config
	ImageConfig                json.RawMessage       `json:"imageConfig,omitempty"`  // RawMessage to allow flexible image config
}

// UnmarshalJSON allows GeminiChatGenerationConfig to accept both snake_case and camelCase fields.
func (c *GeminiChatGenerationConfig) UnmarshalJSON(data []byte) error {
	type Alias GeminiChatGenerationConfig
	var aux struct {
		Alias
		TopPSnake                       *float64              `json:"top_p,omitempty"`
		TopKSnake                       *float64              `json:"top_k,omitempty"`
		MaxOutputTokensSnake            *uint                 `json:"max_output_tokens,omitempty"`
		CandidateCountSnake             *int                  `json:"candidate_count,omitempty"`
		StopSequencesSnake              []string              `json:"stop_sequences,omitempty"`
		ResponseMimeTypeSnake           string                `json:"response_mime_type,omitempty"`
		ResponseSchemaSnake             any                   `json:"response_schema,omitempty"`
		ResponseJsonSchemaSnake         json.RawMessage       `json:"response_json_schema,omitempty"`
		PresencePenaltySnake            *float32              `json:"presence_penalty,omitempty"`
		FrequencyPenaltySnake           *float32              `json:"frequency_penalty,omitempty"`
		ResponseLogprobsSnake           *bool                 `json:"response_logprobs,omitempty"`
		EnableEnhancedCivicAnswersSnake *bool                 `json:"enable_enhanced_civic_answers,omitempty"`
		MediaResolutionSnake            MediaResolution       `json:"media_resolution,omitempty"`
		MediaProcessingSnake            json.RawMessage       `json:"media_processing,omitempty"`
		ResponseModalitiesSnake         []string              `json:"response_modalities,omitempty"`
		ThinkingConfigSnake             *GeminiThinkingConfig `json:"thinking_config,omitempty"`
		SpeechConfigSnake               json.RawMessage       `json:"speech_config,omitempty"`
		ImageConfigSnake                json.RawMessage       `json:"image_config,omitempty"`
	}

	if err := kitutil.Unmarshal(data, &aux); err != nil {
		return err
	}

	if aux.MaxOutputTokens != nil && aux.MaxOutputTokensSnake != nil && *aux.MaxOutputTokens != *aux.MaxOutputTokensSnake {
		return fmt.Errorf("conflicting maxOutputTokens and max_output_tokens")
	}
	*c = GeminiChatGenerationConfig(aux.Alias)

	// Prioritize snake_case if present
	if aux.TopPSnake != nil {
		c.TopP = aux.TopPSnake
	}
	if aux.TopKSnake != nil {
		c.TopK = aux.TopKSnake
	}
	if aux.MaxOutputTokensSnake != nil {
		c.MaxOutputTokens = aux.MaxOutputTokensSnake
	}
	if aux.CandidateCountSnake != nil {
		c.CandidateCount = aux.CandidateCountSnake
	}
	if len(aux.StopSequencesSnake) > 0 {
		c.StopSequences = aux.StopSequencesSnake
	}
	if aux.ResponseMimeTypeSnake != "" {
		c.ResponseMimeType = aux.ResponseMimeTypeSnake
	}
	if aux.ResponseSchemaSnake != nil {
		c.ResponseSchema = aux.ResponseSchemaSnake
	}
	if len(aux.ResponseJsonSchemaSnake) > 0 {
		c.ResponseJsonSchema = aux.ResponseJsonSchemaSnake
	}
	if aux.PresencePenaltySnake != nil {
		c.PresencePenalty = aux.PresencePenaltySnake
	}
	if aux.FrequencyPenaltySnake != nil {
		c.FrequencyPenalty = aux.FrequencyPenaltySnake
	}
	if aux.ResponseLogprobsSnake != nil {
		c.ResponseLogprobs = aux.ResponseLogprobsSnake
	}
	if aux.EnableEnhancedCivicAnswersSnake != nil {
		c.EnableEnhancedCivicAnswers = aux.EnableEnhancedCivicAnswersSnake
	}
	if aux.MediaResolutionSnake != "" {
		c.MediaResolution = aux.MediaResolutionSnake
	}
	if aux.MediaProcessingSnake != nil {
		c.MediaProcessing = aux.MediaProcessingSnake
	}
	if len(aux.ResponseModalitiesSnake) > 0 {
		c.ResponseModalities = aux.ResponseModalitiesSnake
	}
	if aux.ThinkingConfigSnake != nil {
		c.ThinkingConfig = aux.ThinkingConfigSnake
	}
	if len(aux.SpeechConfigSnake) > 0 {
		c.SpeechConfig = aux.SpeechConfigSnake
	}
	if len(aux.ImageConfigSnake) > 0 {
		c.ImageConfig = aux.ImageConfigSnake
	}

	return nil
}

type MediaResolution string

type GeminiChatCandidate struct {
	Content           GeminiChatContent        `json:"content"`
	FinishReason      *string                  `json:"finishReason"`
	ContinuationToken json.RawMessage          `json:"continuationToken,omitempty"`
	Index             int64                    `json:"index"`
	SafetyRatings     []GeminiChatSafetyRating `json:"safetyRatings"`
	GroundingMetadata *GeminiGroundingMetadata `json:"groundingMetadata,omitempty"`
}

type GeminiGroundingMetadata struct {
	WebSearchQueries             []string        `json:"webSearchQueries,omitempty"`
	ImageSearchQueries           []string        `json:"imageSearchQueries,omitempty"`
	RetrievalQueries             []string        `json:"retrievalQueries,omitempty"`
	GroundingChunks              json.RawMessage `json:"groundingChunks,omitempty"`
	GroundingSupports            json.RawMessage `json:"groundingSupports,omitempty"`
	SearchEntryPoint             json.RawMessage `json:"searchEntryPoint,omitempty"`
	RetrievalMetadata            json.RawMessage `json:"retrievalMetadata,omitempty"`
	SourceFlaggingUris           json.RawMessage `json:"sourceFlaggingUris,omitempty"`
	GoogleMapsWidgetContextToken string          `json:"googleMapsWidgetContextToken,omitempty"`
}

type GeminiChatSafetyRating struct {
	Category    string `json:"category"`
	Probability string `json:"probability"`
}

type GeminiChatPromptFeedback struct {
	SafetyRatings []GeminiChatSafetyRating `json:"safetyRatings"`
	BlockReason   *string                  `json:"blockReason,omitempty"`
}

type GeminiChatResponse struct {
	Candidates       []GeminiChatCandidate     `json:"candidates"`
	PromptFeedback   *GeminiChatPromptFeedback `json:"promptFeedback,omitempty"`
	UsageMetadata    GeminiUsageMetadata       `json:"usageMetadata"`
	HasUsageMetadata bool                      `json:"-"`
}

// UnmarshalJSON records whether Gemini returned usageMetadata while preserving
// the historical wire shape that always marshals the usageMetadata field.
//
// IMPORTANT: aux shadows GeminiChatResponse. Any field added to
// GeminiChatResponse must also be added to aux (and copied below), otherwise it
// is silently dropped during unmarshal.
func (r *GeminiChatResponse) UnmarshalJSON(data []byte) error {
	var aux struct {
		Candidates     []GeminiChatCandidate     `json:"candidates"`
		PromptFeedback *GeminiChatPromptFeedback `json:"promptFeedback,omitempty"`
		UsageMetadata  *GeminiUsageMetadata      `json:"usageMetadata"`
	}
	if err := kitutil.Unmarshal(data, &aux); err != nil {
		return err
	}
	r.Candidates = aux.Candidates
	r.PromptFeedback = aux.PromptFeedback
	r.HasUsageMetadata = aux.UsageMetadata != nil
	if aux.UsageMetadata != nil {
		r.UsageMetadata = *aux.UsageMetadata
	} else {
		r.UsageMetadata = GeminiUsageMetadata{thoughtsPresence: geminiThoughtsOmitted}
	}
	return nil
}

func (r *GeminiChatResponse) GetUsageMetadata() *GeminiUsageMetadata {
	if r == nil {
		return nil
	}
	if r.HasUsageMetadata || HasGeminiUsageMetadataTokens(&r.UsageMetadata) {
		return &r.UsageMetadata
	}
	return nil
}

type GeminiUsageMetadata struct {
	PromptTokenCount           int                         `json:"promptTokenCount"`
	ToolUsePromptTokenCount    int                         `json:"toolUsePromptTokenCount"`
	CandidatesTokenCount       int                         `json:"candidatesTokenCount"`
	TotalTokenCount            int                         `json:"totalTokenCount"`
	ThoughtsTokenCount         int                         `json:"thoughtsTokenCount"`
	CachedContentTokenCount    int                         `json:"cachedContentTokenCount"`
	PromptTokensDetails        []GeminiPromptTokensDetails `json:"promptTokensDetails"`
	ToolUsePromptTokensDetails []GeminiPromptTokensDetails `json:"toolUsePromptTokensDetails"`
	CandidatesTokensDetails    []GeminiPromptTokensDetails `json:"candidatesTokensDetails"`
	BillingUsage               *BillingUsage               `json:"billing_usage,omitempty"`
	thoughtsPresence           geminiThoughtsPresence
}

type geminiThoughtsPresence uint8

const (
	geminiThoughtsUnspecified geminiThoughtsPresence = iota // constructed in Go
	geminiThoughtsOmitted
	geminiThoughtsReported
)

// ReportsThoughtsTokenCount distinguishes an upstream correction to zero from
// a partial snapshot. Go-constructed snapshots retain their paired-count convention.
func (m *GeminiUsageMetadata) ReportsThoughtsTokenCount() bool {
	if m == nil {
		return false
	}
	if m.ThoughtsTokenCount != 0 {
		return m.ThoughtsTokenCount > 0
	}
	return m.thoughtsPresence == geminiThoughtsReported ||
		(m.thoughtsPresence == geminiThoughtsUnspecified && m.CandidatesTokenCount > 0)
}

type geminiUsageFields GeminiUsageMetadata

func (m *GeminiUsageMetadata) UnmarshalJSON(data []byte) error {
	var wire struct {
		geminiUsageFields
		Thoughts *int `json:"thoughtsTokenCount"`
	}
	if err := kitutil.Unmarshal(data, &wire); err != nil {
		return err
	}
	*m = GeminiUsageMetadata(wire.geminiUsageFields)
	m.thoughtsPresence = geminiThoughtsOmitted
	if wire.Thoughts != nil {
		m.ThoughtsTokenCount = *wire.Thoughts
		m.thoughtsPresence = geminiThoughtsReported
	}
	return nil
}

func (m GeminiUsageMetadata) MarshalJSON() ([]byte, error) {
	if m.thoughtsPresence == geminiThoughtsOmitted && m.ThoughtsTokenCount == 0 {
		// Keep an omitted field absent when forwarding partial billing snapshots.
		return kitutil.Marshal(struct {
			geminiUsageFields
			Thoughts *int `json:"thoughtsTokenCount,omitempty"`
		}{geminiUsageFields: geminiUsageFields(m)})
	}
	return kitutil.Marshal(geminiUsageFields(m))
}

type GeminiPromptTokensDetails struct {
	Modality   string `json:"modality"`
	TokenCount int    `json:"tokenCount"`
}

// Deep Research related structs
type GeminiDeepResearchRequest struct {
	Input       string                         `json:"input"`
	Agent       string                         `json:"agent"`
	Background  bool                           `json:"background"`
	Stream      bool                           `json:"stream"`
	AgentConfig *GeminiDeepResearchAgentConfig `json:"agent_config,omitempty"`
}

type GeminiDeepResearchAgentConfig struct {
	Type              string `json:"type,omitempty"`
	ThinkingSummaries string `json:"thinking_summaries,omitempty"`
}

// GeminiDeepResearchSSEEvent represents a parsed SSE event from deep research streaming
type GeminiDeepResearchSSEEvent struct {
	Event string `json:"-"` // event type from "event:" line
	// For interaction.start
	Interaction *GeminiDeepResearchInteraction `json:"interaction,omitempty"`
	EventID     string                         `json:"event_id,omitempty"`
	// For content.delta
	Delta *GeminiDeepResearchDelta `json:"delta,omitempty"`
}

type GeminiDeepResearchInteraction struct {
	ID     string                   `json:"id"`
	Status string                   `json:"status,omitempty"`
	Usage  *GeminiDeepResearchUsage `json:"usage,omitempty"`
}

type GeminiDeepResearchUsage struct {
	TotalTokens        int `json:"total_tokens"`
	TotalInputTokens   int `json:"total_input_tokens"`
	TotalOutputTokens  int `json:"total_output_tokens"`
	TotalCachedTokens  int `json:"total_cached_tokens"`
	TotalToolUseTokens int `json:"total_tool_use_tokens"`
	TotalThoughtTokens int `json:"total_thought_tokens"`
}

type GeminiDeepResearchDelta struct {
	Type    string                          `json:"type"`
	Text    string                          `json:"text,omitempty"`
	Content *GeminiDeepResearchDeltaContent `json:"content,omitempty"`
}

type GeminiDeepResearchDeltaContent struct {
	Text string `json:"text"`
}

// Imagen related structs
type GeminiImageRequest struct {
	Instances  []GeminiImageInstance `json:"instances"`
	Parameters GeminiImageParameters `json:"parameters"`
}

type GeminiImageInstance struct {
	Prompt string `json:"prompt"`
}

type GeminiImageParameters struct {
	SampleCount      int    `json:"sampleCount,omitempty"`
	AspectRatio      string `json:"aspectRatio,omitempty"`
	PersonGeneration string `json:"personGeneration,omitempty"`
	ImageSize        string `json:"imageSize,omitempty"`
}

type GeminiImageResponse struct {
	Predictions []GeminiImagePrediction `json:"predictions"`
}

type GeminiImagePrediction struct {
	MimeType           string `json:"mimeType"`
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
	RaiFilteredReason  string `json:"raiFilteredReason,omitempty"`
	SafetyAttributes   any    `json:"safetyAttributes,omitempty"`
}

// Embedding related structs
type GeminiEmbeddingRequest struct {
	Model                string            `json:"model,omitempty"`
	Content              GeminiChatContent `json:"content"`
	TaskType             string            `json:"taskType,omitempty"`
	Title                string            `json:"title,omitempty"`
	OutputDimensionality int               `json:"outputDimensionality,omitempty"`
}

func (r *GeminiEmbeddingRequest) IsStream(c *http.Request) bool {
	// Gemini embedding requests are not streamed
	return false
}

func (r *GeminiEmbeddingRequest) GetTokenCountMeta() *types.TokenCountMeta {
	var inputTexts []string
	for _, part := range r.Content.Parts {
		if part.Text != "" {
			inputTexts = append(inputTexts, part.Text)
		}
	}
	inputText := strings.Join(inputTexts, "\n")
	return &types.TokenCountMeta{
		CombineText: inputText,
	}
}

func (r *GeminiEmbeddingRequest) SetModelName(modelName string) {
	if modelName != "" {
		r.Model = modelName
	}
}

type GeminiBatchEmbeddingRequest struct {
	Requests []*GeminiEmbeddingRequest `json:"requests"`
}

func (r *GeminiBatchEmbeddingRequest) IsStream(c *http.Request) bool {
	// Gemini batch embedding requests are not streamed
	return false
}

func (r *GeminiBatchEmbeddingRequest) GetTokenCountMeta() *types.TokenCountMeta {
	var inputTexts []string
	for _, request := range r.Requests {
		meta := request.GetTokenCountMeta()
		if meta != nil && meta.CombineText != "" {
			inputTexts = append(inputTexts, meta.CombineText)
		}
	}
	inputText := strings.Join(inputTexts, "\n")
	return &types.TokenCountMeta{
		CombineText: inputText,
	}
}

func (r *GeminiBatchEmbeddingRequest) SetModelName(modelName string) {
	if modelName != "" {
		for _, req := range r.Requests {
			req.SetModelName(modelName)
		}
	}
}

type GeminiEmbeddingResponse struct {
	Embedding     ContentEmbedding              `json:"embedding"`
	UsageMetadata *GeminiEmbeddingUsageMetadata `json:"usageMetadata,omitempty"`
}

type GeminiBatchEmbeddingResponse struct {
	Embeddings    []*ContentEmbedding           `json:"embeddings"`
	UsageMetadata *GeminiEmbeddingUsageMetadata `json:"usageMetadata,omitempty"`
}

type GeminiEmbeddingUsageMetadata struct {
	PromptTokenCount   int                         `json:"promptTokenCount"`
	PromptTokenDetails []GeminiPromptTokensDetails `json:"promptTokenDetails,omitempty"`
}

func (m *GeminiEmbeddingUsageMetadata) GeminiUsageMetadata() *GeminiUsageMetadata {
	if m == nil || m.PromptTokenCount <= 0 {
		return nil
	}
	return &GeminiUsageMetadata{
		PromptTokenCount:    m.PromptTokenCount,
		TotalTokenCount:     m.PromptTokenCount,
		PromptTokensDetails: m.PromptTokenDetails,
	}
}

type ContentEmbedding struct {
	Values []float64 `json:"values"`
}
