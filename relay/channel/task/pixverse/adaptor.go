package pixverse

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type TaskAdaptor struct {
	common.TimingScope `json:"-"`
	taskcommon.BaseBilling
	baseURL    string
	generation *generationRequest
}

func (a *TaskAdaptor) Init(info *relaycommon.RelayInfo) {
	a.baseURL = strings.TrimRight(info.ChannelBaseUrl, "/")
}

func (a *TaskAdaptor) ValidateRequestAndSetAction(c *gin.Context, info *relaycommon.RelayInfo) *hostdto.TaskError {
	modelName := cmp.Or(info.UpstreamModelName, info.OriginModelName)
	a.generation = nil
	switch modelName {
	case "pixverse-v7", "pixverse-v7-t2v", "pixverse-v7-i2v", "pixverse-v7-fusion":
		in, err := decodeVideoInput(c)
		if err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		action, err := in.v7Action(modelName)
		if err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		info.Action = action
		a.generation = &in.generationRequest
		if c.ContentType() == "multipart/form-data" {
			// The host logs structured form fields instead of the multipart body.
			req := relaycommon.TaskSubmitReq{
				Model: info.OriginModelName, Duration: in.Duration, Resolution: in.Quality,
				Images: in.ImagesList, References: in.References, GenerateAudio: in.Audio,
			}
			if in.Prompt != nil {
				req.Prompt = *in.Prompt
			}
			if in.AspectRatio != nil {
				req.AspectRatio = *in.AspectRatio
			}
			c.Set("task_request", req)
		}
		return nil
	default:
		if strings.HasPrefix(modelName, "pixverse-v7") {
			return service.TaskErrorWrapperLocal(errors.New("V7 supports text, image and Fusion generation, but no native first and last frame"), "invalid_model", http.StatusBadRequest)
		}
		return relaycommon.ValidateBasicTaskRequest(c, info, constant.TaskActionGenerate)
	}
}

func (a *TaskAdaptor) BuildRequestURL(info *relaycommon.RelayInfo) (string, error) {
	var operation string
	switch info.Action {
	case constant.TaskActionTextGenerate:
		operation = "text"
	case constant.TaskActionImageGenerate:
		operation = "img"
	case constant.TaskActionReferenceGenerate:
		operation = "fusion"
	case constant.TaskActionFirstTailGenerate: // Legacy models only.
		operation = "transition"
	default:
		return "", fmt.Errorf("unsupported PixVerse action: %s", info.Action)
	}
	return a.baseURL + "/openapi/v2/video/" + operation + "/generate", nil
}

// BuildRequestHeader sets required headers.
func (*TaskAdaptor) BuildRequestHeader(_ *gin.Context, req *http.Request, info *relaycommon.RelayInfo) error {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("API-KEY", info.ApiKey)
	req.Header.Set("Ai-Trace-Id", uuid.NewString())
	return nil
}

func (a *TaskAdaptor) BuildRequestBody(c *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
	if a.generation != nil {
		data, err := common.Marshal(a.generation)
		if err != nil {
			return nil, err
		}
		return bytes.NewReader(data), nil
	}
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil, err
	}
	body, err := a.convertToRequestPayload(info, &req)
	if err != nil {
		return nil, err
	}

	if body.ImgID == 0 && len(body.ImgIDS) == 0 && strings.Contains(info.UpstreamModelName, "t2v") {
		info.Action = constant.TaskActionTextGenerate
	} else if body.ImgID > 0 && strings.Contains(info.UpstreamModelName, "i2v") {
		info.Action = constant.TaskActionImageGenerate
	} else if len(body.ImgIDS) == 2 && strings.Contains(info.UpstreamModelName, "transition") {
		info.Action = constant.TaskActionFirstTailGenerate
	} else {
		return nil, fmt.Errorf("params error for model: %s,image count %v", info.UpstreamModelName, len(body.ImgIDS))
	}
	data, err := common.Marshal(body)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(data), nil
}

// DoRequest delegates to common helper.
func (a *TaskAdaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (*http.Response, error) {
	return channel.DoTaskApiRequest(a, c, info, requestBody)
}

func (a *TaskAdaptor) NonIdempotentSubmit() bool { return a.generation != nil }

func (*TaskAdaptor) ParseResponse(_ *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*channel.TaskSubmitResponse, *hostdto.TaskError) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "read_response_body_failed", http.StatusBadGateway)
	}
	var result ToVideoResponse
	if err := common.Unmarshal(body, &result); err != nil {
		return nil, service.TaskErrorWrapper(err, "unmarshal_response_failed", http.StatusBadGateway)
	}
	if result.ErrCode != 0 {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("PixVerse error %d: %s", result.ErrCode, result.ErrMsg), "task_failed", http.StatusBadRequest)
	}
	if result.Resp.VideoID <= 0 {
		return nil, service.TaskErrorWrapper(errors.New("PixVerse returned no video_id"), "invalid_task_response", http.StatusBadGateway)
	}
	video := dto.NewOpenAIVideo()
	video.ID, video.TaskID = info.PublicTaskID, info.PublicTaskID
	video.CreatedAt = time.Now().Unix()
	video.Model = info.OriginModelName
	return &channel.TaskSubmitResponse{
		UpstreamTaskID: strconv.FormatInt(result.Resp.VideoID, 10),
		TaskData:       body,
		ClientResponse: video,
	}, nil
}

func (a *TaskAdaptor) FetchTask(baseURL, key string, task *model.Task, proxy string) (*http.Response, error) {
	id := task.GetUpstreamTaskID()
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return nil, errors.New("invalid PixVerse video_id")
	}
	url := strings.TrimRight(baseURL, "/") + "/openapi/v2/video/result/" + id
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("API-KEY", key)
	req.Header.Set("Ai-Trace-Id", uuid.NewString())
	client, err := service.GetHttpClientWithProxy(proxy)
	if err != nil {
		return nil, err
	}
	return common.DoTimedHTTP(common.OutboundTimingContext(a.RequestTimingContext(), "task_query"), client, req, "task_query", true)
}

func (*TaskAdaptor) GetModelList() []string {
	return []string{
		"pixverse-v7", "pixverse-v7-t2v", "pixverse-v7-i2v", "pixverse-v7-fusion",
		"pixverse-v5.5-t2v", "pixverse-v5.5-i2v", "pixverse-v5.5-transition",
	}
}

func (a *TaskAdaptor) GetChannelName() string {
	return "pixverse"
}

// Only legacy models require an upload before video generation.
func uploadFile(info *relaycommon.RelayInfo, imageUrl string) (int64, error) {
	//https://app-api.pixverse.ai/openapi/v2/image/upload
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := writer.WriteField("image_url", imageUrl); err != nil {
		return 0, err
	}
	// curl example shows image=@"", simulating empty file
	if _, err := writer.CreateFormFile("image", ""); err != nil {
		return 0, err
	}

	if err := writer.Close(); err != nil {
		return 0, err
	}

	req, err := http.NewRequest(http.MethodPost, info.ChannelBaseUrl+"/openapi/v2/image/upload", body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("API-KEY", info.ApiKey)
	req.Header.Set("Ai-Trace-Id", uuid.NewString())

	client := &http.Client{}
	resp, err := common.DoTimedHTTP(common.OutboundTimingContext(info.RequestTimingContext(), "file_upload_http"), client, req, "file_upload", false)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}

	var uploadResp UploadResponse
	if err := common.Unmarshal(respBody, &uploadResp); err != nil {
		return 0, err
	}

	if uploadResp.ErrCode != 0 {
		return 0, fmt.Errorf("upload failed: %s", uploadResp.ErrMsg)
	}

	return uploadResp.Resp.ImgID, nil
}

func (a *TaskAdaptor) convertToRequestPayload(info *relaycommon.RelayInfo, req *relaycommon.TaskSubmitReq) (*ToVideoRequest, error) {
	r := ToVideoRequest{
		Prompt: req.Prompt,
	}
	// pixverse-v5.5-t2v
	// pixverse-v5.5-i2v
	// pixverse-v5.5-transition
	_, versionAndMode, _ := strings.Cut(info.UpstreamModelName, "-")
	version, _, ok := strings.Cut(versionAndMode, "-")
	if !ok || version == "" || version == "v7" {
		return nil, fmt.Errorf("invalid legacy PixVerse model: %s", info.UpstreamModelName)
	}

	seconds := common.String2Int(req.Seconds)
	if seconds <= 0 {
		seconds = 4
	}
	if req.Duration > 0 {
		seconds = req.Duration
	}
	r.Duration = int64(seconds)

	imgIDs := make([]int64, 0, len(req.Images))
	for _, imgUrl := range req.Images {
		imgID, err := uploadFile(info, imgUrl)
		if err != nil {
			return nil, fmt.Errorf("upload image failed: %w", err)
		}
		imgIDs = append(imgIDs, imgID)
	}
	if len(imgIDs) == 1 {
		r.ImgID = imgIDs[0]
	} else {
		r.ImgIDS = imgIDs
	}

	if err := taskcommon.UnmarshalMetadata(req.Metadata, &r); err != nil {
		return nil, err
	}
	r.Model = version
	return &r, nil
}

func (*TaskAdaptor) ParseTaskResult(task *model.Task, response *http.Response, body []byte) (*relaycommon.TaskInfo, error) {
	if response != nil && response.StatusCode/100 != 2 {
		return nil, fmt.Errorf("PixVerse query returned HTTP %d", response.StatusCode)
	}
	var result VideoTaskResult
	if err := common.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("invalid PixVerse response: %w", err)
	}
	if result.ErrCode != 0 {
		return nil, fmt.Errorf("PixVerse query error %d: %s", result.ErrCode, result.ErrMsg)
	}
	video := result.Resp
	id := task.GetUpstreamTaskID()
	if video.ID != 0 && strconv.FormatInt(video.ID, 10) != id {
		return nil, errors.New("PixVerse returned a different video ID")
	}
	info := &relaycommon.TaskInfo{TaskID: id}
	switch video.Status {
	case VideoStatusGenerationSuccessful:
		if strings.TrimSpace(video.URL) == "" {
			return nil, errors.New("PixVerse completed without a video URL")
		}
		info.Status, info.Url = model.TaskStatusSuccess, video.URL
		modelName := cmp.Or(task.Properties.UpstreamModelName, task.Properties.OriginModelName)
		if !strings.HasPrefix(modelName, "pixverse-v7") {
			info.CompletionTokens, info.TotalTokens = video.Credits, video.Credits
			break
		}
		bc := task.PrivateData.BillingContext
		if bc == nil || bc.TieredSnapshot == nil {
			break
		}
		// The input is already rounded once across all reference clips. Never
		// count duration a second time or substitute credits for seconds.
		reserved, _ := bc.TieredSnapshot.UsageFacts["input_seconds"].(float64)
		input := video.InputVideoDuration
		output := cmp.Or(video.OutputVideoDuration, video.Duration)
		if input == nil && reserved == 0 {
			input = new(0)
		}
		if input == nil || *input < 0 || *input > maxReferenceSeconds ||
			(reserved > 0 && *input < minVideoSeconds) || (reserved == 0 && *input != 0) ||
			output == nil || *output < minVideoSeconds || *output > maxOutputSeconds ||
			(video.Duration != nil && *output != *video.Duration) {
			info.BillingPending = true
			break
		}
		info.UsageFacts = map[string]any{"input_seconds": float64(*input), "output_seconds": float64(*output)}
	case VideoStatusGenerating:
		info.Status = model.TaskStatusInProgress
		info.Progress = taskcommon.ProgressInProgress
	case VideoStatusDeleted:
		info.Status, info.Reason = model.TaskStatusFailure, "PixVerse video deleted"
	case VideoStatusContentsModerationFailed:
		info.Status, info.Reason = model.TaskStatusFailure, "PixVerse content moderation failed"
	case VideoStatusGenerationFailed:
		info.Status, info.Reason = model.TaskStatusFailure, "PixVerse video generation failed"
	default:
		return nil, fmt.Errorf("unknown PixVerse status: %d", video.Status)
	}
	if info.Status == model.TaskStatusFailure && result.ErrMsg != "" && !strings.EqualFold(result.ErrMsg, "success") {
		info.Reason = result.ErrMsg
	}
	return info, nil
}

func (*TaskAdaptor) ConvertToOpenAIVideo(task *model.Task) ([]byte, error) {
	var result VideoTaskResult
	if len(task.Data) > 0 {
		if err := common.Unmarshal(task.Data, &result); err != nil {
			return nil, fmt.Errorf("invalid PixVerse task data: %w", err)
		}
	}
	video := dto.NewOpenAIVideo()
	video.ID, video.TaskID = task.TaskID, task.TaskID
	video.Model = task.Properties.OriginModelName
	video.Status = task.Status.ToVideoStatus()
	video.SetProgressStr(task.Progress)
	video.CreatedAt, video.CompletedAt = task.SubmitTime, task.FinishTime
	if task.Status == model.TaskStatusFailure {
		video.Error = &dto.OpenAIVideoError{
			Message: cmp.Or(task.FailReason, result.ErrMsg, "PixVerse video generation failed"),
			Code:    strconv.Itoa(result.Resp.Status),
		}
	}
	if task.Status == model.TaskStatusSuccess {
		video.VideoUrl = cmp.Or(taskcommon.ExternalResultURL(task), result.Resp.URL)
		video.Url = video.VideoUrl
		video.SetMetadata("url", video.VideoUrl)
		if seconds := cmp.Or(result.Resp.OutputVideoDuration, result.Resp.Duration); seconds != nil && *seconds > 0 {
			video.Seconds = strconv.Itoa(*seconds)
		}
		if w, h := result.Resp.OutputWidth, result.Resp.OutputHeight; w > 0 && h > 0 {
			video.Size = fmt.Sprintf("%dx%d", w, h)
		}
	}
	return common.Marshal(video)
}
