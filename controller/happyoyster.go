package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/channel/happyoyster"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func happyOysterRequestModel(c *gin.Context) string {
	return constant.HappyOysterModel(c.GetString("resolved_task_model"))
}

func happyOysterRequestPath(c *gin.Context) string {
	return strings.TrimPrefix(c.FullPath(), constant.HappyOysterAPIPath(happyOysterRequestModel(c)))
}

type happyOysterEnvelope struct {
	Code    *int            `json:"code"`
	Message any             `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e happyOysterEnvelope) successful() bool {
	return e.Code != nil && *e.Code == 0
}

func decodeHappyOysterResponse(payload []byte) ([]byte, happyOysterEnvelope, string, error) {
	var metadata struct {
		Output    json.RawMessage `json:"output"`
		RequestId string          `json:"request_id"`
	}
	if err := common.Unmarshal(payload, &metadata); err != nil {
		return payload, happyOysterEnvelope{}, "", err
	}

	var envelope happyOysterEnvelope
	if err := common.Unmarshal(payload, &envelope); err == nil && envelope.Code != nil {
		return payload, envelope, metadata.RequestId, nil
	}
	if common.GetJsonType(metadata.Output) == "object" {
		var nested happyOysterEnvelope
		if err := common.Unmarshal(metadata.Output, &nested); err != nil {
			return payload, happyOysterEnvelope{}, metadata.RequestId, fmt.Errorf("invalid HappyOyster output: %w", err)
		}
		if nested.Code != nil {
			return metadata.Output, nested, metadata.RequestId, nil
		}

		zero := 0
		envelope = happyOysterEnvelope{Code: &zero, Data: metadata.Output}
		normalized, err := common.Marshal(envelope)
		if err != nil {
			return payload, happyOysterEnvelope{}, metadata.RequestId, err
		}
		return normalized, envelope, metadata.RequestId, nil
	}

	var fields map[string]json.RawMessage
	if common.Unmarshal(payload, &fields) == nil {
		keys := make([]string, 0, len(fields))
		for key := range fields {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return payload, happyOysterEnvelope{}, metadata.RequestId, fmt.Errorf("upstream returned a malformed HappyOyster response: missing code (fields: %s)", strings.Join(keys, ","))
	}
	return payload, happyOysterEnvelope{}, metadata.RequestId, fmt.Errorf("upstream returned a malformed HappyOyster response: missing code")
}

type happyOysterWorldData struct {
	EncryptedWorldId string  `json:"encryptedWorldId"`
	Name             string  `json:"name"`
	Status           string  `json:"status"`
	FirstFrame       *string `json:"firstFrame"`
}

type happyOysterTicketData struct {
	Ticket           string `json:"ticket"`
	ExpiresIn        int    `json:"expiresIn"`
	EncryptedWorldId string `json:"encryptedWorldId"`
}

type happyOysterTravelBinding struct {
	Model      string `json:"model"`
	Resolution string `json:"resolution"`
}

// Older versions do not guarantee these fields. When 1.5 supplies them,
// compare them with the World binding before changing routing or billing.
func (b happyOysterTravelBinding) matches(modelName, resolution string) bool {
	return modelName != constant.HappyOysterAdventure15 ||
		((b.Model == "" || b.Model == modelName) && (b.Resolution == "" || strings.EqualFold(b.Resolution, resolution)))
}

type happyOysterTravelData struct {
	happyOysterTravelBinding
	EncryptedTravelId      string `json:"encryptedTravelId"`
	EncryptedWorldId       string `json:"encryptedWorldId"`
	Status                 string `json:"status"`
	DurationSec            *int   `json:"durationSec"`
	EndedAt                string `json:"endedAt"`
	ErrorCode              string `json:"errorCode"`
	ErrorMessage           string `json:"errorMessage"`
	MaxExperienceTimeSec   *int   `json:"maxExperienceTimeSec"`
	NoStreamAutoEndTimeout *int   `json:"noStreamAutoEndTimeoutSec"`
}

func (d happyOysterTravelData) validForWorld(encryptedWorldId string) bool {
	if d.EncryptedTravelId == "" || len(d.EncryptedTravelId) > 255 {
		return false
	}
	return d.EncryptedWorldId == "" || d.EncryptedWorldId == encryptedWorldId
}

type happyOysterArtifactsData struct {
	happyOysterTravelBinding
	EncryptedTravelId string `json:"encryptedTravelId"`
	Video             struct {
		Original struct {
			DurationSec        *int `json:"durationSec"`
			BillingDurationSec *int `json:"billingDurationSec"`
		} `json:"original"`
	} `json:"video"`
}

type happyOysterLogPayload struct {
	Request  string
	Response string
}

func happyOysterError(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{"code": status, "message": message, "data": nil})
}

func happyOysterBusinessError(c *gin.Context, code int, message string) {
	c.JSON(http.StatusOK, gin.H{"code": code, "message": message, "data": nil})
}

func happyOysterClientToken(c *gin.Context) (*model.HappyOysterClientToken, bool) {
	value, exists := c.Get(middleware.ContextKeyHappyOysterClientToken)
	if !exists {
		return nil, false
	}
	token, ok := value.(*model.HappyOysterClientToken)
	return token, ok
}

func happyOysterClientTokenAllowsWorld(c *gin.Context, world *model.HappyOysterWorld) bool {
	token, scoped := happyOysterClientToken(c)
	if !scoped {
		return true
	}
	if constant.HappyOysterModel(token.Model) != constant.HappyOysterModel(world.Model) {
		return false
	}
	if token.WorldId != 0 {
		return token.WorldId == world.Id
	}
	return token.ChannelId == world.ChannelId &&
		token.ChannelMultiKeyIndex == world.ChannelMultiKeyIndex &&
		token.ChannelAccountHash == world.ChannelAccountHash &&
		token.BaseURL == world.BaseURL
}

func happyOysterClientTokenAllowsTravel(c *gin.Context, travel *model.HappyOysterTravel) bool {
	token, scoped := happyOysterClientToken(c)
	if !scoped {
		return true
	}
	if constant.HappyOysterModel(token.Model) != constant.HappyOysterModel(travel.Model) {
		return false
	}
	if token.WorldId != 0 {
		return token.WorldId == travel.WorldRecordId
	}
	return token.ChannelId == travel.ChannelId &&
		token.ChannelMultiKeyIndex == travel.ChannelMultiKeyIndex &&
		token.ChannelAccountHash == travel.ChannelAccountHash &&
		token.BaseURL == travel.BaseURL
}

func happyOysterBody(c *gin.Context) ([]byte, error) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, err
	}
	body, err := storage.Bytes()
	if err != nil || happyOysterRequestModel(c) != constant.HappyOysterAdventure15 {
		return body, err
	}
	// Use one canonical set of top-level fields for authorization, billing and
	// forwarding. Keep extension fields and explicit false/zero values intact.
	var fields map[string]json.RawMessage
	if common.UnmarshalNoCopy(body, &fields) != nil || fields == nil {
		return nil, fmt.Errorf("invalid JSON body")
	}
	for key := range fields {
		for _, name := range []string{"model", "resolution", "maxExperienceTimeSec", "ticket", "refWorldId", "encryptedWorldId", "encryptedTravelId"} {
			if key != name && strings.EqualFold(key, name) {
				return nil, fmt.Errorf("invalid field name, expected %s", name)
			}
		}
	}
	switch happyOysterRequestPath(c) {
	case "/worlds":
		for _, name := range []string{"model", "resolution"} {
			if raw, ok := fields[name]; ok && (string(raw) == "null" || string(raw) == `""`) {
				return nil, fmt.Errorf("%s must be a non-empty string", name)
			}
		}
	case "/travels/enter-travel":
		delete(fields, "model")
		delete(fields, "resolution")
	}
	return common.Marshal(fields)
}

func validateHappyOysterImage(rawURL, encoded string, landscape bool, modelName string) error {
	if rawURL != "" {
		if len(rawURL) > 4096 {
			return fmt.Errorf("firstFrameImage.url is too long")
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
			return fmt.Errorf("firstFrameImage.url must be an HTTP or HTTPS URL")
		}
		if modelName == constant.HappyOysterAdventure15 {
			switch strings.ToLower(path.Ext(parsed.Path)) {
			case "", ".jpg", ".jpeg", ".png", ".webp":
			default:
				return fmt.Errorf("firstFrameImage.url must reference a JPEG, PNG, or WebP image")
			}
		}
		return nil
	}
	if prefix, value, ok := strings.Cut(encoded, ","); ok && strings.HasPrefix(prefix, "data:") {
		encoded = value
	}
	var data []byte
	var err error
	for _, decoder := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		data, err = decoder.DecodeString(encoded)
		if err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("firstFrameImage.base64 is invalid")
	}
	limitMB := 6
	if modelName == constant.HappyOysterAdventure15 {
		limitMB = 30
	}
	if len(data) == 0 || len(data) >= limitMB<<20 {
		return fmt.Errorf("firstFrameImage must be smaller than %d MB", limitMB)
	}
	mime := http.DetectContentType(data)
	if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" {
		return fmt.Errorf("firstFrameImage must be JPEG, PNG, or WebP")
	}
	width, height := 0, 0
	if mime == "image/webp" {
		width, height = happyOysterWebPDimensions(data)
	} else {
		config, _, decodeErr := image.DecodeConfig(bytes.NewReader(data))
		if decodeErr == nil {
			width, height = config.Width, config.Height
		}
	}
	if width <= 0 || height <= 0 {
		return fmt.Errorf("firstFrameImage has invalid image data")
	}
	if modelName == constant.HappyOysterAdventure15 && width > 4096*4096/height {
		return fmt.Errorf("firstFrameImage must not exceed 4096 × 4096 pixels in total")
	}
	ratio := float64(width) / float64(height)
	if landscape && (ratio < 1.5 || ratio > 2.0) {
		return fmt.Errorf("firstFrameImage aspect ratio must be between 1.5 and 2.0")
	}
	return nil
}

func happyOysterWebPDimensions(data []byte) (int, int) {
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0
	}
	switch string(data[12:16]) {
	case "VP8X":
		return 1 + int(data[24]) + int(data[25])<<8 + int(data[26])<<16, 1 + int(data[27]) + int(data[28])<<8 + int(data[29])<<16
	case "VP8L":
		if data[20] != 0x2f {
			return 0, 0
		}
		bits := uint32(data[21]) | uint32(data[22])<<8 | uint32(data[23])<<16 | uint32(data[24])<<24
		return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1
	case "VP8 ":
		if data[23] != 0x9d || data[24] != 0x01 || data[25] != 0x2a {
			return 0, 0
		}
		return int(uint16(data[26])|uint16(data[27])<<8) & 0x3fff, int(uint16(data[28])|uint16(data[29])<<8) & 0x3fff
	default:
		return 0, 0
	}
}

func happyOysterAccountHash(baseURL, key string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(baseURL, "/") + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

func happyOysterRelayInfo(c *gin.Context) (*relaycommon.RelayInfo, error) {
	happyOysterModel := happyOysterRequestModel(c)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, happyOysterModel)
	c.Set("original_model", happyOysterModel)
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		return nil, err
	}
	info.InitChannelMeta(c)
	info.OriginModelName = happyOysterModel
	info.BillingModelName = happyOysterModel
	info.UpstreamModelName = happyOysterModel
	info.ForcePreConsume = true
	return info, nil
}

type happyOysterWorkspace struct {
	region     string
	priceScope string
}

// Keep price_scope compatible with administrator expressions that price
// Beijing and Virginia as "global". Model access is configured per channel.
func resolveHappyOysterWorkspace(configured, baseURL string) (happyOysterWorkspace, error) {
	if strings.TrimSpace(baseURL) == "" {
		return happyOysterWorkspace{}, common.NewMessage("Base URL is required for this channel type")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsAny(baseURL, "?#") ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") {
		return happyOysterWorkspace{}, common.NewMessage("Invalid upstream URL")
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	region := "custom"
	if prefix, official := strings.CutSuffix(host, ".maas.aliyuncs.com"); official {
		workspace, name, ok := strings.Cut(prefix, ".")
		if !ok || workspace == "" || name == "" || strings.Contains(name, ".") || parsed.Scheme != "https" ||
			(parsed.EscapedPath() != "" && parsed.EscapedPath() != "/") {
			return happyOysterWorkspace{}, common.NewMessage("Invalid upstream URL")
		}
		region = name
	}
	scope := strings.ToLower(strings.TrimSpace(configured))
	if scope == "cn-beijing" && (region == "custom" || region == "cn-beijing") {
		region, scope = "cn-beijing", "global"
	}
	if scope == "" {
		switch region {
		case "ap-southeast-1":
			scope = "international"
		case "cn-beijing", "us-east-1":
			scope = "global"
		}
	}
	if scope != "international" && scope != "global" {
		return happyOysterWorkspace{}, common.NewMessage("Set the HappyOyster pricing region to cn-beijing, international or global")
	}
	if region == "cn-beijing" && parsed.Scheme != "https" {
		return happyOysterWorkspace{}, common.NewMessage("Invalid upstream URL")
	}
	return happyOysterWorkspace{region: region, priceScope: scope}, nil
}

func happyOysterPrice(c *gin.Context, info *relaycommon.RelayInfo, configuredScope, baseURL string, worlds, seconds int) (int, error) {
	happyOysterModel := happyOysterRequestModel(c)
	workspace, err := resolveHappyOysterWorkspace(configuredScope, baseURL)
	if err != nil {
		return 0, err
	}
	expr, ok := billing_setting.GetBillingExpr(happyOysterModel)
	if !ok {
		return 0, fmt.Errorf("HappyOyster billing expression is not configured")
	}
	facts := map[string]any{"region": workspace.region, "world_creations": worlds, "experience_seconds": seconds}
	switch happyOysterModel {
	case constant.HappyOysterAdventure15:
		resolution := c.GetString("happyoyster_resolution")
		if resolution == "" {
			resolution = "480p"
		}
		facts["resolution"] = resolution
	case constant.HappyOysterDirecting:
		facts = happyOysterDirectingUsage(c.GetString("happyoyster_resolution"), c.GetBool("happyoyster_reference"), worlds, seconds, c.GetInt("happyoyster_instructions"))
	}
	facts["price_scope"] = workspace.priceScope
	cost, trace, err := billingexpr.RunExprWithRequest(expr, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: facts})
	if err != nil || cost < 0 {
		if err == nil {
			err = fmt.Errorf("billing expression returned negative cost")
		}
		return 0, err
	}
	ratio := helper.HandleGroupRatio(c, info)
	quota, clamp := common.QuotaRoundChecked(cost * common.QuotaPerUnit * ratio.GroupRatio)
	info.QuotaClamp = clamp
	info.PriceData = hosttypes.PriceData{Quota: quota, QuotaToPreConsume: quota, GroupRatioInfo: ratio}
	info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
		BillingMode: billing_setting.BillingModeTieredExpr, ModelName: happyOysterModel,
		ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: ratio.GroupRatio,
		EstimatedQuotaBeforeGroup: cost * common.QuotaPerUnit, EstimatedQuotaAfterGroup: quota,
		EstimatedTier: trace.MatchedTier, QuotaPerUnit: common.QuotaPerUnit,
		ExprVersion: billingexpr.ExprVersion(expr), TaskUsageBilling: true, UsageFacts: facts,
	}
	return quota, nil
}

func happyOysterPinned(c *gin.Context, channelId, keyIndex int, accountHash, baseURL string) (*model.Channel, string, error) {
	channel, err := model.GetChannelById(channelId, true)
	if err != nil {
		return nil, "", err
	}
	if channel.Type != constant.ChannelTypeHappyOyster || channel.Status != common.ChannelStatusEnabled {
		return nil, "", fmt.Errorf("bound HappyOyster channel is unavailable")
	}
	if specificChannel := common.GetContextKeyInt(c, constant.ContextKeyTokenSpecificChannelId); specificChannel > 0 && specificChannel != channel.Id {
		return nil, "", fmt.Errorf("API token is not allowed to use the bound channel")
	}
	keys := channel.GetKeys()
	if keyIndex < 0 || keyIndex >= len(keys) {
		return nil, "", fmt.Errorf("bound channel key no longer exists")
	}
	if channel.ChannelInfo.IsMultiKey {
		if keyStatus, exists := channel.ChannelInfo.MultiKeyStatusList[keyIndex]; exists && keyStatus != common.ChannelStatusEnabled {
			return nil, "", fmt.Errorf("bound channel key is disabled")
		}
	}
	key := keys[keyIndex]
	resolvedBase := channel.GetBaseURL()
	if baseURL != "" {
		resolvedBase = baseURL
	}
	if happyOysterAccountHash(resolvedBase, key) != accountHash {
		return nil, "", fmt.Errorf("bound channel account changed")
	}
	if apiErr := middlewareSetupHappyOysterContext(c, channel, key, keyIndex, resolvedBase); apiErr != nil {
		return nil, "", apiErr
	}
	return channel, key, nil
}

// Kept local so pinned resources never rotate to another key in a multi-key channel.
func middlewareSetupHappyOysterContext(c *gin.Context, channel *model.Channel, key string, keyIndex int, baseURL string) error {
	common.SetContextKey(c, constant.ContextKeyChannelId, channel.Id)
	common.SetContextKey(c, constant.ContextKeyChannelName, channel.Name)
	common.SetContextKey(c, constant.ContextKeyChannelType, channel.Type)
	common.SetContextKey(c, constant.ContextKeyChannelCreateTime, channel.CreatedTime)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, channel.GetSetting())
	common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, channel.GetOtherSettings())
	common.SetContextKey(c, constant.ContextKeyChannelKey, key)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, baseURL)
	common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, channel.ChannelInfo.IsMultiKey)
	common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, keyIndex)
	return nil
}

func happyOysterProxy(c *gin.Context, channel *model.Channel, key, method, path string, query url.Values, body []byte) (int, []byte, happyOysterEnvelope, error) {
	if value, exists := c.Get(middleware.ContextKeyHappyOysterUpstreamToken); exists && constant.HappyOysterClientScope(happyOysterRequestModel(c), path) != "" {
		if temporaryKey, ok := value.(string); ok && temporaryKey != "" {
			key = temporaryKey
		}
	}
	status, payload, err := happyoyster.Do(c.Request, common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl), key, channel.GetSetting().Proxy, channel.GetSetting(), method, path, query, body, happyOysterRequestModel(c))
	var envelope happyOysterEnvelope
	if err == nil && status >= 200 && status < 300 {
		var requestId string
		payload, envelope, requestId, err = decodeHappyOysterResponse(payload)
		requestId = strings.TrimSpace(requestId)
		if requestId != "" {
			if len(requestId) <= 128 {
				c.Set(common.UpstreamRequestIdKey, requestId)
			} else {
				logger.LogWarn(c, "ignored oversized HappyOyster request_id: length=%d", len(requestId))
			}
		}
	}
	return status, payload, envelope, err
}

func HappyOysterCreateWorld(c *gin.Context) {
	if _, scoped := happyOysterClientToken(c); scoped {
		happyOysterBusinessError(c, 403003, "temporary API keys cannot call this endpoint")
		return
	}
	body, err := happyOysterBody(c)
	if err != nil {
		happyOysterBusinessError(c, 400000, err.Error())
		return
	}
	var req happyOysterCreateRequest
	if err := common.Unmarshal(body, &req); err != nil {
		happyOysterBusinessError(c, 400000, "invalid JSON body")
		return
	}
	if happyOysterRequestModel(c) == constant.HappyOysterDirecting {
		if err := req.validateDirecting(); err != nil {
			happyOysterBusinessError(c, 400000, err.Error())
			return
		}
	} else {
		if req.Model != "" && req.Model != happyOysterRequestModel(c) {
			happyOysterBusinessError(c, 400000, "model must match the Adventure endpoint")
			return
		}
		if req.Resolution != "" {
			req.Resolution = strings.ToLower(req.Resolution)
			if happyOysterRequestModel(c) != constant.HappyOysterAdventure15 || (req.Resolution != "480p" && req.Resolution != "720p") {
				happyOysterBusinessError(c, 400000, "resolution must be 480p or 720p and requires Adventure 1.5")
				return
			}
		}
		if req.Mode != nil && *req.Mode != 1 {
			happyOysterBusinessError(c, 400000, "mode must be 1 for Adventure")
			return
		}
		if req.Perspective != "first_person" && req.Perspective != "third_person" {
			happyOysterBusinessError(c, 400000, "perspective must be first_person or third_person")
			return
		}
		if strings.TrimSpace(req.Prompt) == "" || len([]rune(req.Prompt)) > 2000 {
			happyOysterBusinessError(c, 400000, "prompt must contain 1 to 2000 characters")
			return
		}
		if (req.FirstFrameImage.URL == "") == (req.FirstFrameImage.Base64 == "") {
			happyOysterBusinessError(c, 400000, "firstFrameImage must contain exactly one of url or base64")
			return
		}
		if req.CreationModel != "" && req.CreationModel != "simple" {
			happyOysterBusinessError(c, 400000, "creationModel must be simple")
			return
		}
		if len(req.RefWorldId) > 512 {
			happyOysterBusinessError(c, 400000, "refWorldId is too long")
			return
		}
		if req.UploadMode != "" && req.UploadMode != "first_frame" {
			happyOysterBusinessError(c, 400000, "uploadMode must be first_frame")
			return
		}
		if err := validateHappyOysterImage(req.FirstFrameImage.URL, req.FirstFrameImage.Base64, true, happyOysterRequestModel(c)); err != nil {
			happyOysterBusinessError(c, 400000, err.Error())
			return
		}
	}
	if req.CreationModel == "" {
		req.CreationModel = "simple"
	}
	c.Set("happyoyster_resolution", req.Resolution)
	c.Set("happyoyster_reference", req.hasReferenceImage())
	var channel *model.Channel
	var key string
	if req.RefWorldId != "" {
		refWorld, lookupErr := model.GetHappyOysterWorld(common.GetContextKeyInt(c, constant.ContextKeyUserId), req.RefWorldId, happyOysterRequestModel(c))
		if lookupErr != nil {
			happyOysterBusinessError(c, 403001, "refWorldId is not available to this account")
			return
		}
		channel, key, err = happyOysterPinned(c, refWorld.ChannelId, refWorld.ChannelMultiKeyIndex, refWorld.ChannelAccountHash, refWorld.BaseURL)
		if err != nil {
			happyOysterError(c, http.StatusServiceUnavailable, err.Error())
			return
		}
	}
	if common.GetContextKeyInt(c, constant.ContextKeyChannelType) != constant.ChannelTypeHappyOyster {
		happyOysterError(c, 400, "selected channel is not HappyOyster")
		return
	}
	info, err := happyOysterRelayInfo(c)
	if err != nil {
		happyOysterError(c, 500, err.Error())
		return
	}
	if channel == nil {
		channel, err = model.GetChannelById(info.ChannelId, true)
		if err != nil {
			happyOysterError(c, 502, err.Error())
			return
		}
		key = common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	}
	baseURL := common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl)
	quota, err := happyOysterPrice(c, info, channel.Other, baseURL, 1, 0)
	if err != nil {
		happyOysterError(c, 400, err.Error())
		return
	}
	if apiErr := service.PreConsumeBilling(c, quota, info); apiErr != nil {
		happyOysterError(c, apiErr.StatusCode, apiErr.Error())
		return
	}
	status, payload, envelope, err := happyOysterProxy(c, channel, key, http.MethodPost, "/worlds", nil, body)
	var logPayload happyOysterLogPayload
	if common.SaveRequestResponse.Enabled() {
		logPayload = happyOysterLogPayload{Request: string(body), Response: string(payload)}
	}
	if happyOysterRequestModel(c) == constant.HappyOysterDirecting && (err != nil || status >= 500) {
		_, _ = happyOysterLog(c, info, quota, "HappyOyster world creation outcome unknown; reconciliation required", "", "", logPayload)
		happyOysterError(c, 502, "world creation outcome unknown; reconciliation required before retry")
		return
	}
	if err != nil || status < 200 || status >= 300 || !envelope.successful() {
		if info.Billing != nil {
			info.Billing.Refund(c)
		}
		if err != nil {
			happyOysterError(c, 502, err.Error())
			return
		}
		c.Data(status, "application/json", payload)
		return
	}
	var data happyOysterWorldData
	if err := common.Unmarshal(envelope.Data, &data); err != nil || data.EncryptedWorldId == "" {
		_ = service.SettleBilling(c, info, quota)
		dataType := common.GetJsonType(envelope.Data)
		logger.LogWarn(c, "HappyOyster create-world success response is missing data.encryptedWorldId: data_type=%s data_bytes=%d", dataType, len(envelope.Data))
		_, _ = happyOysterLog(c, info, quota, "HappyOyster world creation returned invalid routing data", "", "", logPayload)
		happyOysterError(c, 502, "upstream success response is missing data.encryptedWorldId")
		return
	}
	firstFrame := ""
	if data.FirstFrame != nil {
		firstFrame = *data.FirstFrame
	}
	world := model.HappyOysterWorld{UserId: info.UserId, TokenId: info.TokenId, EncryptedWorldId: data.EncryptedWorldId, ChannelId: channel.Id,
		ChannelMultiKeyIndex: common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex), ChannelAccountHash: happyOysterAccountHash(baseURL, key),
		BaseURL: baseURL, Status: data.Status, Name: data.Name, Perspective: req.Perspective, CreationModel: req.CreationModel, UploadMode: "first_frame", FirstFrame: firstFrame,
		Model: happyOysterRequestModel(c), Resolution: req.Resolution, HasReferenceImage: req.hasReferenceImage()}
	if err := model.DB.Create(&world).Error; err != nil {
		_ = service.SettleBilling(c, info, quota)
		_, _ = happyOysterLog(c, info, quota, "HappyOyster world creation routing persistence failure", data.EncryptedWorldId, "", logPayload)
		happyOysterError(c, 500, "failed to persist world routing")
		return
	}
	_ = service.SettleBilling(c, info, quota)
	_, _ = happyOysterLog(c, info, quota, "HappyOyster world creation", data.EncryptedWorldId, "", logPayload)
	c.Data(status, "application/json", payload)
}

func HappyOysterWorldOperation(c *gin.Context) {
	suffix := happyOysterRequestPath(c)
	if _, scoped := happyOysterClientToken(c); scoped && suffix != "/worlds/build-status" {
		happyOysterBusinessError(c, 403003, "temporary API keys cannot call this endpoint")
		return
	}
	userId := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	worldId := c.Query("encryptedWorldId")
	body := []byte(nil)
	if c.Request.Method == http.MethodPost {
		var err error
		body, err = happyOysterBody(c)
		if err != nil {
			happyOysterBusinessError(c, 400000, err.Error())
			return
		}
		var v struct {
			EncryptedWorldId string `json:"encryptedWorldId"`
		}
		if common.Unmarshal(body, &v) != nil {
			happyOysterBusinessError(c, 400000, "invalid JSON body")
			return
		}
		worldId = v.EncryptedWorldId
	}
	if happyOysterRequestModel(c) == constant.HappyOysterAdventure15 && len(c.QueryArray("encryptedWorldId")) > 1 {
		happyOysterBusinessError(c, 400000, "duplicate encryptedWorldId")
		return
	}
	if worldId == "" || len(worldId) > 512 {
		happyOysterBusinessError(c, 400000, "encryptedWorldId is required and must not exceed 512 characters")
		return
	}
	world, err := model.GetHappyOysterWorld(userId, worldId, happyOysterRequestModel(c))
	if err != nil {
		if suffix == "/worlds/delete" {
			if _, deletedErr := model.GetDeletedHappyOysterWorld(userId, worldId, happyOysterRequestModel(c)); deletedErr == nil {
				c.JSON(http.StatusOK, gin.H{"code": 0, "message": nil, "data": gin.H{"encryptedWorldId": worldId, "deleted": false}})
				return
			}
		}
		if happyOysterRequestModel(c) == constant.HappyOysterAdventure15 {
			happyOysterBusinessError(c, 403001, "world is not available to this account or model")
			return
		}
		happyOysterError(c, 404, "world not found")
		return
	}
	if !happyOysterClientTokenAllowsWorld(c, world) {
		happyOysterError(c, http.StatusForbidden, "temporary API key and World belong to different channel accounts")
		return
	}
	channel, key, err := happyOysterPinned(c, world.ChannelId, world.ChannelMultiKeyIndex, world.ChannelAccountHash, world.BaseURL)
	if err != nil {
		happyOysterError(c, 503, err.Error())
		return
	}
	status, payload, envelope, err := happyOysterProxy(c, channel, key, c.Request.Method, suffix, c.Request.URL.Query(), body)
	if err != nil {
		happyOysterError(c, 502, err.Error())
		return
	}
	if status >= 200 && status < 300 && envelope.successful() {
		if suffix == "/worlds/build-status" || suffix == "/worlds/detail" {
			var data happyOysterWorldData
			if common.Unmarshal(envelope.Data, &data) == nil && data.Status != "" {
				updates := map[string]any{"status": data.Status}
				if data.FirstFrame != nil {
					updates["first_frame"] = *data.FirstFrame
				}
				if data.Name != "" {
					updates["name"] = data.Name
				}
				model.DB.Model(world).Updates(updates)
			}
		}
		if suffix == "/worlds/delete" {
			model.DB.Model(world).Update("deleted", true)
			model.DB.Model(&model.HappyOysterClientToken{}).Where("world_id = ? AND revoked_at = 0", world.Id).Update("revoked_at", time.Now().Unix())
		}
		if suffix == "/worlds/get-travel-credential" {
			c.Header("Cache-Control", "no-store")
			var data happyOysterTicketData
			decodeErr := common.Unmarshal(envelope.Data, &data)
			credentialMismatch := data.EncryptedWorldId != "" && data.EncryptedWorldId != world.EncryptedWorldId
			if decodeErr != nil || !strings.HasPrefix(data.Ticket, "tk_") || data.ExpiresIn <= 0 || data.ExpiresIn > 1800 || credentialMismatch {
				happyOysterError(c, 502, "upstream returned an invalid travel credential")
				return
			}
			hash := sha256.Sum256([]byte(data.Ticket))
			if err := model.DB.Create(&model.HappyOysterTicket{TicketHash: hex.EncodeToString(hash[:]), WorldId: world.Id, UserId: userId, TokenId: common.GetContextKeyInt(c, constant.ContextKeyTokenId), State: model.HappyOysterTicketIssued, ExpiresAt: time.Now().Unix() + int64(data.ExpiresIn)}).Error; err != nil {
				happyOysterError(c, 500, "failed to persist travel credential")
				return
			}
		}
	}
	c.Data(status, "application/json", payload)
}

func happyOysterTicketError(c *gin.Context, err error) {
	if happyOysterRequestModel(c) != constant.HappyOysterAdventure15 {
		happyOysterError(c, 400, "ticket is invalid, expired, or already used")
	} else if errors.Is(err, model.ErrHappyOysterTicketUsed) {
		happyOysterBusinessError(c, 401011, "ticket already used")
	} else if errors.Is(err, gorm.ErrRecordNotFound) {
		happyOysterBusinessError(c, 401010, "ticket is invalid or expired")
	} else {
		happyOysterError(c, http.StatusInternalServerError, "failed to validate ticket")
	}
}

func HappyOysterEnterTravel(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	body, err := happyOysterBody(c)
	if err != nil {
		happyOysterBusinessError(c, 400000, err.Error())
		return
	}
	var req struct {
		Ticket               string          `json:"ticket"`
		MaxExperienceTimeSec json.RawMessage `json:"maxExperienceTimeSec,omitempty"`
		UserAgent            *string         `json:"userAgent,omitempty"`
	}
	if common.Unmarshal(body, &req) != nil {
		happyOysterBusinessError(c, 400000, "invalid JSON body")
		return
	}
	if req.Ticket == "" {
		happyOysterBusinessError(c, 400000, "ticket is required")
		return
	}
	if len(req.Ticket) > 8192 {
		happyOysterBusinessError(c, 400000, "ticket is too long")
		return
	}
	adventure15 := happyOysterRequestModel(c) == constant.HappyOysterAdventure15
	duration := 60
	if adventure15 {
		if req.UserAgent != nil && strings.TrimSpace(*req.UserAgent) == "" {
			happyOysterBusinessError(c, 400000, "userAgent must not be empty")
			return
		}
		if req.MaxExperienceTimeSec != nil {
			// The JSON decoder has already checked the syntax. ParseInt also
			// distinguishes out-of-range integers from strings, floats and null.
			seconds, parseErr := strconv.ParseInt(string(req.MaxExperienceTimeSec), 10, 64)
			if parseErr != nil && !errors.Is(parseErr, strconv.ErrRange) {
				happyOysterBusinessError(c, 400003, "maxExperienceTimeSec must be a JSON integer")
				return
			}
			if seconds < 60 || seconds > 600 {
				happyOysterBusinessError(c, 400004, "maxExperienceTimeSec must be between 60 and 600")
				return
			}
			duration = int(seconds)
		}
	} else if req.MaxExperienceTimeSec != nil {
		if common.Unmarshal(req.MaxExperienceTimeSec, &duration) != nil || (duration != 60 && duration != 90 && duration != 120) {
			happyOysterBusinessError(c, 400000, "maxExperienceTimeSec must be 60, 90, or 120")
			return
		}
	}
	hash := sha256.Sum256([]byte(req.Ticket))
	userId := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	ticketHash := hex.EncodeToString(hash[:])
	ticket, err := model.GetHappyOysterTicket(userId, ticketHash)
	if err != nil {
		happyOysterTicketError(c, err)
		return
	}
	var world model.HappyOysterWorld
	if model.DB.First(&world, ticket.WorldId).Error != nil || world.Deleted || constant.HappyOysterModel(world.Model) != happyOysterRequestModel(c) {
		if happyOysterRequestModel(c) == constant.HappyOysterAdventure15 {
			happyOysterBusinessError(c, 403001, "world is not available to this account or model")
			return
		}
		happyOysterError(c, 404, "world not found")
		return
	}
	if !happyOysterClientTokenAllowsWorld(c, &world) {
		happyOysterError(c, 403, "temporary API key and ticket belong to different channel accounts")
		return
	}
	channel, key, err := happyOysterPinned(c, world.ChannelId, world.ChannelMultiKeyIndex, world.ChannelAccountHash, world.BaseURL)
	if err != nil {
		happyOysterError(c, 503, err.Error())
		return
	}
	info, err := happyOysterRelayInfo(c)
	if err != nil {
		happyOysterError(c, 500, err.Error())
		return
	}
	if happyOysterRequestModel(c) == constant.HappyOysterDirecting {
		duration = 180
	}
	if adventure15 {
		if world.Resolution == "" {
			world.Resolution = "480p"
		} else if world.Resolution != "480p" && world.Resolution != "720p" {
			happyOysterBusinessError(c, 409002, "invalid World resolution")
			return
		}
	}
	c.Set("happyoyster_resolution", world.Resolution)
	quota, err := happyOysterPrice(c, info, channel.Other, world.BaseURL, 0, duration)
	if err != nil {
		happyOysterError(c, 400, err.Error())
		return
	}
	if apiErr := service.PreConsumeBilling(c, quota, info); apiErr != nil {
		happyOysterError(c, apiErr.StatusCode, apiErr.Error())
		return
	}
	ticket, err = model.ClaimHappyOysterTicket(userId, ticketHash)
	if err != nil {
		if info.Billing != nil {
			info.Billing.Refund(c)
		}
		happyOysterTicketError(c, err)
		return
	}
	// Subscription funding may reserve one quota unit even for a zero-price
	// expression. Persist the actual reservation so completion refunds it too.
	quota = info.FinalPreConsumedQuota
	status, payload, envelope, err := happyOysterProxy(c, channel, key, http.MethodPost, "/travels/enter-travel", nil, body)
	if happyOysterRequestModel(c) == constant.HappyOysterDirecting && (err != nil || status >= 500) {
		_, _ = happyOysterLog(c, info, quota, "HappyOyster enter-travel outcome unknown; reconciliation required", world.EncryptedWorldId, "", happyOysterLogPayload{})
		happyOysterError(c, 502, "enter-travel outcome unknown; reconciliation required before retry")
		return
	}
	if err != nil || status < 200 || status >= 300 || !envelope.successful() {
		if info.Billing != nil {
			info.Billing.Refund(c)
		}
		if err != nil {
			happyOysterError(c, 502, err.Error())
			return
		}
		c.Data(status, "application/json", payload)
		return
	}
	var data happyOysterTravelData
	decodeErr := common.Unmarshal(envelope.Data, &data)
	if decodeErr != nil || !data.validForWorld(world.EncryptedWorldId) || !data.matches(world.Model, world.Resolution) {
		_ = service.SettleBilling(c, info, quota)
		logger.LogWarn(c, "HappyOyster enter-travel success response has invalid routing data: decode_error=%t travel_id_length=%d world_id_present=%t world_id_matches=%t", decodeErr != nil, len(data.EncryptedTravelId), data.EncryptedWorldId != "", data.EncryptedWorldId == "" || data.EncryptedWorldId == world.EncryptedWorldId)
		_, _ = happyOysterLog(c, info, quota, "HappyOyster travel returned invalid routing data", world.EncryptedWorldId, "", happyOysterLogPayload{})
		happyOysterError(c, 502, "upstream returned an invalid travel")
		return
	}
	adoptedDuration := duration
	if data.MaxExperienceTimeSec != nil && happyOysterRequestModel(c) != constant.HappyOysterDirecting {
		adoptedDuration = *data.MaxExperienceTimeSec
		valid := adoptedDuration == 60 || adoptedDuration == 90 || adoptedDuration == 120
		if adventure15 {
			valid = adoptedDuration >= 60 && adoptedDuration <= duration
		}
		if !valid {
			_ = service.SettleBilling(c, info, quota)
			_, _ = happyOysterLog(c, info, quota, "HappyOyster travel returned invalid duration", world.EncryptedWorldId, data.EncryptedTravelId, happyOysterLogPayload{})
			happyOysterError(c, 502, "upstream returned an invalid maxExperienceTimeSec")
			return
		}
	}
	snapshot, _ := common.Marshal(info.TieredBillingSnapshot)
	travel := model.HappyOysterTravel{UserId: userId, TokenId: info.TokenId, WorldRecordId: world.Id, EncryptedWorldId: world.EncryptedWorldId, EncryptedTravelId: data.EncryptedTravelId,
		Model: happyOysterRequestModel(c), Resolution: world.Resolution, CreationModel: world.CreationModel,
		ChannelId: world.ChannelId, ChannelMultiKeyIndex: world.ChannelMultiKeyIndex, ChannelAccountHash: world.ChannelAccountHash, BaseURL: world.BaseURL, Status: "pending",
		MaxExperienceSeconds: adoptedDuration, PreConsumedQuota: quota, BillingSource: info.BillingSource, SubscriptionId: info.SubscriptionId, BillingSnapshot: string(snapshot), UsingGroup: info.UsingGroup, SettlementState: model.HappyOysterSettlementPending}
	travel.ClientUserId = common.GetContextKeyString(c, constant.ContextKeyClientUserId)
	travel.ClientScenairo = common.GetContextKeyString(c, constant.ContextKeyClientScenairo)
	travel.ProjectId = common.GetContextKeyInt(c, constant.ContextKeyProjectId)
	if err := model.DB.Create(&travel).Error; err != nil {
		_ = service.SettleBilling(c, info, quota)
		_, _ = happyOysterLog(c, info, quota, "HappyOyster travel routing persistence failure", world.EncryptedWorldId, data.EncryptedTravelId, happyOysterLogPayload{})
		happyOysterError(c, 500, "failed to persist travel routing")
		return
	}
	model.DB.Model(ticket).Updates(map[string]any{"state": model.HappyOysterTicketConsumed, "travel_id": travel.Id, "updated_at": time.Now().Unix()})
	travel.ProjectName, travel.PlanId = happyOysterLog(c, info, quota, "HappyOyster travel pre-consume", world.EncryptedWorldId, travel.EncryptedTravelId, happyOysterLogPayload{})
	model.DB.Model(&travel).Updates(map[string]any{"project_name": travel.ProjectName, "plan_id": travel.PlanId})
	c.Data(status, "application/json", payload)
}

func HappyOysterTravelOperation(c *gin.Context) {
	if _, scoped := happyOysterClientToken(c); scoped && constant.HappyOysterClientScope(happyOysterRequestModel(c), happyOysterRequestPath(c)) == "" {
		happyOysterBusinessError(c, 403003, "temporary API keys cannot call this endpoint")
		return
	}
	userId := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	travelId := c.Query("encryptedTravelId")
	body := []byte(nil)
	var err error
	if c.Request.Method == http.MethodPost {
		body, err = happyOysterBody(c)
		if err != nil {
			happyOysterBusinessError(c, 400000, err.Error())
			return
		}
		var v happyOysterControlRequest
		if common.Unmarshal(body, &v) != nil {
			happyOysterBusinessError(c, 400000, "invalid JSON body")
			return
		}
		travelId = v.EncryptedTravelId
		if happyOysterRequestModel(c) != constant.HappyOysterAdventure {
			if err := v.validate(happyOysterRequestPath(c)); err != nil {
				happyOysterBusinessError(c, 400000, err.Error())
				return
			}
		}
	}
	if happyOysterRequestModel(c) == constant.HappyOysterAdventure15 && len(c.QueryArray("encryptedTravelId")) > 1 {
		happyOysterBusinessError(c, 400000, "duplicate encryptedTravelId")
		return
	}
	if strings.TrimSpace(travelId) == "" || len(travelId) > 512 {
		happyOysterBusinessError(c, 400000, "encryptedTravelId is required and must not exceed 512 characters")
		return
	}
	travel, err := model.GetHappyOysterTravel(userId, travelId, happyOysterRequestModel(c))
	if err != nil {
		if happyOysterRequestModel(c) == constant.HappyOysterAdventure15 {
			happyOysterBusinessError(c, 404000, "travel not found")
			return
		}
		happyOysterError(c, 404, "travel not found")
		return
	}
	if !happyOysterClientTokenAllowsTravel(c, travel) {
		happyOysterError(c, 403, "temporary API key and Travel belong to different channel accounts")
		return
	}
	suffix := happyOysterRequestPath(c)
	if suffix == "/travels/instruct" && travel.Model == constant.HappyOysterAdventure15 && travel.Status != "pending" && travel.Status != "running" {
		happyOysterBusinessError(c, 409000, "travel is not accepting instructions")
		return
	}
	if suffix == "/travels/instruct" && travel.Model == constant.HappyOysterDirecting && travel.CreationModel != "simple" {
		happyOysterBusinessError(c, 403006, "instruction injection requires simple creationModel")
		return
	}
	if suffix == "/travels/update-script" && travel.CreationModel != "scriptlist" {
		happyOysterBusinessError(c, 409000, "script update requires scriptlist creationModel")
		return
	}
	channel, key, err := happyOysterPinned(c, travel.ChannelId, travel.ChannelMultiKeyIndex, travel.ChannelAccountHash, travel.BaseURL)
	if err != nil {
		happyOysterError(c, 503, err.Error())
		return
	}
	// Adventure instructions use upstream idempotency and have no per-command charge.
	if suffix == "/travels/instruct" && travel.Model == constant.HappyOysterDirecting {
		happyOysterInstruct(c, travel, channel, key, body)
		return
	}
	status, payload, envelope, err := happyOysterProxy(c, channel, key, c.Request.Method, suffix, c.Request.URL.Query(), body)
	if err != nil {
		happyOysterError(c, 502, err.Error())
		return
	}
	if status >= 200 && status < 300 && envelope.successful() {
		switch suffix {
		case "/travels/status", "/travels/end":
			var data happyOysterTravelData
			if common.Unmarshal(envelope.Data, &data) == nil {
				applyHappyOysterTravelStatus(c, travel, data)
			}
		case "/travels/artifacts":
			settleHappyOysterArtifacts(c, travel, envelope.Data)
		}
	}
	c.Data(status, "application/json", payload)
}

// applyHappyOysterTravelStatus reports whether polling must fetch the artifacts
// to settle a completed Travel. Foreground requests never block on that fetch.
func applyHappyOysterTravelStatus(ctx context.Context, travel *model.HappyOysterTravel, data happyOysterTravelData) bool {
	if (data.EncryptedTravelId != "" && data.EncryptedTravelId != travel.EncryptedTravelId) ||
		(data.EncryptedWorldId != "" && data.EncryptedWorldId != travel.EncryptedWorldId) ||
		!data.matches(travel.Model, travel.Resolution) {
		return false
	}
	updates := map[string]any{}
	if data.Status != "" {
		updates["status"] = data.Status
	}
	if data.DurationSec != nil && *data.DurationSec >= 0 {
		updates["duration_seconds"], updates["duration_known"] = *data.DurationSec, true
	}
	if data.Status == "failed" {
		updates["error_code"], updates["error_message"] = data.ErrorCode, data.ErrorMessage
	}
	if data.EndedAt != "" {
		updates["ended_at"] = data.EndedAt
	}
	if len(updates) != 0 {
		model.DB.Model(travel).Updates(updates)
	}
	switch data.Status {
	case "failed":
		duration := 0
		if travel.Model != constant.HappyOysterAdventure15 && data.DurationSec != nil {
			duration = *data.DurationSec
		}
		happyOysterSettleTravel(ctx, travel, duration, data.Status)
	case "completed":
		if constant.HappyOysterModel(travel.Model) != constant.HappyOysterAdventure || data.DurationSec == nil {
			return true
		}
		happyOysterSettleTravel(ctx, travel, *data.DurationSec, data.Status)
	}
	return false
}

func settleHappyOysterArtifacts(ctx context.Context, travel *model.HappyOysterTravel, raw json.RawMessage) {
	var data happyOysterArtifactsData
	if common.Unmarshal(raw, &data) != nil || (data.EncryptedTravelId != "" && data.EncryptedTravelId != travel.EncryptedTravelId) {
		return
	}
	original := data.Video.Original
	seconds := original.DurationSec
	if travel.Model == constant.HappyOysterAdventure15 {
		if !data.matches(travel.Model, travel.Resolution) {
			return
		}
		// Billing duration is shared by all renditions. Null means settlement
		// is still pending, even when the playback duration is already known.
		seconds = original.BillingDurationSec
		if seconds == nil || *seconds < 0 || *seconds > travel.MaxExperienceSeconds {
			return
		}
		if original.DurationSec != nil && *original.DurationSec >= 0 {
			travel.DurationSeconds, travel.DurationKnown = *original.DurationSec, true
		}
	}
	if seconds != nil {
		happyOysterSettleTravel(ctx, travel, *seconds, "completed")
	}
}

func happyOysterSettleTravel(ctx context.Context, travel *model.HappyOysterTravel, seconds int, status string) {
	seconds = min(max(seconds, 0), travel.MaxExperienceSeconds)
	var snap billingexpr.BillingSnapshot
	if common.Unmarshal([]byte(travel.BillingSnapshot), &snap) != nil {
		return
	}
	usage := map[string]any{"experience_seconds": seconds}
	if travel.Model == constant.HappyOysterDirecting {
		usage = happyOysterDirectingUsage(travel.Resolution, false, 0, seconds, 0)
	}
	result, _, err := service.EvaluateTaskCompletionUsage(&snap, usage)
	if err != nil || result.Clamp != nil {
		return
	}
	actual := result.ActualQuotaAfterGroup
	delta := actual - travel.PreConsumedQuota
	claimed, err := model.ClaimHappyOysterSettlement(travel.Id)
	if err != nil || !claimed {
		return
	}
	if delta != 0 {
		if travel.BillingSource == service.BillingSourceSubscription && travel.SubscriptionId > 0 {
			err = model.PostConsumeUserSubscriptionDelta(travel.SubscriptionId, int64(delta))
		} else if delta > 0 {
			err = model.DecreaseUserQuota(travel.UserId, delta, false)
		} else {
			err = model.IncreaseUserQuota(travel.UserId, -delta, false)
		}
		if err != nil {
			model.RetryHappyOysterSettlement(travel.Id)
			return
		}
		if token, tokenErr := model.GetTokenById(travel.TokenId); tokenErr == nil {
			if delta > 0 {
				tokenErr = model.DecreaseTokenQuota(travel.TokenId, token.Key, delta)
			} else {
				tokenErr = model.IncreaseTokenQuota(travel.TokenId, token.Key, -delta)
			}
			if tokenErr != nil {
				logger.LogWarn(ctx, fmt.Sprintf("HappyOyster settlement token adjustment failed: travel_id=%d delta=%d: %v", travel.Id, delta, tokenErr))
			}
		} else {
			logger.LogWarn(ctx, fmt.Sprintf("HappyOyster settlement token lookup failed: travel_id=%d token_id=%d: %v", travel.Id, travel.TokenId, tokenErr))
		}
		model.UpdateUserUsedQuota(travel.UserId, delta)
		model.UpdateChannelUsedQuota(travel.ChannelId, delta)
		if travel.ProjectId > 0 && travel.ClientUserId != "" {
			if delta > 0 {
				err = model.IncreaseUsedQuotaByProjectAndUser(travel.ProjectId, travel.PlanId, travel.ClientUserId, delta)
			} else {
				err = model.DecreaseUsedQuotaByProjectAndUser(travel.ProjectId, travel.PlanId, travel.ClientUserId, -delta)
			}
			if err != nil {
				logger.LogWarn(ctx, fmt.Sprintf("HappyOyster settlement project adjustment failed: travel_id=%d project_id=%d delta=%d: %v", travel.Id, travel.ProjectId, delta, err))
			}
		}
	}
	if err := model.FinishHappyOysterSettlement(travel, actual, seconds, status); err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("HappyOyster settlement persistence failed: travel_id=%d: %v", travel.Id, err))
		return
	}
	other := model.NewLogOther()
	other.SetPublic("world_id", travel.EncryptedWorldId)
	other.SetPublic("travel_id", travel.EncryptedTravelId)
	if travel.Model == constant.HappyOysterAdventure15 {
		other.SetPublic("billing_duration_sec", seconds)
		if travel.DurationKnown {
			other.SetPublic("duration_sec", travel.DurationSeconds)
		}
	} else {
		other.SetPublic("duration_sec", seconds)
	}
	other.SetPublic("pre_consumed_quota", travel.PreConsumedQuota)
	other.SetPublic("actual_quota", actual)
	logType, amount := model.LogTypeConsume, delta
	if delta < 0 {
		logType, amount = model.LogTypeRefund, -delta
	}
	if delta != 0 {
		model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{EventID: model.QuotaDataActionID("happyoyster-settlement", fmt.Sprint(travel.Id)), UserId: travel.UserId, LogType: logType, Content: []*common.Message{common.NewMessage("HappyOyster travel settlement")}, ChannelId: travel.ChannelId, ModelName: constant.HappyOysterModel(travel.Model), Quota: amount, TokenId: travel.TokenId, Group: travel.UsingGroup, Other: other, ClientUserId: travel.ClientUserId, ClientScenairo: travel.ClientScenairo, ProjectName: travel.ProjectName, PlanId: travel.PlanId})
	}
}

// RunHappyOysterPollingOnce settles travels even when the client disconnects
// before calling the status or end endpoint.
func RunHappyOysterPollingOnce(ctx context.Context) int {
	processed := 0
	for _, travel := range model.GetUnsettledHappyOysterTravels(100) {
		if ctx.Err() != nil {
			break
		}
		model.DB.Model(&travel).Update("last_polled_at", time.Now().Unix())
		channel, err := model.GetChannelById(travel.ChannelId, true)
		if err != nil || channel.Type != constant.ChannelTypeHappyOyster || channel.Status != common.ChannelStatusEnabled {
			continue
		}
		keys := channel.GetKeys()
		if travel.ChannelMultiKeyIndex < 0 || travel.ChannelMultiKeyIndex >= len(keys) {
			continue
		}
		if channel.ChannelInfo.IsMultiKey {
			if keyStatus, exists := channel.ChannelInfo.MultiKeyStatusList[travel.ChannelMultiKeyIndex]; exists && keyStatus != common.ChannelStatusEnabled {
				continue
			}
		}
		key := keys[travel.ChannelMultiKeyIndex]
		if happyOysterAccountHash(travel.BaseURL, key) != travel.ChannelAccountHash {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/", nil)
		if err != nil {
			continue
		}
		query := url.Values{"encryptedTravelId": []string{travel.EncryptedTravelId}}
		status, payload, err := happyoyster.Do(req, travel.BaseURL, key, channel.GetSetting().Proxy, channel.GetSetting(), http.MethodGet, "/travels/status", query, nil, travel.Model)
		if err != nil || status < 200 || status >= 300 {
			continue
		}
		_, envelope, _, err := decodeHappyOysterResponse(payload)
		if err != nil || !envelope.successful() {
			continue
		}
		var data happyOysterTravelData
		if common.Unmarshal(envelope.Data, &data) != nil {
			continue
		}
		if applyHappyOysterTravelStatus(ctx, &travel, data) {
			artifactStatus, artifactPayload, artifactErr := happyoyster.Do(req, travel.BaseURL, key, channel.GetSetting().Proxy, channel.GetSetting(), http.MethodGet, "/travels/artifacts", query, nil, travel.Model)
			if artifactErr == nil && artifactStatus >= 200 && artifactStatus < 300 {
				_, artifactEnvelope, _, decodeErr := decodeHappyOysterResponse(artifactPayload)
				if decodeErr == nil && artifactEnvelope.successful() {
					settleHappyOysterArtifacts(ctx, &travel, artifactEnvelope.Data)
				}
			}
		}
		processed++
	}
	return processed
}

func HappyOysterListWorlds(c *gin.Context)  { happyOysterList(c, true) }
func HappyOysterListTravels(c *gin.Context) { happyOysterList(c, false) }
func happyOysterList(c *gin.Context, worlds bool) {
	if _, scoped := happyOysterClientToken(c); scoped {
		happyOysterBusinessError(c, 403003, "temporary API keys cannot call this endpoint")
		return
	}
	if requested, present := c.GetQuery("model"); present && happyOysterRequestModel(c) == constant.HappyOysterAdventure15 && requested != constant.HappyOysterAdventure15 {
		happyOysterBusinessError(c, 400000, "model must match the Adventure endpoint")
		return
	}
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil {
		happyOysterBusinessError(c, 400000, "page must be an integer")
		return
	}
	size, err := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	if err != nil {
		happyOysterBusinessError(c, 400000, "pageSize must be an integer")
		return
	}
	page = max(page, 1)
	if size <= 0 {
		size = 20
	} else {
		size = min(size, 100)
	}
	userId := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	if worlds {
		mode := 1
		if happyOysterRequestModel(c) == constant.HappyOysterDirecting {
			mode = 2
		}
		if requested := c.Query("mode"); requested != "" && requested != strconv.Itoa(mode) {
			happyOysterBusinessError(c, 400000, fmt.Sprintf("mode must be %d for this model", mode))
			return
		}
		rows, total, err := model.ListHappyOysterWorlds(userId, page, size, c.Query("status"), happyOysterRequestModel(c))
		if err != nil {
			happyOysterError(c, 500, err.Error())
			return
		}
		items := make([]gin.H, 0, len(rows))
		for _, row := range rows {
			var perspective, upload any = row.Perspective, row.UploadMode
			if mode == 2 {
				perspective, upload = nil, nil
			}
			item := gin.H{"encryptedWorldId": row.EncryptedWorldId, "name": row.Name, "status": row.Status, "mode": mode, "previewUrl": nil, "createdAt": time.Unix(row.CreatedAt, 0).UTC().Format(time.RFC3339), "perspective": perspective, "creationModel": row.CreationModel, "uploadMode": upload}
			if row.Model == constant.HappyOysterAdventure15 {
				item["model"], item["resolution"] = row.Model, nil
				if row.Resolution != "" {
					item["resolution"] = row.Resolution
				}
			}
			items = append(items, item)
		}
		c.JSON(200, gin.H{"code": 0, "message": nil, "data": gin.H{"items": items, "pagination": gin.H{"page": page, "pageSize": size, "total": total, "hasMore": int64(page*size) < total}}})
		return
	}
	if c.Query("mode") != "" {
		happyOysterBusinessError(c, 400000, "mode is not supported by the travel list endpoint")
		return
	}
	if worldId := c.Query("encryptedWorldId"); worldId != "" {
		if len(worldId) > 512 {
			happyOysterBusinessError(c, 400000, "encryptedWorldId is too long")
			return
		}
		if _, err := model.GetHappyOysterWorld(userId, worldId, happyOysterRequestModel(c)); err != nil {
			if happyOysterRequestModel(c) == constant.HappyOysterAdventure15 {
				happyOysterBusinessError(c, 403001, "world is not available to this account or model")
				return
			}
			happyOysterError(c, 403, "world is not available to this account")
			return
		}
	}
	rows, total, err := model.ListHappyOysterTravels(userId, page, size, c.Query("status"), c.Query("encryptedWorldId"), happyOysterRequestModel(c))
	if err != nil {
		happyOysterError(c, 500, err.Error())
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		var endedAt any
		var duration any
		if row.EndedAt != "" {
			endedAt = row.EndedAt
		}
		if row.DurationKnown || row.DurationSeconds > 0 {
			duration = row.DurationSeconds
		}
		mode := 1
		if row.Model == constant.HappyOysterDirecting {
			mode = 2
		}
		item := gin.H{"encryptedTravelId": row.EncryptedTravelId, "status": row.Status, "mode": mode, "encryptedWorldId": row.EncryptedWorldId, "durationSec": duration, "createdAt": time.Unix(row.CreatedAt, 0).UTC().Format(time.RFC3339), "endedAt": endedAt}
		if row.Model == constant.HappyOysterAdventure15 {
			item["model"], item["billingDurationSec"] = row.Model, row.BillingDurationSeconds
			if row.Status != "completed" {
				item["durationSec"] = nil
			}
		}
		if row.Status == "failed" {
			item["errorCode"], item["errorMessage"] = row.ErrorCode, row.ErrorMessage
		}
		items = append(items, item)
	}
	c.JSON(200, gin.H{"code": 0, "message": nil, "data": gin.H{"items": items, "pagination": gin.H{"page": page, "pageSize": size, "total": total, "hasMore": int64(page*size) < total}}})
}

func HappyOysterIssueTemporaryAPIKey(c *gin.Context) {
	expireIn := 60
	if raw := c.Query("expire_in_seconds"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			happyOysterError(c, http.StatusBadRequest, "expire_in_seconds must be an integer between 1 and 1800")
			return
		}
		expireIn = parsed
	}
	if expireIn < 1 || expireIn > 1800 {
		happyOysterError(c, http.StatusBadRequest, "expire_in_seconds must be between 1 and 1800")
		return
	}
	if common.GetContextKeyInt(c, constant.ContextKeyChannelType) != constant.ChannelTypeHappyOyster {
		happyOysterError(c, http.StatusBadRequest, "selected channel is not HappyOyster")
		return
	}
	channelId := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	channel, err := model.GetChannelById(channelId, true)
	if err != nil {
		happyOysterError(c, http.StatusBadGateway, err.Error())
		return
	}
	key := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	baseURL := common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl)
	if _, err := resolveHappyOysterWorkspace(channel.Other, baseURL); err != nil {
		happyOysterError(c, http.StatusBadRequest, err.Error())
		return
	}
	status, payload, err := happyoyster.GenerateTemporaryAPIKey(c.Request, baseURL, key, channel.GetSetting().Proxy, channel.GetSetting(), expireIn)
	if err != nil {
		happyOysterError(c, http.StatusBadGateway, err.Error())
		return
	}
	if status < 200 || status >= 300 {
		c.Data(status, "application/json", payload)
		return
	}
	var response struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if common.Unmarshal(payload, &response) != nil || !strings.HasPrefix(response.Token, "st-") || response.ExpiresAt <= time.Now().Unix() {
		happyOysterError(c, http.StatusBadGateway, "upstream returned an invalid temporary API key")
		return
	}
	sum := sha256.Sum256([]byte(response.Token))
	record := model.HappyOysterClientToken{
		Model:     happyOysterRequestModel(c),
		TokenHash: hex.EncodeToString(sum[:]), UserId: common.GetContextKeyInt(c, constant.ContextKeyUserId), TokenId: common.GetContextKeyInt(c, constant.ContextKeyTokenId),
		ChannelId: channelId, ChannelMultiKeyIndex: common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex), ChannelAccountHash: happyOysterAccountHash(baseURL, key),
		BaseURL: baseURL, Scopes: "world:build-status,travel:enter,travel:status,travel:end", ExpiresAt: response.ExpiresAt,
	}
	if record.Model == constant.HappyOysterAdventure15 {
		record.Scopes += ",travel:instruct"
	}
	if record.Model == constant.HappyOysterDirecting {
		record.Scopes += ",travel:rewind,travel:pause,travel:resume,travel:instruct,travel:update-script"
	}
	if model.DB.Create(&record).Error != nil {
		happyOysterError(c, http.StatusInternalServerError, "failed to persist temporary API key")
		return
	}
	logger.LogInfo(c, fmt.Sprintf("HappyOyster temporary API key issued: user_id=%d token_id=%d channel_id=%d expires_at=%d", record.UserId, record.TokenId, record.ChannelId, record.ExpiresAt))
	c.Header("Cache-Control", "no-store")
	c.Data(status, "application/json", payload)
}

func happyOysterLog(c *gin.Context, info *relaycommon.RelayInfo, quota int, content, worldId, travelId string, payload happyOysterLogPayload) (string, int) {
	happyOysterModel := happyOysterRequestModel(c)
	other := model.NewLogOther()
	protocol := "happyoyster-adventure"
	if happyOysterModel == constant.HappyOysterDirecting {
		protocol = "happyoyster-directing"
	}
	other.SetPublic("protocol", protocol)
	other.SetPublic("world_id", worldId)
	if travelId != "" {
		other.SetPublic("travel_id", travelId)
	}
	if info.TieredBillingSnapshot != nil {
		other.SetPublic("billing_mode", "tiered_expr")
		other.SetPublic("matched_tier", info.TieredBillingSnapshot.EstimatedTier)
		other.SetPublic("usage_facts", info.TieredBillingSnapshot.UsageFacts)
	}
	service.AttachQuotaSaturation(c, info, other)
	projectName, planId, _ := service.TrackProjectConsumption(c, quota)
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{ChannelId: info.ChannelId, ModelName: happyOysterModel, TokenName: c.GetString("token_name"), Quota: quota, Content: []*common.Message{common.NewMessage(content)}, TokenId: info.TokenId, Group: info.UsingGroup, Other: other, Request: payload.Request, Response: payload.Response, RequestId: c.GetString(common.RequestIdKey), ClientUserId: common.GetContextKeyString(c, constant.ContextKeyClientUserId), ClientScenairo: common.GetContextKeyString(c, constant.ContextKeyClientScenairo), ProjectName: projectName, PlanId: planId})
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
	model.UpdateChannelUsedQuota(info.ChannelId, quota)
	return projectName, planId
}
