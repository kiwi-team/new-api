package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const previewHistoryLimit = 10

type chatPreviewRecord struct {
	ID          string    `json:"id"`
	ChannelID   int       `json:"channel_id"`
	ChannelName string    `json:"channel_name"`
	Model       string    `json:"model"`
	Path        string    `json:"path"`
	Bytes       int       `json:"bytes"`
	CreatedAt   time.Time `json:"created_at"`
}

func previewDirectory(c *gin.Context) string {
	return filepath.Join(common.GetDiskCacheDir(), "request-previews", strconv.Itoa(c.GetInt("id")))
}

func ListChatPreviewChannels(c *gin.Context) {
	type channelOption struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		Type int    `json:"-"`
	}
	rows := make([]channelOption, 0)
	if err := model.DB.Model(&model.Channel{}).Select("id", "name", "type").Order("id").Find(&rows).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, slices.DeleteFunc(rows, func(ch channelOption) bool { return !relay.SupportsChatRequestPreview(ch.Type) }))
}

func CreateChatRequestPreview(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		common.ApiErrorT(c, "Invalid channel ID")
		return
	}
	ch, err := model.GetChannelById(channelID, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	preview, apiErr := prepareChatRequestPreview(c, ch, c.Request.Body, "", c.GetString("group"), requestplugin.NewPlan())
	if apiErr != nil {
		common.ApiErrorStatus(c, apiErr.StatusCode, apiErr)
		return
	}
	id, err := uuid.NewV7()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	result := chatPreviewRecord{
		ID: id.String(), CreatedAt: time.Now().UTC(), ChannelID: ch.Id, ChannelName: ch.Name,
		Model: preview.Model, Path: preview.Path, Bytes: len(preview.Body),
	}
	if err := result.save(previewDirectory(c), preview.Body); err != nil {
		common.ApiError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	common.ApiSuccess(c, result)
}

// prepareChatRequestPreview runs one pinned Chat Completions attempt. Both
// admin entry points capture at the same boundary, before the HTTP transport.
func prepareChatRequestPreview(c *gin.Context, ch *model.Channel, body io.Reader, modelName, group string, plugins *requestplugin.Plan) (*relay.ChatRequestPreview, *types.NewAPIError) {
	if !relay.SupportsChatRequestPreview(ch.Type) {
		return nil, types.NewErrorWithStatusCode(common.NewMessage("This channel does not support request preview"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	}
	// Validate this private DB copy before using the normal settings getters,
	// which repair malformed settings. A preview also needs no key rotation.
	if err := ch.ValidateSettings(); err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	}
	ch.ChannelInfo.IsMultiKey = false
	ctx := context.WithValue(c.Request.Context(), constant.ContextKeyRequestPreview, true)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeInvalidRequest)
	}
	request.Header.Set("Content-Type", "application/json")
	attempt, _ := gin.CreateTestContext(httptest.NewRecorder())
	attempt.Request = request
	attempt.Set("id", c.GetInt("id"))
	attempt.Set("username", c.GetString("username"))
	common.SetContextKey(attempt, constant.ContextKeyUsingGroup, group)
	common.SetContextKey(attempt, constant.ContextKeyUserGroup, c.GetString("group"))
	attempt.Set(common.RequestIdKey, c.GetString(common.RequestIdKey))
	defer common.CleanupBodyStorage(attempt)
	defer service.CleanupFileSources(attempt)

	if modelName == "" {
		request.ContentLength = c.Request.ContentLength
		var input struct {
			Model string `json:"model"`
		}
		if err := common.UnmarshalBodyReusableNoCopy(attempt, &input); err != nil {
			status := http.StatusBadRequest
			if common.IsRequestBodyTooLargeError(err) {
				status = http.StatusRequestEntityTooLarge
			}
			return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, status)
		}
		modelName = input.Model
	}
	if apiErr := middleware.SetupContextForSelectedChannel(attempt, ch, modelName); apiErr != nil {
		return nil, apiErr
	}
	files, fileErr := service.PlanGeminiFiles(attempt, modelName)
	if files != nil {
		defer files.Close(attempt)
	}
	if fileErr != nil {
		return nil, fileErr
	}
	if files != nil && files.RequiresStorage && files.Config.Mode != "forward" {
		return nil, types.NewErrorWithStatusCode(common.NewMessage("Request preview cannot upload attachments"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	}

	steps, record, apiErr := plugins.Ingress(attempt, types.RelayFormatOpenAI)
	if apiErr != nil {
		return nil, apiErr
	}
	chat, err := helper.GetAndValidateTextRequest(attempt, relayconstant.RelayModeChatCompletions)
	if err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	}
	info, err := relaycommon.GenRelayInfo(attempt, types.RelayFormatOpenAI, chat, nil)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeInvalidRequest)
	}
	info.SetRequestPluginIngress(steps, record)
	return relay.PreviewChatRequest(attempt, info)
}

func (r chatPreviewRecord) save(dir string, body []byte) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	metadata, err := common.Marshal(r)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(staging, "metadata.json"), metadata, 0600); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(staging, "body.json"), body, 0600); err != nil {
		return err
	}
	if err = os.Rename(staging, filepath.Join(dir, r.ID)); err != nil {
		return err
	}
	ids, err := previewIDs(dir)
	if err != nil {
		return err
	}
	for _, id := range ids[min(len(ids), previewHistoryLimit):] {
		if err = os.RemoveAll(filepath.Join(dir, id)); err != nil {
			return err
		}
	}
	return nil
}

func previewIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && uuid.Validate(entry.Name()) == nil {
			ids = append(ids, entry.Name())
		}
	}
	// ReadDir sorts filenames; UUIDv7 order is chronological.
	slices.Reverse(ids)
	return ids, nil
}

func ListChatRequestPreviews(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	dir := previewDirectory(c)
	ids, err := previewIDs(dir)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	records := make([]chatPreviewRecord, 0, len(ids))
	for _, id := range ids[:min(len(ids), previewHistoryLimit)] {
		data, err := os.ReadFile(filepath.Join(dir, id, "metadata.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			common.ApiError(c, err)
			return
		}
		var record chatPreviewRecord
		if err := common.Unmarshal(data, &record); err != nil {
			common.ApiError(c, err)
			return
		}
		records = append(records, record)
	}
	common.ApiSuccess(c, records)
}

func openChatPreview(c *gin.Context) *os.File {
	c.Header("Cache-Control", "no-store")
	id := c.Param("id")
	if uuid.Validate(id) != nil {
		c.Status(http.StatusNotFound)
		return nil
	}
	f, err := os.Open(filepath.Join(previewDirectory(c), id, "body.json"))
	if errors.Is(err, os.ErrNotExist) {
		c.Status(http.StatusNotFound)
		return nil
	}
	if err != nil {
		common.ApiErrorStatus(c, http.StatusInternalServerError, err)
		return nil
	}
	return f
}

func DownloadChatRequestPreview(c *gin.Context) {
	f := openChatPreview(c)
	if f == nil {
		return
	}
	defer f.Close()
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="upstream-%s.json"`, c.Param("id")))
	c.Header("Content-Type", "application/json")
	http.ServeContent(c.Writer, c.Request, "body.json", time.Time{}, f)
}

func ReadChatRequestPreview(c *gin.Context) {
	f := openChatPreview(c)
	if f == nil {
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	// gjson reads strings. Read the body once even for very large previews.
	var data strings.Builder
	data.Grow(int(stat.Size()))
	if _, err := io.Copy(&data, f); err != nil {
		common.ApiError(c, err)
		return
	}
	node := gjson.Parse(data.String())
	pointer := c.Query("pointer")
	if pointer != "" {
		segments, ok := strings.CutPrefix(pointer, "/")
		if !ok {
			common.ApiErrorT(c, "Enter a JSON Pointer starting with /")
			return
		}
		for segment := range strings.SplitSeq(segments, "/") {
			if !node.IsObject() && !node.IsArray() {
				common.ApiErrorT(c, "JSON field not found")
				return
			}
			key := strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")
			var next gjson.Result
			node.ForEach(func(k, v gjson.Result) bool {
				if k.String() == key {
					next = v
					return false
				}
				return true
			})
			node = next
			if !node.Exists() {
				common.ApiErrorT(c, "JSON field not found")
				return
			}
		}
	}
	const maxDisplayBytes = 32 << 10
	sample := node.Raw
	abbreviated := len(sample) > maxDisplayBytes
	if abbreviated && (node.IsObject() || node.IsArray()) {
		var summary strings.Builder
		node.ForEach(func(k, v gjson.Result) bool {
			key := k.String()
			if len(key) > 256 {
				key = key[:256] + "…"
			}
			fmt.Fprintf(&summary, "%q  ", key)
			if len(v.Raw) > 1024 {
				fmt.Fprintf(&summary, "[%d bytes]\n", len(v.Raw))
			} else {
				summary.WriteString(v.Raw + "\n")
			}
			return summary.Len() < maxDisplayBytes
		})
		sample = summary.String()
	} else if abbreviated {
		sample = sample[:maxDisplayBytes] + "…"
	} else if strings.Count(sample, "{")+strings.Count(sample, "[") < 256 {
		// Indentation can expand quadratically for deeply nested input.
		if pretty, err := common.IndentJson([]byte(sample)); err == nil && len(pretty) <= maxDisplayBytes {
			sample = string(pretty)
		}
	}
	common.ApiSuccess(c, gin.H{"text": strings.ToValidUTF8(sample, "�"), "abbreviated": abbreviated})
}
