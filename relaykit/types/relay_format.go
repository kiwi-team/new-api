package types

type RelayFormat string

const (
	RelayFormatOpenAI                    RelayFormat = "openai"
	RelayFormatClaude                                = "claude"
	RelayFormatGemini                                = "gemini"
	RelayFormatOpenAIResponses                       = "openai_responses"
	RelayFormatOpenAIResponsesCompaction             = "openai_responses_compaction"
	RelayFormatOpenAIAlphaSearch                     = "openai_alpha_search"
	RelayFormatDeepSeekTools                         = "deepseek_tools"
	RelayFormatOpenAIAudio                           = "openai_audio"
	RelayFormatOpenAIImage                           = "openai_image"
	RelayFormatOpenAILive                            = "openai_live"
	RelayFormatOpenAIRealtime                        = "openai_realtime"
	RelayFormatRerank                                = "rerank"
	RelayFormatEmbedding                             = "embedding"
	RelayFormatTypeSafe                              = "typesafe"
	RelayFormatOpenAIDecisions                       = "openai_decisions"

	RelayFormatWorld = "world"

	RelayFormatTask    = "task"
	RelayFormatMjProxy = "mj_proxy"
)

func (f RelayFormat) UsesSessionSeconds() bool {
	return f == RelayFormatOpenAILive || f == RelayFormatWorld
}
