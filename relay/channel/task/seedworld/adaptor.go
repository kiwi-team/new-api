// Package seedworld relays Ark's native World and Session APIs. The client
// uses the returned session ID and short-lived credential directly with RTC.
package seedworld

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	Worlds     = "worlds"
	Sessions   = "sessions"
	maxSeconds = 60
	// Ark's estimate for the only supported output, 720p at 24 fps.
	tokensPerSecond = 1280 * 720 * 24 / 1024
)

type Adaptor struct {
	taskcommon.BaseBilling
	common.TimingScope
	world   worldRequest
	session sessionRequest
}

type worldRequest struct {
	Model       string `json:"model"`
	Perspective string `json:"perspective,omitempty"`
	Content     []struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		Role     string `json:"role,omitempty"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
	} `json:"content"`
}

type sessionRequest struct {
	WorldID     string  `json:"world_id"`
	Resolution  *string `json:"resolution,omitempty"`
	MaxDuration *int    `json:"max_duration,omitempty"`
	Watermark   *bool   `json:"watermark,omitempty"`
}

func (r sessionRequest) duration() int {
	if r.MaxDuration == nil {
		return maxSeconds
	}
	return *r.MaxDuration
}

type sessionResponse struct {
	SessionID        string `json:"session_id"`
	ConnectionConfig struct {
		AppID  string `json:"app_id"`
		RoomID string `json:"room_id"`
		UserID string `json:"user_id"`
	} `json:"connection_config"`
	ConnectionToken struct {
		Value     string `json:"value"`
		ExpiresAt int64  `json:"expires_at"`
	} `json:"connection_token"`
	Resolution  string `json:"resolution,omitempty"`
	MaxDuration int    `json:"max_duration,omitempty"`
	Watermark   *bool  `json:"watermark,omitempty"`
}

func (*Adaptor) Init(*relaycommon.RelayInfo)   {}
func (*Adaptor) GetModelList() []string        { return []string{constant.SeedWorldModel} }
func (*Adaptor) GetChannelName() string        { return "volcengine" }
func (*Adaptor) NonIdempotentSubmit() bool     { return true }
func (*Adaptor) PassthroughSubmitErrors() bool { return true }

func apiBase(base string) string {
	if base == "" {
		base = constant.GetChannelBaseURL(constant.ChannelTypeVolcEngine)
	}
	return strings.TrimSuffix(strings.TrimRight(base, "/"), "/api/v3") + constant.SeedWorldPath
}

func resourceURL(base, action string) (string, error) {
	u, err := url.Parse(apiBase(base))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid Seed World endpoint")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return "", errors.New("Seed World requires an HTTPS endpoint")
	}
	return u.String() + "/" + action, nil
}

// AccountID binds a resource to its original Ark account without copying the
// long-lived channel key into each task. Reordering enabled keys is harmless.
func AccountID(base, key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(apiBase(base)+"\x00"+key)))
}

func boundKey(task *model.Task, ch *model.Channel) (string, int, error) {
	if ch.Id != task.ChannelId || ch.Status != common.ChannelStatusEnabled || !constant.IsSeedWorldChannel(ch.Type) {
		return "", 0, errors.New("Seed World channel unavailable")
	}
	lock := model.GetChannelPollingLock(ch.Id)
	lock.Lock()
	defer lock.Unlock()
	for i, key := range ch.GetKeys() {
		if status, ok := ch.ChannelInfo.MultiKeyStatusList[i]; ch.ChannelInfo.IsMultiKey && ok && status != common.ChannelStatusEnabled {
			continue
		}
		if key != "" && AccountID(ch.GetBaseURL(), key) == task.PrivateData.CredentialAccount {
			return key, i, nil
		}
	}
	return "", 0, errors.New("original Seed World account unavailable")
}

func (r *worldRequest) validate() error {
	if r.Model != constant.SeedWorldModel {
		return errors.New("invalid Seed World model")
	}
	if r.Perspective != "" && r.Perspective != "first_person" && r.Perspective != "third_person" {
		return errors.New("invalid perspective")
	}
	if len(r.Content) == 0 || len(r.Content) > 2 {
		return errors.New("content requires text, a first frame, or both")
	}
	var text, image bool
	for _, part := range r.Content {
		switch part.Type {
		case "text":
			if text || strings.TrimSpace(part.Text) == "" || part.ImageURL != nil || part.Role != "" {
				return errors.New("expected a single non-empty text prompt")
			}
			text = true
		case "image_url":
			if image || part.Role != "first_frame" || part.ImageURL == nil || part.Text != "" {
				return errors.New("expected a single first_frame image")
			}
			source := part.ImageURL.URL
			if strings.HasPrefix(source, "data:image/") {
				if _, data, ok := strings.Cut(source, ";base64,"); !ok || data == "" {
					return errors.New("invalid first frame data URL")
				}
			} else if u, err := url.Parse(source); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
				return errors.New("invalid first frame URL")
			}
			image = true
		default:
			return errors.New("unsupported Seed World content type")
		}
	}
	return nil
}

func (a *Adaptor) ValidateRequestAndSetAction(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	if info.OriginModelName != constant.SeedWorldModel || !constant.IsSeedWorldChannel(info.ChannelType) {
		return service.TaskErrorWrapperLocal(errors.New("invalid Seed World channel or model"), "invalid_request", http.StatusBadRequest)
	}
	switch c.Request.URL.Path {
	case constant.SeedWorldPath + "/worlds":
		if err := common.DecodeStrictJsonBody(c.Request.Body, &a.world); err != nil {
			return service.TaskErrorWrapperLocal(errors.New("invalid world request"), "invalid_request", http.StatusBadRequest)
		}
		if err := a.world.validate(); err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		a.world.Model = info.UpstreamModelName
		info.Action = Worlds
	case constant.SeedWorldPath + "/sessions":
		req := &a.session
		if err := common.DecodeStrictJsonBody(c.Request.Body, req); err != nil {
			return service.TaskErrorWrapperLocal(errors.New("invalid session request"), "invalid_request", http.StatusBadRequest)
		}
		// Check the final body again after ingress/attempt transformations.
		tasks, _ := common.GetContextKeyType[[]*model.Task](c, constant.ContextKeyOriginTasks)
		if len(tasks) != 1 || tasks[0].TaskID != req.WorldID || tasks[0].ChannelId != info.ChannelId || tasks[0].Action != Worlds {
			return service.TaskErrorWrapperLocal(errors.New("world not found"), "not_found", http.StatusNotFound)
		}
		if req.Resolution != nil && *req.Resolution != "720p" {
			return service.TaskErrorWrapperLocal(errors.New("resolution must be 720p"), "invalid_request", http.StatusBadRequest)
		}
		if seconds := req.duration(); seconds < 1 || seconds > min(maxSeconds, relaycommon.MaxTaskDurationSeconds) {
			return service.TaskErrorWrapperLocal(errors.New("max_duration must be between 1 and 60 seconds"), "invalid_request", http.StatusBadRequest)
		}
		ch, err := model.CacheGetChannel(info.ChannelId)
		if err != nil {
			return service.TaskErrorWrapperLocal(errors.New("Seed World channel unavailable"), "channel_unavailable", http.StatusServiceUnavailable)
		}
		key, index, err := boundKey(tasks[0], ch)
		if err != nil || AccountID(info.ChannelBaseUrl, key) != tasks[0].PrivateData.CredentialAccount {
			return service.TaskErrorWrapperLocal(errors.New("original Seed World account unavailable"), "channel_unavailable", http.StatusServiceUnavailable)
		}
		info.ApiKey, info.ChannelMultiKeyIndex = key, index
		common.SetContextKey(c, constant.ContextKeyChannelKey, key)
		common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, index)
		info.Action = Sessions
	default:
		return service.TaskErrorWrapperLocal(errors.New("invalid Seed World operation"), "invalid_request", http.StatusBadRequest)
	}
	return nil
}

func (a *Adaptor) ExtractUsageFacts(_ *gin.Context, info *relaycommon.RelayInfo) map[string]any {
	if info.Action == Worlds {
		return map[string]any{"world_creations": 1.0, "total_tokens": 0.0}
	}
	return map[string]any{"world_creations": 0.0, "total_tokens": float64(a.session.duration() * tokensPerSecond)}
}

func (*Adaptor) BuildRequestURL(info *relaycommon.RelayInfo) (string, error) {
	return resourceURL(info.ChannelBaseUrl, info.Action)
}

func (*Adaptor) BuildRequestHeader(_ *gin.Context, req *http.Request, info *relaycommon.RelayInfo) error {
	req.Header.Set("Authorization", "Bearer "+info.ApiKey)
	req.Header.Set("Content-Type", "application/json")
	return nil
}

func (a *Adaptor) BuildRequestBody(_ *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
	var body any = &a.world
	if info.Action == Sessions {
		body = &a.session
	}
	b, err := common.Marshal(body)
	return bytes.NewReader(b), err
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (*http.Response, error) {
	resp, err := channel.DoTaskApiRequest(a, c, info, body)
	if err != nil || resp == nil {
		return resp, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		// Never forward a partially issued credential into the generic error logs.
		defer resp.Body.Close()
		var failed struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if common.DecodeJsonBody(resp.Body, &failed) != nil || failed.Error.Code == "" ||
			strings.Contains(failed.Error.Message, info.ApiKey) || strings.Contains(failed.Error.Code, info.ApiKey) {
			failed.Error.Code, failed.Error.Message = "upstream_error", "Seed World request failed"
		}
		safe, _ := common.Marshal(failed)
		resp.Body = io.NopCloser(bytes.NewReader(safe))
	}
	return resp, nil
}

var resourceID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func ValidResourceID(id string) bool {
	return resourceID.MatchString(id)
}

func (a *Adaptor) ParseResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*channel.TaskSubmitResponse, *dto.TaskError) {
	var id string
	var receipt map[string]string
	var client any
	if info.Action == Worlds {
		var world struct {
			ID string `json:"world_id"`
		}
		if common.DecodeJsonBody(resp.Body, &world) != nil || !ValidResourceID(world.ID) {
			return nil, service.TaskErrorWrapper(errors.New("invalid world_id from Ark"), "invalid_response", http.StatusBadGateway)
		}
		id = world.ID
		receipt = map[string]string{"world_id": id}
		client = receipt
	} else {
		var session sessionResponse
		err := common.DecodeJsonBody(resp.Body, &session)
		config := session.ConnectionConfig
		if err != nil || !ValidResourceID(session.SessionID) || config.AppID == "" || config.RoomID == "" || config.UserID == "" ||
			session.ConnectionToken.Value == "" || session.ConnectionToken.ExpiresAt <= time.Now().Unix() {
			return nil, service.TaskErrorWrapper(errors.New("invalid or expired session connection from Ark"), "invalid_response", http.StatusBadGateway)
		}
		id = session.SessionID
		receipt = map[string]string{"session_id": id, "world_id": a.session.WorldID}
		client = session
	}
	// SDK IDs must be preserved. Only the non-secret receipt is durable.
	info.PublicTaskID = id
	data, err := common.Marshal(receipt)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "invalid_response", http.StatusBadGateway)
	}
	common.SetContextKey(c, constant.ContextKeyTaskResponseStr, string(data))
	return &channel.TaskSubmitResponse{UpstreamTaskID: id, TaskData: data, ClientResponse: client}, nil
}
