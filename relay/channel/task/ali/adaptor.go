package ali

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
)

// ============================
// Request / Response structures
// ============================

// AliVideoRequest 阿里通义万相视频生成请求
type AliVideoRequest struct {
	Model      string              `json:"model"`
	Input      AliVideoInput       `json:"input"`
	Parameters *AliVideoParameters `json:"parameters,omitempty"`
}

// AliVideoMedia describes Wan2.7 image-to-video media inputs.
type AliVideoMedia struct {
	Type           string `json:"type"`
	URL            string `json:"url"`
	ReferenceVoice string `json:"reference_voice,omitempty"` // 音色参考（wan2.7，wav/mp3，1-10s）
}

// AliVideoInput 视频输入参数
type AliVideoInput struct {
	Prompt         string          `json:"prompt,omitempty"`          // 文本提示词
	ImgURL         string          `json:"img_url,omitempty"`         // 首帧图像URL或Base64（图生视频）
	FirstFrameURL  string          `json:"first_frame_url,omitempty"` // 首帧图片URL（首尾帧生视频）
	LastFrameURL   string          `json:"last_frame_url,omitempty"`  // 尾帧图片URL（首尾帧生视频）
	AudioURL       string          `json:"audio_url,omitempty"`       // 音频URL（wan2.5支持）
	Media          []AliVideoMedia `json:"media,omitempty"`           // 媒体列表（wan2.7-i2v新协议）
	NegativePrompt string          `json:"negative_prompt,omitempty"` // 反向提示词
	Template       string          `json:"template,omitempty"`        // 视频特效模板
}

// AliVideoParameters 视频参数
type AliVideoParameters struct {
	ReferenceTaskType string `json:"reference_task_type,omitempty"`
	ReturnLastFrame   *bool  `json:"return_last_frame,omitempty"`
	OutputFormat      string `json:"output_format,omitempty"`
	Resolution        string `json:"resolution,omitempty"`    // 分辨率: 480P/720P/1080P（图生视频、首尾帧生视频）
	Size              string `json:"size,omitempty"`          // 尺寸: 如 "832*480"（文生视频）
	Ratio             string `json:"ratio,omitempty"`         // 画面比例: "16:9"/"9:16"/"1:1"/"4:3"/"3:4"（wan2.7）
	Duration          int    `json:"duration,omitempty"`      // 时长: 3-10秒
	PromptExtend      *bool  `json:"prompt_extend,omitempty"` // 是否开启prompt智能改写
	Watermark         *bool  `json:"watermark,omitempty"`     // 是否添加水印（必须用指针：bool+omitempty 会丢弃 false）
	Audio             *bool  `json:"audio,omitempty"`         // 是否添加音频（wan2.5）
	Seed              *int   `json:"seed,omitempty"`          // 随机数种子（必须用指针：int+omitempty 会丢弃 0）
	ShotType          string `json:"shot_type,omitempty"`     // 镜头类型: "single"（图生视频）、"double"（首尾帧生视频）
}

// AliVideoResponse 阿里通义万相响应
type AliVideoResponse struct {
	Output    AliVideoOutput `json:"output"`
	RequestID string         `json:"request_id"`
	Code      string         `json:"code,omitempty"`
	Message   string         `json:"message,omitempty"`
	Usage     *AliUsage      `json:"usage,omitempty"`
}

// AliVideoOutput 输出信息
type AliVideoOutput struct {
	TaskID        string `json:"task_id"`
	TaskStatus    string `json:"task_status"`
	SubmitTime    string `json:"submit_time,omitempty"`
	ScheduledTime string `json:"scheduled_time,omitempty"`
	EndTime       string `json:"end_time,omitempty"`
	OrigPrompt    string `json:"orig_prompt,omitempty"`
	ActualPrompt  string `json:"actual_prompt,omitempty"`
	VideoURL      string `json:"video_url,omitempty"`
	Code          string `json:"code,omitempty"`
	Message       string `json:"message,omitempty"`
}

// AliUsage 使用统计
type AliUsage struct {
	Duration            dto.StringValue   `json:"duration,omitempty"`
	InputVideoDuration  common.RawMessage `json:"input_video_duration,omitempty"`
	OutputVideoDuration common.RawMessage `json:"output_video_duration,omitempty"`
	VideoCount          dto.IntValue      `json:"video_count,omitempty"`
	SR                  dto.IntValue      `json:"SR,omitempty"`
}

type AliMetadata struct {
	// Input 相关
	AudioURL       string          `json:"audio_url,omitempty"`       // 音频URL
	ImgURL         string          `json:"img_url,omitempty"`         // 图片URL（图生视频）
	FirstFrameURL  string          `json:"first_frame_url,omitempty"` // 首帧图片URL（首尾帧生视频）
	LastFrameURL   string          `json:"last_frame_url,omitempty"`  // 尾帧图片URL（首尾帧生视频）
	Media          []AliVideoMedia `json:"media,omitempty"`           // 媒体列表（wan2.7-i2v新协议）
	NegativePrompt string          `json:"negative_prompt,omitempty"` // 反向提示词
	Template       string          `json:"template,omitempty"`        // 视频特效模板

	// Parameters 相关
	Resolution   *string `json:"resolution,omitempty"`    // 分辨率: 480P/720P/1080P
	Size         *string `json:"size,omitempty"`          // 尺寸: 如 "832*480"
	Ratio        *string `json:"ratio,omitempty"`         // 画面比例（wan2.7）
	Duration     *int    `json:"duration,omitempty"`      // 时长
	PromptExtend *bool   `json:"prompt_extend,omitempty"` // 是否开启prompt智能改写
	Watermark    *bool   `json:"watermark,omitempty"`     // 是否添加水印
	Audio        *bool   `json:"audio,omitempty"`         // 是否添加音频
	Seed         *int    `json:"seed,omitempty"`          // 随机数种子
}

// ============================
// Adaptor implementation
// ============================

type TaskAdaptor struct {
	common.TimingScope `json:"-"`
	ChannelType        int
	apiKey             string
	baseURL            string
	aliReq             *AliVideoRequest
	taskcommon.BaseBilling
}

func (a *TaskAdaptor) Init(info *relaycommon.RelayInfo) {
	a.ChannelType = info.ChannelType
	a.baseURL = info.ChannelBaseUrl
	a.apiKey = info.ApiKey
}

func (a *TaskAdaptor) ValidateRequestAndSetAction(c *gin.Context, info *relaycommon.RelayInfo) (taskErr *taskdto.TaskError) {
	// ValidateMultipartDirect 负责解析并将原始 TaskSubmitReq 存入 context
	if taskErr := relaycommon.ValidateMultipartDirect(c, info); taskErr != nil {
		return taskErr
	}
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
	}
	if relaycommon.IsWan3VideoModel(req.Model) {
		aliReq, err := a.convertToAliRequest(info, req)
		if err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		resolution := strings.ToUpper(strings.TrimSpace(aliReq.Parameters.Resolution))
		if !lo.Contains([]string{"480P", "720P", "1080P"}, resolution) {
			return service.TaskErrorWrapperLocal(
				fmt.Errorf("model %s does not support resolution %q", req.Model, aliReq.Parameters.Resolution),
				"invalid_resolution", http.StatusBadRequest)
		}
		duration := aliReq.Parameters.Duration
		if duration != -1 && (duration < 2 || duration > 30) {
			return service.TaskErrorWrapperLocal(
				fmt.Errorf("model %s duration must be -1 or between 2 and 30 seconds", req.Model),
				"invalid_duration", http.StatusBadRequest)
		}
	}
	if relaycommon.IsHappyWanModel(req.Model) {
		if _, err := a.convertToAliRequest(info, req); err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
	}
	return nil
}

var happyWanBeijingEndpoint = regexp.MustCompile(`(?i)^https://[a-z0-9][a-z0-9-]*\.cn-beijing\.maas\.aliyuncs\.com/?$`)

func (a *TaskAdaptor) BuildRequestURL(info *relaycommon.RelayInfo) (string, error) {
	return fmt.Sprintf("%s/api/v1/services/aigc/video-generation/video-synthesis", strings.TrimRight(a.baseURL, "/")), nil
}

// BuildRequestHeader sets required headers for Ali API
func (a *TaskAdaptor) BuildRequestHeader(c *gin.Context, req *http.Request, info *relaycommon.RelayInfo) error {
	req.Header.Set("Authorization", "Bearer "+a.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-DashScope-Async", "enable") // 阿里异步任务必须设置
	return nil
}

func (a *TaskAdaptor) BuildRequestBody(c *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
	taskReq, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil, errors.Wrap(err, "get_task_request_failed")
	}

	aliReq, err := a.convertToAliRequest(info, taskReq)
	if err != nil {
		return nil, errors.Wrap(err, "convert_to_ali_request_failed")
	}
	logger.LogJson(c, "ali video request body", aliReq)

	bodyBytes, err := common.Marshal(aliReq)
	if err != nil {
		return nil, errors.Wrap(err, "marshal_ali_request_failed")
	}
	return bytes.NewReader(bodyBytes), nil
}

var (
	size480p = []string{
		"832*480",
		"480*832",
		"624*624",
	}
	size720p = []string{
		"1280*720",
		"720*1280",
		"960*960",
		"1088*832",
		"832*1088",
	}
	size1080p = []string{
		"1920*1080",
		"1080*1920",
		"1440*1440",
		"1632*1248",
		"1248*1632",
	}
)

func sizeToResolution(size string) (string, error) {
	if lo.Contains(size480p, size) {
		return "480P", nil
	} else if lo.Contains(size720p, size) {
		return "720P", nil
	} else if lo.Contains(size1080p, size) {
		return "1080P", nil
	}
	return "", fmt.Errorf("invalid size: %s", size)
}

// isResolutionRatioModel: 是否使用 resolution+ratio+media 协议。
func isResolutionRatioModel(model string) bool {
	return relaycommon.IsHappyWanModel(model) || relaycommon.IsWan3VideoModel(model) || strings.HasPrefix(model, "wan2.7") || strings.HasPrefix(model, "happyhorse")
}

// isReferenceToVideoModel: 是否为参考生视频（r2v）模型。
// r2v 端点只认 input.media 数组，不认 input.img_url。
func isReferenceToVideoModel(model string) bool {
	return strings.Contains(model, "r2v")
}

// isHappyHorseModel: HappyHorse 系列（其 r2v 接口未提供 prompt_extend 参数）
func isHappyHorseModel(model string) bool {
	return strings.HasPrefix(model, "happyhorse")
}

// aliMediaTypeForRole 把统一 role 映射为阿里 media.type。
// 返回 false 表示该 role 阿里不支持（由统一层的能力校验拦截，此处兜底）。
func aliMediaTypeForRole(role string) (string, bool) {
	switch role {
	case relaycommon.RefRoleFirstFrame:
		return "first_frame", true
	case relaycommon.RefRoleLastFrame:
		return "last_frame", true
	case relaycommon.RefRoleReferenceImage:
		return "reference_image", true
	case relaycommon.RefRoleReferenceVideo:
		return "reference_video", true
	case relaycommon.RefRoleReferenceAudio:
		return "reference_audio", true
	default:
		return "", false
	}
}

// lookupAliRatios 按模型名查倍率表，支持带日期后缀的快照版模型名。
//
// 阿里的部分模型有 "<base>-<yyyy-MM-dd>" 形式的快照版（如
// wan2.7-r2v-2026-06-12），它们与基础版计价一致。精确匹配失败时退化为
// 最长前缀匹配，避免快照版静默按 1 倍率计费（1080P 会被当成 720P 收费）。
func lookupAliRatios(table map[string]map[string]float64, model string) (map[string]float64, bool) {
	if r, ok := table[model]; ok {
		return r, true
	}
	bestKey := ""
	for key := range table {
		if !strings.HasPrefix(model, key) {
			continue
		}
		// 只接受在分隔符处截断的前缀，避免 "wan2.7-r2v" 误匹配 "wan2.7-r2vx"
		rest := model[len(key):]
		if rest != "" && rest[0] != '-' {
			continue
		}
		if len(key) > len(bestKey) {
			bestKey = key
		}
	}
	if bestKey == "" {
		return nil, false
	}
	return table[bestKey], true
}

func ProcessAliOtherRatios(aliReq *AliVideoRequest) (map[string]float64, error) {
	otherRatios := make(map[string]float64)
	aliRatios := map[string]map[string]float64{
		"wan3.0-video": {
			"480P":  1,
			"720P":  2,
			"1080P": 4,
		},
		"wan3.0-video-prime": {
			"480P":  1,
			"720P":  2,
			"1080P": 4,
		},
		"wan2.7-r2v": {
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"happyhorse-1.0-r2v": {
			"480P":  1,
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"happyhorse-1.1-r2v": {
			"480P":  1,
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"wan2.6-i2v": {
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"wan2.5-t2v-preview": {
			"480P":  1,
			"720P":  2,
			"1080P": 1 / 0.3,
		},
		"wan2.2-t2v-plus": {
			"480P":  1,
			"1080P": 0.7 / 0.14,
		},
		"wan2.5-i2v-preview": {
			"480P":  1,
			"720P":  2,
			"1080P": 1 / 0.3,
		},
		"wan2.2-i2v-plus": {
			"480P":  1,
			"1080P": 0.7 / 0.14,
		},
		"wan2.2-kf2v-flash": {
			"480P":  1,
			"720P":  2,
			"1080P": 4.8,
		},
		"wan2.2-i2v-flash": {
			"480P": 1,
			"720P": 2,
		},
		"wan2.2-s2v": {
			"480P": 1,
			"720P": 0.9 / 0.5,
		},
		"wan2.7-i2v": {
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"wan2.7-t2v": {
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"happyhorse-1.0-i2v": {
			"720P":  1,
			"1080P": 1 / 0.6,
		},
		"happyhorse-1.0-t2v": {
			"720P":  1,
			"1080P": 1 / 0.6,
		},
	}
	var resolution string

	// size match
	if aliReq.Parameters.Size != "" {
		toResolution, err := sizeToResolution(aliReq.Parameters.Size)
		if err != nil {
			return nil, err
		}
		resolution = toResolution
	} else {
		resolution = strings.ToUpper(aliReq.Parameters.Resolution)
		if !strings.HasSuffix(resolution, "P") {
			resolution = resolution + "P"
		}
	}
	if otherRatio, ok := lookupAliRatios(aliRatios, aliReq.Model); ok {
		if ratio, ok := otherRatio[resolution]; ok {
			otherRatios[fmt.Sprintf("resolution-%s", resolution)] = ratio
		}
	}
	return otherRatios, nil
}

// isMediaProtocolI2VModel: 需要用 input.media 承载素材的模型（wan2.7 / happyhorse 的 i2v 与 r2v）。
// 这些模型不再接受 img_url / first_frame_url / last_frame_url 等旧字段；
// r2v 端点更是完全不认 img_url，只认 media 数组。t2v 无素材，不走该协议。
func isMediaProtocolI2VModel(model string) bool {
	return relaycommon.IsHappyWanModel(model) || relaycommon.IsWan3VideoModel(model) || isResolutionRatioModel(model) &&
		(strings.Contains(model, "i2v") || isReferenceToVideoModel(model))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstTaskImage(req relaycommon.TaskSubmitReq) string {
	if image := strings.TrimSpace(req.Image); image != "" {
		return image
	}
	for _, image := range req.Images {
		if trimmed := strings.TrimSpace(image); trimmed != "" {
			return trimmed
		}
	}
	if inputReference := strings.TrimSpace(req.InputReference); inputReference != "" {
		return inputReference
	}
	return ""
}

func secondTaskImage(req relaycommon.TaskSubmitReq) string {
	nonEmptyImages := 0
	for _, image := range req.Images {
		trimmed := strings.TrimSpace(image)
		if trimmed == "" {
			continue
		}
		nonEmptyImages++
		if nonEmptyImages == 2 {
			return trimmed
		}
	}
	return ""
}

// normalizeMediaProtocolInput 把首帧/尾帧/驱动音频统一收敛到 input.media，
// 并清掉这些模型不再接受的旧字段。metadata 里显式给出的 input.media 优先，
// 其次是 metadata 的 img_url / first_frame_url / last_frame_url，最后才回退到
// 顶层的 image / images / input_reference。
func normalizeMediaProtocolInput(aliReq *AliVideoRequest, req relaycommon.TaskSubmitReq) error {
	if !isMediaProtocolI2VModel(aliReq.Model) {
		return nil
	}

	if len(aliReq.Input.Media) == 0 {
		// 显式 references 优先：按角色映射为 media，顺序与 references 严格一致
		// （提示词里的“图1/视频1”依赖该顺序）。
		for _, ref := range req.References {
			mediaType, ok := aliMediaTypeForRole(ref.Role)
			if !ok || ref.URL == "" {
				continue
			}
			aliReq.Input.Media = append(aliReq.Input.Media, AliVideoMedia{
				Type:           mediaType,
				URL:            ref.URL,
				ReferenceVoice: ref.VoiceURL,
			})
		}
	}

	if len(aliReq.Input.Media) == 0 {
		firstFrameURL := firstNonEmpty(aliReq.Input.FirstFrameURL, aliReq.Input.ImgURL, firstTaskImage(req))
		lastFrameURL := firstNonEmpty(aliReq.Input.LastFrameURL, secondTaskImage(req))
		audioURL := aliReq.Input.AudioURL

		if firstFrameURL != "" {
			aliReq.Input.Media = append(aliReq.Input.Media, AliVideoMedia{
				Type: "first_frame",
				URL:  firstFrameURL,
			})
		}
		if lastFrameURL != "" {
			aliReq.Input.Media = append(aliReq.Input.Media, AliVideoMedia{
				Type: "last_frame",
				URL:  lastFrameURL,
			})
		}
		if audioURL != "" {
			aliReq.Input.Media = append(aliReq.Input.Media, AliVideoMedia{
				Type: lo.Ternary(relaycommon.IsHappyWanModel(aliReq.Model), "reference_audio", "driving_audio"),
				URL:  audioURL,
			})
		}
	}

	if len(aliReq.Input.Media) == 0 && !relaycommon.IsWan3VideoModel(aliReq.Model) && !relaycommon.IsHappyWanModel(aliReq.Model) {
		return fmt.Errorf("%s requires image, images, input_reference, or input.media", aliReq.Model)
	}

	// 这些模型只认 input.media，旧字段一并清掉，避免透传到上游。
	aliReq.Input.ImgURL = ""
	aliReq.Input.FirstFrameURL = ""
	aliReq.Input.LastFrameURL = ""
	aliReq.Input.AudioURL = ""
	return nil
}

func (a *TaskAdaptor) convertToAliRequest(info *relaycommon.RelayInfo, req relaycommon.TaskSubmitReq) (*AliVideoRequest, error) {
	happyWan := relaycommon.IsHappyWanModel(req.Model)
	if happyWan && !happyWanBeijingEndpoint.MatchString(a.baseURL) {
		return nil, fmt.Errorf("HappyWan requires a Beijing workspace endpoint")
	}
	if happyWan {
		for _, ref := range req.References {
			expectedType := map[string]string{"first_frame": "image", "last_frame": "image", "reference_image": "image", "reference_video": "video", "reference_audio": "audio"}[ref.Role]
			if expectedType == "" || (ref.Type != "" && ref.Type != expectedType) || strings.TrimSpace(ref.URL) == "" {
				return nil, fmt.Errorf("invalid reference type, role or URL")
			}
		}
	}
	aliReq := &AliVideoRequest{
		Model: req.Model,
		Input: AliVideoInput{
			Prompt:         req.Prompt,
			ImgURL:         firstTaskImage(req),
			NegativePrompt: req.NegativePrompt,
		},
		Parameters: &AliVideoParameters{
			Watermark: lo.ToPtr(false), // 默认不打水印
		},
	}
	// HappyHorse 的 r2v 接口未提供 prompt_extend 参数，传了会触发 InvalidParameter。
	if !isHappyHorseModel(req.Model) && !happyWan {
		aliReq.Parameters.PromptExtend = lo.ToPtr(true) // 默认开启智能改写
	}
	if happyWan {
		aliReq.Parameters.Watermark = nil
		aliReq.Parameters.Ratio = "adaptive"
		aliReq.Parameters.Audio = req.GenerateAudio
		aliReq.Parameters.ReferenceTaskType = "auto"
	}

	// wan2.7 / happyhorse 使用 resolution + ratio 新协议
	isResolutionRatioProto := isResolutionRatioModel(req.Model)

	// 统一的 resolution / aspect_ratio 优先于 size
	if req.Resolution != "" {
		resolution := strings.ToUpper(strings.TrimSpace(req.Resolution))
		if !strings.HasSuffix(resolution, "P") && !strings.Contains(resolution, "*") {
			resolution = resolution + "P"
		}
		aliReq.Parameters.Resolution = resolution
	}
	if req.AspectRatio != "" {
		aliReq.Parameters.Ratio = req.AspectRatio
	}

	// 处理分辨率映射
	if req.Size != "" && aliReq.Parameters.Resolution == "" && aliReq.Parameters.Size == "" {
		if isResolutionRatioProto {
			// 新协议不使用 size，只支持 resolution（如 "720P"/"1080P"）
			resolution := strings.ToUpper(req.Size)
			if !strings.HasSuffix(resolution, "P") {
				resolution = resolution + "P"
			}
			aliReq.Parameters.Resolution = resolution
		} else {
			// text to video size must be contained *
			if strings.Contains(req.Model, "t2v") && !strings.Contains(req.Size, "*") {
				return nil, fmt.Errorf("invalid size: %s, example: %s", req.Size, "1920*1080")
			}
			if strings.Contains(req.Size, "*") {
				aliReq.Parameters.Size = req.Size
			} else {
				resolution := strings.ToUpper(req.Size)
				// 支持 480p, 720p, 1080p 或 480P, 720P, 1080P
				if !strings.HasSuffix(resolution, "P") {
					resolution = resolution + "P"
				}
				aliReq.Parameters.Resolution = resolution
			}
		}
	} else if aliReq.Parameters.Resolution == "" && aliReq.Parameters.Size == "" {
		// 根据模型设置默认分辨率（仅在既没显式 resolution 也没 size 时）
		if isResolutionRatioProto {
			aliReq.Parameters.Resolution = "1080P"
			// 参考生视频与文生视频都需要 ratio：r2v 无首帧时画面比例无从推断，
			// 缺省按官方默认 16:9（传了 first_frame 时阿里会忽略 ratio）。
			if strings.Contains(req.Model, "t2v") || isReferenceToVideoModel(req.Model) {
				aliReq.Parameters.Ratio = "16:9"
			}
		} else if strings.Contains(req.Model, "t2v") {
			if strings.HasPrefix(req.Model, "wan2.5") {
				aliReq.Parameters.Size = "1920*1080"
			} else if strings.HasPrefix(req.Model, "wan2.2") {
				aliReq.Parameters.Size = "1920*1080"
			} else {
				aliReq.Parameters.Size = "1280*720"
			}
		} else {
			if strings.HasPrefix(req.Model, "wan2.6") {
				aliReq.Parameters.Resolution = "1080P"
			} else if strings.HasPrefix(req.Model, "wan2.5") {
				aliReq.Parameters.Resolution = "1080P"
			} else if strings.HasPrefix(req.Model, "wan2.2-i2v-flash") {
				aliReq.Parameters.Resolution = "720P"
			} else if strings.HasPrefix(req.Model, "wan2.2-i2v-plus") {
				aliReq.Parameters.Resolution = "1080P"
			} else {
				aliReq.Parameters.Resolution = "720P"
			}
		}
	}

	// 处理时长。Wan 3.0 的 -1 表示由模型决定时长，需原样透传。
	if req.Duration > 0 || (req.Duration == -1 && (relaycommon.IsWan3VideoModel(req.Model) || happyWan)) {
		aliReq.Parameters.Duration = req.Duration
	} else if req.Seconds != "" {
		seconds, err := strconv.Atoi(req.Seconds)
		if err != nil {
			return nil, errors.Wrap(err, "convert seconds to int failed")
		} else {
			aliReq.Parameters.Duration = seconds
		}
	}
	if aliReq.Parameters.Duration == 0 {
		if happyWan && req.Seconds != "" {
			return nil, fmt.Errorf("HappyWan duration must be -1 or between 2 and 45")
		}
		aliReq.Parameters.Duration = lo.Ternary(happyWan, -1, 5)
	}

	// 从 metadata 中提取额外参数
	if req.Metadata != nil {
		if metadataBytes, err := common.Marshal(req.Metadata); err == nil {
			err = common.Unmarshal(metadataBytes, aliReq)
			if err != nil {
				return nil, errors.Wrap(err, "unmarshal metadata failed")
			}
			if s, ok := req.Metadata["audio_url"]; ok {
				aliReq.Input.AudioURL = s.(string)
			}
			if v, ok := req.Metadata["img_url"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Input.ImgURL = s
				}
			}
			if v, ok := req.Metadata["first_frame_url"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Input.FirstFrameURL = s
				}
			}
			if v, ok := req.Metadata["last_frame_url"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Input.LastFrameURL = s
				}
			}
			if v, ok := req.Metadata["negative_prompt"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Input.NegativePrompt = s
				}
			}
			if v, ok := req.Metadata["shot_type"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Parameters.ShotType = s
				}
			}
			if v, ok := req.Metadata["prompt_extend"]; ok {
				if s, ok := v.(bool); ok {
					aliReq.Parameters.PromptExtend = &s
				}
			}
			if v, ok := req.Metadata["resolution"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Parameters.Resolution = s
				}
			}
			if v, ok := req.Metadata["ratio"]; ok {
				if s, ok := v.(string); ok && s != "" {
					aliReq.Parameters.Ratio = s
				}
			}
			if v, ok := req.Metadata["seed"]; ok {
				// JSON 数字 unmarshal 到 interface{} 默认是 float64，同时兼容 int / json.Number
				switch n := v.(type) {
				case float64:
					seed := int(n)
					aliReq.Parameters.Seed = &seed
				case int:
					seed := n
					aliReq.Parameters.Seed = &seed
				case int64:
					seed := int(n)
					aliReq.Parameters.Seed = &seed
				}
			}
			if v, ok := req.Metadata["watermark"]; ok {
				if s, ok := v.(bool); ok {
					aliReq.Parameters.Watermark = &s
				}
			}
			if v, ok := req.Metadata["audio"]; ok {
				if s, ok := v.(bool); ok {
					aliReq.Parameters.Audio = &s
				}
			}
		} else {
			return nil, errors.Wrap(err, "marshal metadata failed")
		}
	}

	if aliReq.Model != req.Model {
		return nil, errors.New("can't change model with metadata")
	}

	// wan2.7-i2v / happyhorse-i2v: 收敛到 input.media 协议（需在 metadata 解析之后执行）
	if err := normalizeMediaProtocolInput(aliReq, req); err != nil {
		return nil, err
	}
	if happyWan {
		if aliReq.Parameters.Resolution == "" {
			aliReq.Parameters.Resolution = "1080P"
		}
		if err := validateHappyWanRequest(aliReq); err != nil {
			return nil, err
		}
	}

	// 计费倍率统一由 EstimateBilling 产出（它会再调一次本函数），
	// 这里不写 PriceData：转换函数也在 BuildRequestBody 阶段被调用，
	// 那时价格已经算完，写入只会造成不一致。

	return aliReq, nil
}

func validateHappyWanRequest(req *AliVideoRequest) error {
	params := req.Parameters
	params.Resolution = strings.ToUpper(strings.TrimSpace(params.Resolution))
	if !strings.HasSuffix(params.Resolution, "P") {
		params.Resolution += "P"
	}
	if !lo.Contains([]string{"480P", "720P", "1080P"}, params.Resolution) {
		return fmt.Errorf("invalid HappyWan resolution")
	}
	if params.Duration != -1 && (params.Duration < 2 || params.Duration > 45) {
		return fmt.Errorf("HappyWan duration must be -1 or between 2 and 45")
	}
	if !lo.Contains([]string{"adaptive", "16:9", "9:16", "1:1", "4:3", "3:4", "21:9"}, params.Ratio) {
		return fmt.Errorf("invalid HappyWan ratio")
	}
	if !lo.Contains([]string{"auto", "reference", "edit", "extend"}, params.ReferenceTaskType) {
		return fmt.Errorf("invalid reference_task_type")
	}
	if params.OutputFormat != "" && !lo.Contains([]string{"mp4", "mov"}, params.OutputFormat) {
		return fmt.Errorf("invalid output_format")
	}
	if params.Seed != nil && (*params.Seed < -1 || *params.Seed > 2147483647) {
		return fmt.Errorf("invalid seed")
	}
	limits := map[string]int{"first_frame": 1, "last_frame": 1, "reference_image": 50, "reference_video": 10, "reference_audio": 10}
	counts := make(map[string]int)
	for _, media := range req.Input.Media {
		counts[media.Type]++
		if strings.TrimSpace(media.URL) == "" || counts[media.Type] > limits[media.Type] {
			return fmt.Errorf("invalid HappyWan media type, count or URL")
		}
	}
	references := counts["reference_image"] + counts["reference_video"] + counts["reference_audio"]
	if references > 0 && counts["first_frame"]+counts["last_frame"] > 0 {
		return fmt.Errorf("unsupported HappyWan input.media combination")
	}
	if strings.TrimSpace(req.Input.Prompt) == "" && len(req.Input.Media) == 0 {
		return fmt.Errorf("HappyWan requires prompt or input.media")
	}
	if references == 0 && params.ReferenceTaskType != "auto" {
		return fmt.Errorf("text and frame generation require reference_task_type auto")
	}
	if params.ReferenceTaskType == "edit" || params.ReferenceTaskType == "extend" {
		if counts["reference_video"] == 0 || params.Ratio != "adaptive" {
			return fmt.Errorf("video editing and extension require reference_video and adaptive ratio")
		}
		if params.ReferenceTaskType == "edit" && params.Duration != -1 {
			return fmt.Errorf("video editing requires duration -1")
		}
		if params.ReferenceTaskType == "extend" && counts["reference_image"]+counts["reference_audio"] > 0 {
			return fmt.Errorf("video extension only supports reference_video")
		}
	}
	return nil
}

func happyWanReservedSeconds(req *AliVideoRequest) (input, output int) {
	seconds := req.Parameters.Duration
	if seconds == -1 {
		seconds = 45
	}
	for _, media := range req.Input.Media {
		if media.Type == "reference_video" {
			return 45, seconds
		}
	}
	return 0, seconds
}

func (a *TaskAdaptor) ExtractUsageFacts(c *gin.Context, info *relaycommon.RelayInfo) map[string]any {
	facts, _ := a.ExtractUsageFactsValidated(c, info)
	return facts
}

func (a *TaskAdaptor) ExtractUsageFactsValidated(c *gin.Context, info *relaycommon.RelayInfo) (map[string]any, error) {
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil, err
	}
	if !relaycommon.IsHappyWanModel(req.Model) {
		return nil, fmt.Errorf("model %s has no native task usage meter", req.Model)
	}
	body, err := a.convertToAliRequest(info, req)
	if err != nil {
		return nil, err
	}
	input, output := happyWanReservedSeconds(body)
	return map[string]any{"seconds": float64(input + output), "input_seconds": float64(input), "output_seconds": float64(output), "resolution": body.Parameters.Resolution}, nil
}

// EstimateBilling 根据用户请求参数计算 OtherRatios（时长、分辨率等）。
// 在 ValidateRequestAndSetAction 之后、价格计算之前调用。
func (a *TaskAdaptor) EstimateBilling(c *gin.Context, info *relaycommon.RelayInfo) map[string]float64 {
	taskReq, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil
	}

	aliReq, err := a.convertToAliRequest(info, taskReq)
	if err != nil {
		return nil
	}

	// metadata can override Duration past standard request validation;
	// cap it because it is used as a billing multiplier.
	duration := aliReq.Parameters.Duration
	if relaycommon.IsHappyWanModel(aliReq.Model) {
		input, output := happyWanReservedSeconds(aliReq)
		duration = input + output
	}
	if duration == -1 && relaycommon.IsWan3VideoModel(aliReq.Model) {
		duration = 30 // 智能时长按最大可能时长预扣，完成后按 usage.duration 退补。
	}
	otherRatios := map[string]float64{
		"seconds": float64(min(duration, relaycommon.MaxTaskDurationSeconds)),
	}
	ratios, err := ProcessAliOtherRatios(aliReq)
	if err != nil {
		return otherRatios
	}
	for k, v := range ratios {
		otherRatios[k] = v
	}
	return otherRatios
}

// DoRequest delegates to common helper
func (a *TaskAdaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (*http.Response, error) {
	return channel.DoTaskApiRequest(a, c, info, requestBody)
}

// DoResponse handles upstream response
func (a *TaskAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (taskID string, taskData []byte, taskErr *taskdto.TaskError) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		taskErr = service.TaskErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
		return
	}
	_ = resp.Body.Close()

	// 解析阿里响应
	var aliResp AliVideoResponse
	if err := common.Unmarshal(responseBody, &aliResp); err != nil {
		taskErr = service.TaskErrorWrapper(errors.Wrapf(err, "body: %s", responseBody), "unmarshal_response_body_failed", http.StatusInternalServerError)
		return
	}

	// 检查错误
	if aliResp.Code != "" {
		taskErr = service.TaskErrorWrapper(fmt.Errorf("%s: %s", aliResp.Code, aliResp.Message), "ali_api_error", resp.StatusCode)
		return
	}

	if aliResp.Output.TaskID == "" {
		taskErr = service.TaskErrorWrapper(fmt.Errorf("task_id is empty"), "invalid_response", http.StatusInternalServerError)
		return
	}

	// 转换为 OpenAI 格式响应
	openAIResp := dto.NewOpenAIVideo()
	//openAIResp.ID = aliResp.Output.TaskID
	//openAIResp.TaskID = aliResp.Output.TaskID
	openAIResp.ID = info.PublicTaskID
	openAIResp.TaskID = info.PublicTaskID
	openAIResp.Model = c.GetString("model")
	if openAIResp.Model == "" && info != nil {
		openAIResp.Model = info.OriginModelName
	}
	openAIResp.Status = convertAliStatus(aliResp.Output.TaskStatus)
	openAIResp.CreatedAt = common.GetTimestamp()

	// 返回 OpenAI 格式
	c.JSON(http.StatusOK, openAIResp)

	return aliResp.Output.TaskID, responseBody, nil
}

// FetchTask 查询任务状态
func (a *TaskAdaptor) FetchTask(baseUrl, key string, body map[string]any, proxy string) (*http.Response, error) {
	if modelName, _ := body["model"].(string); relaycommon.IsHappyWanModel(modelName) && !happyWanBeijingEndpoint.MatchString(baseUrl) {
		return nil, fmt.Errorf("HappyWan requires a Beijing workspace endpoint")
	}
	taskID, ok := body["task_id"].(string)
	if !ok {
		return nil, fmt.Errorf("invalid task_id")
	}

	uri := fmt.Sprintf("%s/api/v1/tasks/%s", strings.TrimRight(baseUrl, "/"), taskID)

	req, err := http.NewRequest(http.MethodGet, uri, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+key)

	client, err := service.GetHttpClientWithProxy(proxy)
	if err != nil {
		return nil, fmt.Errorf("new proxy http client failed: %w", err)
	}
	return common.DoTimedHTTP(common.OutboundTimingContext(a.RequestTimingContext(), "task_query_http"), client, req, "task_query", true)
}

func (a *TaskAdaptor) GetModelList() []string {
	return ModelList
}

func (a *TaskAdaptor) GetChannelName() string {
	return ChannelName
}

// ParseTaskResult 解析任务结果
func (a *TaskAdaptor) ParseTaskResult(respBody []byte) (*relaycommon.TaskInfo, error) {
	var aliResp AliVideoResponse
	if err := common.Unmarshal(respBody, &aliResp); err != nil {
		return nil, errors.Wrap(err, "unmarshal task result failed")
	}

	taskResult := relaycommon.TaskInfo{
		Code: 0,
	}

	// 状态映射
	switch aliResp.Output.TaskStatus {
	case "PENDING":
		taskResult.Status = model.TaskStatusQueued
	case "RUNNING":
		taskResult.Status = model.TaskStatusInProgress
	case "SUCCEEDED":
		taskResult.Status = model.TaskStatusSuccess
		// 阿里直接返回视频URL，不需要额外的代理端点
		taskResult.Url = aliResp.Output.VideoURL
		if aliResp.Usage != nil {
			facts := make(map[string]any)
			if seconds, err := strconv.ParseFloat(string(aliResp.Usage.Duration), 64); err == nil && seconds > 0 && seconds <= 90 {
				taskResult.ActualSeconds = seconds
				facts["seconds"] = seconds
			}
			var input, output *float64
			if common.Unmarshal(aliResp.Usage.InputVideoDuration, &input) == nil &&
				common.Unmarshal(aliResp.Usage.OutputVideoDuration, &output) == nil &&
				input != nil && output != nil && *input >= 0 && *input <= 45 && *output > 0 && *output <= 45 {
				total, err := strconv.ParseFloat(string(aliResp.Usage.Duration), 64)
				if aliResp.Usage.Duration == "" || (err == nil && math.Abs(total-*input-*output) <= 0.001) {
					facts["input_seconds"] = *input
					facts["output_seconds"] = *output
					facts["seconds"] = *input + *output
					taskResult.ActualSeconds = *input + *output
				}
			}
			if aliResp.Usage.SR > 0 {
				taskResult.ActualResolution = fmt.Sprintf("%dP", aliResp.Usage.SR)
				if lo.Contains([]string{"480P", "720P", "1080P"}, taskResult.ActualResolution) {
					facts["resolution"] = taskResult.ActualResolution
				}
			}
			taskResult.UsageFacts = facts
		}
	case "FAILED", "CANCELED", "UNKNOWN":
		taskResult.Status = model.TaskStatusFailure
		if aliResp.Message != "" {
			taskResult.Reason = aliResp.Message
		} else if aliResp.Output.Message != "" {
			taskResult.Reason = fmt.Sprintf("task failed, code: %s , message: %s", aliResp.Output.Code, aliResp.Output.Message)
		} else {
			taskResult.Reason = "task failed"
		}
	default:
		taskResult.Status = model.TaskStatusQueued
	}

	return &taskResult, nil
}

// AdjustBillingOnComplete uses Wan 3.0's reported output duration to settle
// intelligent-duration requests and to keep the final charge tied to output seconds.
func (a *TaskAdaptor) AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int {
	if task == nil || taskResult == nil || taskResult.ActualSeconds <= 0 ||
		task.PrivateData.BillingContext == nil || (!relaycommon.IsWan3VideoModel(task.Properties.UpstreamModelName) && !relaycommon.IsHappyWanModel(task.Properties.UpstreamModelName)) {
		return 0
	}

	actualSeconds := min(taskResult.ActualSeconds, 30)
	happyWan := relaycommon.IsHappyWanModel(task.Properties.UpstreamModelName)
	if happyWan {
		if taskResult.ActualSeconds > 90 {
			return 0
		}
		actualSeconds = taskResult.ActualSeconds
	}
	bc := task.PrivateData.BillingContext
	priceData := &hosttypes.PriceData{}
	ratios := make(map[string]float64, len(bc.OtherRatios))
	for key, ratio := range bc.OtherRatios {
		ratios[key] = ratio
	}
	ratios["seconds"] = actualSeconds
	if resolutionRatio, ok := map[string]float64{"480P": 1, "720P": 2, "1080P": 4}[taskResult.ActualResolution]; ok && !happyWan {
		for key := range ratios {
			if strings.HasPrefix(key, "resolution-") {
				delete(ratios, key)
			}
		}
		ratios["resolution-"+taskResult.ActualResolution] = resolutionRatio
	}
	if !priceData.ReplaceOtherRatios(ratios) {
		return 0
	}
	bc.OtherRatios = ratios
	quota, clamp := common.QuotaFromFloatChecked(
		priceData.ApplyOtherRatiosToFloat(bc.ModelPrice * common.QuotaPerUnit * bc.GroupRatio))
	taskResult.QuotaClamp = clamp
	return quota
}

func (a *TaskAdaptor) ConvertToOpenAIVideo(task *model.Task) ([]byte, error) {
	var aliResp AliVideoResponse
	if err := common.Unmarshal(task.Data, &aliResp); err != nil {
		return nil, errors.Wrap(err, "unmarshal ali response failed")
	}

	openAIResp := dto.NewOpenAIVideo()
	openAIResp.ID = task.TaskID
	openAIResp.TaskID = task.TaskID
	openAIResp.Status = convertAliStatus(aliResp.Output.TaskStatus)
	openAIResp.Model = task.Properties.OriginModelName
	openAIResp.SetProgressStr(task.Progress)
	openAIResp.CreatedAt = task.CreatedAt
	openAIResp.CompletedAt = task.UpdatedAt

	// 设置视频URL（核心字段）
	openAIResp.SetMetadata("url", aliResp.Output.VideoURL)

	// 错误处理
	if aliResp.Code != "" {
		openAIResp.Error = &dto.OpenAIVideoError{
			Code:    aliResp.Code,
			Message: aliResp.Message,
		}
	} else if aliResp.Output.Code != "" {
		openAIResp.Error = &dto.OpenAIVideoError{
			Code:    aliResp.Output.Code,
			Message: aliResp.Output.Message,
		}
	}

	return common.Marshal(openAIResp)
}

func convertAliStatus(aliStatus string) string {
	switch aliStatus {
	case "PENDING":
		return dto.VideoStatusQueued
	case "RUNNING":
		return dto.VideoStatusInProgress
	case "SUCCEEDED":
		return dto.VideoStatusCompleted
	case "FAILED", "CANCELED", "UNKNOWN":
		return dto.VideoStatusFailed
	default:
		return dto.VideoStatusUnknown
	}
}
