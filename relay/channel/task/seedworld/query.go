package seedworld

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
)

func (a *Adaptor) FetchTask(_, _ string, task *model.Task, _ string) (*http.Response, error) {
	if (task.Action != Worlds && task.Action != Sessions) || !ValidResourceID(task.TaskID) {
		return nil, errors.New("invalid Seed World resource")
	}
	ch, err := model.CacheGetChannel(task.ChannelId)
	if err != nil {
		return nil, err
	}
	key, _, err := boundKey(task, ch)
	if err != nil {
		return nil, err
	}
	endpoint, err := resourceURL(ch.GetBaseURL(), task.Action)
	if err != nil {
		return nil, err
	}
	ctx := a.RequestTimingContext()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/"+task.TaskID, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	client, err := service.GetChannelHTTPClient(ch.Id, ch.GetSetting())
	if err != nil {
		return nil, err
	}
	queryClient := *client
	queryClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := common.DoTimedHTTP(ctx, &queryClient, req, "task_query", true)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		// Do not let the poller's error diagnostics retain signed URLs or tokens.
		resp.Body.Close()
		resp.Body = http.NoBody
	}
	return resp, nil
}

type resource struct {
	WorldID     string `json:"world_id"`
	SessionID   string `json:"session_id,omitempty"`
	Model       string `json:"model,omitempty"`
	Status      string `json:"status"`
	Perspective string `json:"perspective,omitempty"`
	CreatedAt   int64  `json:"created_at,omitempty"`
	UpdatedAt   int64  `json:"updated_at,omitempty"`
	Resolution  string `json:"resolution,omitempty"`
	MaxDuration int    `json:"max_duration,omitempty"`
	Watermark   *bool  `json:"watermark,omitempty"`
	Seed        *int64 `json:"seed,omitempty"`
	Content     *struct {
		VideoURL       string `json:"video_url,omitempty"`
		SessionInfoURL string `json:"session_info_url,omitempty"`
	} `json:"content,omitempty"`
	Usage common.RawMessage `json:"usage,omitempty"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Query returns a fresh pair of signed download links only to the authenticated
// caller. The poller and all other task surfaces use the smaller PollData.
func (a *Adaptor) Query(task *model.Task) (*relaycommon.TaskInfo, any, int, error) {
	resp, err := a.FetchTask("", "", task, "")
	if err != nil {
		return nil, nil, http.StatusBadGateway, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, nil, resp.StatusCode, errors.New("Seed World query failed")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, http.StatusBadGateway, err
	}
	result, data, err := parseResource(task, body)
	if err != nil {
		return nil, nil, http.StatusBadGateway, err
	}
	return result, data, http.StatusOK, nil
}

func (*Adaptor) ParseTaskResult(task *model.Task, _ *http.Response, body []byte) (*relaycommon.TaskInfo, error) {
	result, _, err := parseResource(task, body)
	return result, err
}

func parseResource(task *model.Task, body []byte) (*relaycommon.TaskInfo, *resource, error) {
	var data resource
	if common.Unmarshal(body, &data) != nil {
		return nil, nil, errors.New("invalid Seed World response")
	}
	if task.Action == Worlds {
		if data.WorldID != task.TaskID || data.SessionID != "" {
			return nil, nil, errors.New("unexpected world_id")
		}
	} else {
		var saved struct {
			WorldID string `json:"world_id"`
		}
		if data.SessionID != task.TaskID || common.Unmarshal(task.Data, &saved) != nil || saved.WorldID == "" || data.WorldID != saved.WorldID {
			return nil, nil, errors.New("unexpected session or world")
		}
	}
	result := &relaycommon.TaskInfo{TaskID: task.TaskID}
	switch data.Status {
	case "queued", "pending":
		result.Status = model.TaskStatusQueued
	case "running", "in_progress", "processing":
		result.Status = model.TaskStatusInProgress
	case "succeeded":
		result.Status = model.TaskStatusSuccess
		if task.Action == Sessions {
			// Null, missing and malformed usage must not refund an otherwise
			// successful session. An explicit zero is a final reading.
			var usage struct {
				Tokens common.RawMessage `json:"total_tokens"`
			}
			usageErr := common.Unmarshal(data.Usage, &usage)
			tokens, err := strconv.ParseUint(string(usage.Tokens), 10, 31)
			if usageErr != nil || err != nil {
				result.BillingPending = true
			} else {
				result.UsageFacts = map[string]any{"total_tokens": float64(tokens)}
				result.TotalTokens = int(tokens)
			}
		}
	case "failed":
		result.Status = model.TaskStatusFailure
		result.Reason = "Task failed"
	default:
		return nil, nil, errors.New("unknown Seed World status")
	}
	receipt := map[string]any{"world_id": data.WorldID, "status": data.Status}
	if data.SessionID != "" {
		receipt["session_id"] = data.SessionID
		if result.UsageFacts != nil {
			receipt["usage"] = result.UsageFacts
		}
	}
	encoded, err := common.Marshal(receipt)
	if err != nil {
		return nil, nil, err
	}
	result.PollData = encoded
	return result, &data, nil
}
