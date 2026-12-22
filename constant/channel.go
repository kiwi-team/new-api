package constant

const (
	ABotWorldHaloModel = "abot-world-halo"
	ReactorHaloModel   = "reactor/" + ABotWorldHaloModel
	ReactorGenieModel  = "reactor/genie-4"
)

const (
	ChannelTypeUnknown          = 0
	ChannelTypeOpenAI           = 1
	ChannelTypeMidjourney       = 2
	ChannelTypeAzure            = 3
	ChannelTypeOllama           = 4
	ChannelTypeMidjourneyPlus   = 5
	ChannelTypeOpenAIMax        = 6
	ChannelTypeOhMyGPT          = 7
	ChannelTypeCustom           = 8
	ChannelTypeAILS             = 9
	ChannelTypeAIProxy          = 10
	ChannelTypePaLM             = 11
	ChannelTypeAPI2GPT          = 12
	ChannelTypeAIGC2D           = 13
	ChannelTypeAnthropic        = 14
	ChannelTypeBaidu            = 15
	ChannelTypeZhipu            = 16
	ChannelTypeAli              = 17
	ChannelTypeXunfei           = 18
	ChannelType360              = 19
	ChannelTypeOpenRouter       = 20
	ChannelTypeAIProxyLibrary   = 21
	ChannelTypeFastGPT          = 22
	ChannelTypeTencent          = 23
	ChannelTypeGemini           = 24
	ChannelTypeMoonshot         = 25
	ChannelTypeZhipu_v4         = 26
	ChannelTypePerplexity       = 27
	ChannelTypeLingYiWanWu      = 31
	ChannelTypeAws              = 33
	ChannelTypeCohere           = 34
	ChannelTypeMiniMax          = 35
	ChannelTypeSunoAPI          = 36
	ChannelTypeDify             = 37
	ChannelTypeJina             = 38
	ChannelCloudflare           = 39
	ChannelTypeSiliconFlow      = 40
	ChannelTypeVertexAi         = 41
	ChannelTypeMistral          = 42
	ChannelTypeDeepSeek         = 43
	ChannelTypeMokaAI           = 44
	ChannelTypeVolcEngine       = 45
	ChannelTypeBaiduV2          = 46
	ChannelTypeXinference       = 47
	ChannelTypeXai              = 48
	ChannelTypeCoze             = 49
	ChannelTypeKling            = 50
	ChannelTypeSensenova        = 51
	ChannelTypeVisualVolcEngine = 52
	ChannelTypeJimeng           = 53
	ChannelTypeSerper           = 54
	ChannelTypeVidu             = 55
	ChannelTypeSubmodel         = 56
	ChannelTypeDoubaoVideo      = 57
	ChannelTypeSora             = 58
	ChannelTypeElevenLabs       = 59
	ChannelTypeAliDashScope     = 60
	ChannelTypeFAL              = 61
	ChannelTypeReplicate        = 62
	ChannelTypePixverse         = 63
	ChannelTypeLtx              = 64
	ChannelTypeAwsV2            = 65
	ChannelTypeWorldLabs        = 66
	ChannelTypeFALSync          = 67
	ChannelTypeCodex            = 68
	ChannelTypeRunwayML         = 69
	ChannelTypePPIO             = 70
	ChannelTypeHedra            = 71
	ChannelTypeHeyGen           = 72
	ChannelTypeReve             = 73
	ChannelTypeAdvancedCustom   = 74
	ChannelTypeSub2API          = 75
	ChannelTypeNewAPI           = 76
	ChannelTypeMiniMaxVideo     = 77
	ChannelTypeTaskPlugin       = 78
	ChannelTypeVLLM             = 79
	ChannelTypeSGLang           = 80
	ChannelTypeTypeSafe         = 81
	ChannelTypeHappyOyster      = 82
	ChannelTypeReactor          = 83
	ChannelTypeDummy            // this one is only for count, do not add any channel after this

)

// ChannelBaseURLs 保存各渠道类型的内置默认 Base URL。
// 非空值会通过 /api/channel/default_base_urls 下发到前端，作为渠道表单的 API 地址占位提示。
var ChannelBaseURLs = []string{
	"",                                    // 0
	"https://api.openai.com",              // 1
	"https://oa.api2d.net",                // 2
	"",                                    // 3
	"http://localhost:11434",              // 4
	"https://api.openai-sb.com",           // 5
	"https://api.openaimax.com",           // 6
	"https://api.ohmygpt.com",             // 7
	"",                                    // 8
	"https://api.caipacity.com",           // 9
	"https://api.aiproxy.io",              // 10
	"",                                    // 11
	"https://api.api2gpt.com",             // 12
	"https://api.aigc2d.com",              // 13
	"https://api.anthropic.com",           // 14
	"https://aip.baidubce.com",            // 15
	"https://open.bigmodel.cn",            // 16
	"https://dashscope.aliyuncs.com",      // 17
	"",                                    // 18
	"https://api.360.cn",                  // 19
	"https://openrouter.ai/api",           // 20
	"https://api.aiproxy.io",              // 21
	"https://fastgpt.run/api/openapi",     // 22
	"https://hunyuan.tencentcloudapi.com", //23
	"https://generativelanguage.googleapis.com", //24
	"https://api.moonshot.cn",                   //25
	"https://open.bigmodel.cn",                  //26
	"https://api.perplexity.ai",                 //27
	"",                                          //28
	"",                                          //29
	"",                                          //30
	"https://api.lingyiwanwu.com",               //31
	"",                                          //32
	"",                                          //33
	"https://api.cohere.ai",                     //34
	"https://api.minimax.chat",                  //35
	"",                                          //36
	"https://api.dify.ai",                       //37
	"https://api.jina.ai",                       //38
	"https://api.cloudflare.com",                //39
	"https://api.siliconflow.cn",                //40
	"",                                          //41
	"https://api.mistral.ai",                    //42
	"https://api.deepseek.com",                  //43
	"https://api.moka.ai",                       //44
	"https://ark.cn-beijing.volces.com",         //45
	"https://qianfan.baidubce.com",              //46
	"",                                          //47
	"https://api.x.ai",                          //48
	"https://api.coze.cn",                       //49
	"https://api.klingai.com",                   //50
	"https://api.sensenova.cn",                  //51
	"https://visual.volcengineapi.com",          //52
	"",                                          //53
	"https://google.serper.dev",                 //54
	//"https://visual.volcengineapi.com",          //55
	"https://api.vidu.cn",                  //55
	"https://llm.submodel.ai",              //56
	"https://ark.cn-beijing.volces.com",    //57 //豆包视频
	"https://api.openai.com",               //58
	"",                                     //59 // elevenLabs
	"https://dashscope.aliyuncs.com",       //60
	"https://queue.fal.run",                //61
	"https://api.replicate.com",            //62
	"https://app-api.pixverse.ai",          //63
	"https://api.ltx.io",                   //64
	"",                                     //65 awsv2
	"https://api.worldlabs.ai",             //66 worldlabs
	"https://queue.fal.run",                //67 fal_sync
	"https://chatgpt.com",                  // 68 codex
	"https://api.dev.runwayml.com",         // 69 runwayml
	"https://api.ppio.com",                 // 70 ppio
	"https://api.hedra.com/web-app/public", // 71 hedra
	"https://api.heygen.com",               // 72 heygen
	"https://api.reve.com",                 // 73 reve
	"",                                     // 74
	"",                                     // 75
	"",                                     // 76
	"https://api.minimaxi.com",             // 77 minimax video (v2)
	"",                                     // 78 task plugin
	"",                                     // 79 vLLM
	"",                                     // 80 SGLang
	"https://api.typesafe.ai",              // 81 TypeSafe
	"",                                     // 82 HappyOyster (workspace-specific host)
	"https://api.reactor.inc",              // 83
}

func GetChannelBaseURL(channelType int) string {
	if channelType < 0 || channelType >= len(ChannelBaseURLs) {
		return ""
	}
	return ChannelBaseURLs[channelType]
}

var ChannelTypeNames = map[int]string{
	ChannelTypeUnknown:          "Unknown",
	ChannelTypeOpenAI:           "OpenAI",
	ChannelTypeMidjourney:       "Midjourney",
	ChannelTypeAzure:            "Azure",
	ChannelTypeOllama:           "Ollama",
	ChannelTypeMidjourneyPlus:   "MidjourneyPlus",
	ChannelTypeOpenAIMax:        "OpenAIMax",
	ChannelTypeOhMyGPT:          "OhMyGPT",
	ChannelTypeCustom:           "Custom",
	ChannelTypeAILS:             "AILS",
	ChannelTypeAIProxy:          "AIProxy",
	ChannelTypePaLM:             "PaLM",
	ChannelTypeAPI2GPT:          "API2GPT",
	ChannelTypeAIGC2D:           "AIGC2D",
	ChannelTypeAnthropic:        "Anthropic",
	ChannelTypeBaidu:            "Baidu",
	ChannelTypeZhipu:            "Zhipu",
	ChannelTypeAli:              "Ali",
	ChannelTypeXunfei:           "Xunfei",
	ChannelType360:              "360",
	ChannelTypeOpenRouter:       "OpenRouter",
	ChannelTypeAIProxyLibrary:   "AIProxyLibrary",
	ChannelTypeFastGPT:          "FastGPT",
	ChannelTypeTencent:          "Tencent",
	ChannelTypeGemini:           "Gemini",
	ChannelTypeMoonshot:         "Moonshot",
	ChannelTypeZhipu_v4:         "ZhipuV4",
	ChannelTypePerplexity:       "Perplexity",
	ChannelTypeLingYiWanWu:      "LingYiWanWu",
	ChannelTypeAws:              "AWS",
	ChannelTypeCohere:           "Cohere",
	ChannelTypeMiniMax:          "MiniMax",
	ChannelTypeSunoAPI:          "SunoAPI",
	ChannelTypeDify:             "Dify",
	ChannelTypeJina:             "Jina",
	ChannelCloudflare:           "Cloudflare",
	ChannelTypeSiliconFlow:      "SiliconFlow",
	ChannelTypeVertexAi:         "VertexAI",
	ChannelTypeMistral:          "Mistral",
	ChannelTypeDeepSeek:         "DeepSeek",
	ChannelTypeMokaAI:           "MokaAI",
	ChannelTypeVolcEngine:       "VolcEngine",
	ChannelTypeBaiduV2:          "BaiduV2",
	ChannelTypeXinference:       "Xinference",
	ChannelTypeXai:              "xAI",
	ChannelTypeCoze:             "Coze",
	ChannelTypeKling:            "Kling",
	ChannelTypeSensenova:        "Sensenova",
	ChannelTypeVisualVolcEngine: "Visual VolcEngine",
	ChannelTypeSerper:           "Serper",
	ChannelTypeJimeng:           "Jimeng",
	ChannelTypeVidu:             "Vidu",
	ChannelTypeSubmodel:         "Submodel",
	ChannelTypeDoubaoVideo:      "Doubao",
	ChannelTypeSora:             "Sora",
	ChannelTypeElevenLabs:       "ElevenLabs",
	ChannelTypeAliDashScope:     "AliDashScope",
	ChannelTypeFAL:              "Fal",
	ChannelTypeReplicate:        "Replicate",
	ChannelTypePixverse:         "Pixverse",
	ChannelTypeLtx:              "Ltx",
	ChannelTypeAwsV2:            "AWS V2",
	ChannelTypeWorldLabs:        "WorldLabs",
	ChannelTypeFALSync:          "FAL Sync",
	ChannelTypeCodex:            "Codex",
	ChannelTypeRunwayML:         "RunwayML",
	ChannelTypePPIO:             "PPIO",
	ChannelTypeHedra:            "Hedra",
	ChannelTypeHeyGen:           "HeyGen",
	ChannelTypeReve:             "Reve",
	ChannelTypeAdvancedCustom:   "Advanced Custom",
	ChannelTypeSub2API:          "Sub2API",
	ChannelTypeNewAPI:           "New API",
	ChannelTypeMiniMaxVideo:     "MiniMaxVideo",
	ChannelTypeTaskPlugin:       "Task Plugin",
	ChannelTypeVLLM:             "vLLM",
	ChannelTypeSGLang:           "SGLang",
	ChannelTypeTypeSafe:         "TypeSafe",
	ChannelTypeHappyOyster:      "HappyOyster",
	ChannelTypeReactor:          "Reactor",
}

func GetChannelTypeName(channelType int) string {
	if name, ok := ChannelTypeNames[channelType]; ok {
		return name
	}
	return "Unknown"
}

type ChannelSpecialBase struct {
	ClaudeBaseURL string
	OpenAIBaseURL string
}

var ChannelSpecialBases = map[string]ChannelSpecialBase{
	"glm-coding-plan": {
		ClaudeBaseURL: "https://open.bigmodel.cn/api/anthropic",
		OpenAIBaseURL: "https://open.bigmodel.cn/api/coding/paas/v4",
	},
	"glm-coding-plan-international": {
		ClaudeBaseURL: "https://api.z.ai/api/anthropic",
		OpenAIBaseURL: "https://api.z.ai/api/coding/paas/v4",
	},
	"kimi-coding-plan": {
		ClaudeBaseURL: "https://api.kimi.com/coding",
		OpenAIBaseURL: "https://api.kimi.com/coding/v1",
	},
	"doubao-coding-plan": {
		ClaudeBaseURL: "https://ark.cn-beijing.volces.com/api/coding",
		OpenAIBaseURL: "https://ark.cn-beijing.volces.com/api/coding/v3",
	},
}

// IsAdvancedCustomChannel includes named channels backed by route presets.
func IsAdvancedCustomChannel(channelType int) bool {
	switch channelType {
	case ChannelTypeAdvancedCustom, ChannelTypeVLLM, ChannelTypeSGLang:
		return true
	default:
		return false
	}
}
