package controller

import (
	"maps"
	"math"

	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		// The pricing cache is shared by all viewers.
		groups := make([]string, 0, len(item.EnableGroup))
		for _, group := range item.EnableGroup {
			if _, ok := usableGroup[group]; ok || group == "all" {
				groups = append(groups, group)
			}
		}
		if len(groups) > 0 {
			item.EnableGroup = groups
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func GetPricing(c *gin.Context) {
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	usableGroup := service.GetUserUsableGroups(userGroup)
	pricing := filterPricingByUsableGroups(model.GetPricing(), usableGroup)
	groupRatio := ratio_setting.GetGroupRatioCopy()
	for group := range groupRatio {
		if _, ok := usableGroup[group]; !ok {
			delete(groupRatio, group)
			continue
		}
		if userGroup != "" {
			if ratio, ok := ratio_setting.GetGroupGroupRatio(userGroup, group); ok {
				groupRatio[group] = ratio
			}
		}
	}

	c.JSON(200, gin.H{
		"success":            true,
		"data":               pricing,
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatio,
		"usable_group":       usableGroup,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroup(userGroup),
		"model_order":        service.BuildModelSquareOrder(pricing),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

type modelSquareUsage struct {
	ModelName  string `json:"model_name"`
	Icon       string `json:"icon,omitempty"`
	VendorName string `json:"vendor_name,omitempty"`
	VendorIcon string `json:"vendor_icon,omitempty"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
}

// GetModelSquareUsage lists every model of the model square, whichever group
// can see it, with its usage for the order preview.
func GetModelSquareUsage(c *gin.Context) {
	days := c.DefaultQuery("days", "7")
	if err := operation_setting.ValidateModelSquareOption("model_square_setting.sort_days", days); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, err)
		return
	}
	dayCount, _ := strconv.Atoi(days)
	totals, err := service.GetModelUsageTotals(dayCount)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	usage := make(map[string]model.ModelUsageTotal, len(totals))
	for _, total := range totals {
		usage[total.ModelName] = total
	}
	pricing := model.GetPricing()
	vendors := make(map[int]model.PricingVendor)
	for _, vendor := range model.GetVendors() {
		vendors[vendor.ID] = vendor
	}
	rows := make([]modelSquareUsage, 0, len(pricing))
	for _, item := range pricing {
		vendor := vendors[item.VendorID]
		total := usage[item.ModelName]
		rows = append(rows, modelSquareUsage{
			ModelName:  item.ModelName,
			Icon:       item.Icon,
			VendorName: vendor.Name,
			VendorIcon: vendor.Icon,
			Requests:   total.Requests,
			Tokens:     total.Tokens,
		})
	}
	common.ApiSuccess(c, rows)
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccessT(c, "Model ratios reset", nil)
}

// 倍率消噪的容差。
//
// 价格中心前端提交的美金价已按 6 位小数量化，再经 ratio = 价/2、cacheRatio = 缓存价/输入价
// 这类除法后会残留浮点噪声（例如缓存倍率算出 0.100000136 而非 0.1），
// 这些噪声会原样落库并在页面上反显成 2.000002 之类的脏数字。
//
// 容差同时受相对与绝对两个上限约束，取更严的那个：
//   - 相对上限保证小数值不会被吸附到量级不同的数字上；
//   - 绝对上限锚定前端 6 位量化的步长，保证大数值不会产生肉眼可见的漂移
//     （只用相对上限时，倍率 73.529412 会被吸附成 73.529，反显就变成 ¥999.99）。
const (
	ratioSnapRelTolerance = 1e-5
	ratioSnapAbsTolerance = 1e-6
)

// snapRatio 消除倍率里的浮点噪声：在误差不超过容差的前提下，
// 把数值吸附到位数最短的等价小数（0.100000136 -> 0.1）。
//
// 注意这不是「保留 N 位小数」——误差超出容差时原样保留，
// 所以 0.075 不会被压成 0.08、0.001 不会被压成 0，实际计费不受影响。
func snapRatio(x float64) float64 {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	tol := math.Min(math.Abs(x)*ratioSnapRelTolerance, ratioSnapAbsTolerance)
	for d := 0; d <= 6; d++ {
		p := math.Pow(10, float64(d))
		c := math.Round(x*p) / p
		if c != 0 && math.Abs(c-x) <= tol {
			return c
		}
	}
	return x
}

type updateModelPricingRequest struct {
	ModelName        string  `json:"model_name"`
	IsPerCall        bool    `json:"is_per_call"`        // true=按次计费
	InputPrice       float64 `json:"input_price"`        // 按量：输入 $/1M tokens
	OutputPrice      float64 `json:"output_price"`       // 按量：输出 $/1M tokens
	PerCallPrice     float64 `json:"per_call_price"`     // 按次：$/次
	CacheReadPrice   float64 `json:"cache_read_price"`   // 按量：缓存读取 $/1M tokens
	CacheCreatePrice float64 `json:"cache_create_price"` // 按量：缓存创建 $/1M tokens
}

// UpdateModelPricing PUT /api/pricing/model —— 行内即时保存单个模型的官方价格。
// 前端传美金价，后端换算成倍率（ratio = 输入价/2，completion = 输出价/输入价，
// cacheRatio = 缓存读取价/输入价，createCacheRatio = 缓存创建价/输入价）并落库，
// 同时记录修改时间。root only。
func UpdateModelPricing(c *gin.Context) {
	var req updateModelPricingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	req.ModelName = strings.TrimSpace(req.ModelName)
	if req.ModelName == "" {
		c.JSON(200, gin.H{"success": false, "message": "模型名称不能为空"})
		return
	}
	if req.InputPrice < 0 || req.OutputPrice < 0 || req.PerCallPrice < 0 ||
		req.CacheReadPrice < 0 || req.CacheCreatePrice < 0 {
		c.JSON(200, gin.H{"success": false, "message": "价格不能为负数"})
		return
	}

	snapshot, err := model.GetModelPricingSnapshot([]string{req.ModelName})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	entry := snapshot.Entries[0]
	price := maps.Clone(entry.Configured)
	for _, key := range []string{"ModelPrice", "ModelRatio", "CompletionRatio", "CacheRatio", "CreateCacheRatio", "billing_setting.billing_mode", "billing_setting.billing_expr"} {
		delete(price, key)
	}
	if req.IsPerCall {
		price["ModelPrice"] = snapRatio(req.PerCallPrice)
	} else {
		price["ModelRatio"] = snapRatio(req.InputPrice / 2)
		completion := 1.0
		if req.InputPrice > 0 {
			completion = req.OutputPrice / req.InputPrice
			if req.CacheReadPrice > 0 {
				price["CacheRatio"] = snapRatio(req.CacheReadPrice / req.InputPrice)
			}
			if req.CacheCreatePrice > 0 {
				price["CreateCacheRatio"] = snapRatio(req.CacheCreatePrice / req.InputPrice)
			}
		}
		price["CompletionRatio"] = snapRatio(completion)
	}
	now := time.Now().Unix()
	err = model.UpdateModelPricing([]model.ModelPricingChange{{ModelName: req.ModelName, ExpectedVersion: entry.Version, Pricing: price, ClearLegacyTiers: true}})
	if err != nil {
		c.JSON(200, gin.H{"success": false, "message": err.Error()})
		return
	}

	c.JSON(200, gin.H{
		"success": true,
		"message": "",
		"data":    gin.H{"updated_at": now},
	})
}

// DeleteModelPricing DELETE /api/pricing/model?model_name= —— 删除某模型的官方价格。root only。
func DeleteModelPricing(c *gin.Context) {
	modelName := strings.TrimSpace(c.Query("model_name"))
	if modelName == "" {
		c.JSON(200, gin.H{"success": false, "message": "模型名称不能为空"})
		return
	}
	snapshot, err := model.GetModelPricingSnapshot([]string{modelName})
	if err == nil {
		err = model.UpdateModelPricing([]model.ModelPricingChange{{ModelName: modelName, ExpectedVersion: snapshot.Entries[0].Version, Operation: "delete"}})
	}
	if err != nil {
		c.JSON(200, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true, "message": ""})
}

type migrateTieredModelPricingRequest struct {
	Publish         *model.PricePublishOptions `json:"publish"`
	ExpectedVersion string                     `json:"expected_version"`
	ModelName       string                     `json:"model_name"`
}

// MigrateTieredModelPricing converts one legacy TieredPrice entry into the
// active billing expression engine and removes the legacy entry atomically.
func MigrateTieredModelPricing(c *gin.Context) {
	var req migrateTieredModelPricingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"success": false, "message": "无效的参数"})
		return
	}
	req.ModelName = strings.TrimSpace(req.ModelName)
	snapshot, err := model.GetModelPricingSnapshot([]string{req.ModelName})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	entry := snapshot.Entries[0]
	// Retried publications must use the original command even after migration
	// removed the legacy tiers. Capture conversion in the locked mutation.
	version := req.ExpectedVersion
	if version == "" {
		version = entry.Version
	}
	change := model.ModelPricingChange{ModelName: req.ModelName, ExpectedVersion: version, Operation: "migrate"}
	id, err := model.SavePricingChanges(c.GetInt("id"), []model.ModelPricingChange{change}, req.Publish, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	expr, _ := billing_setting.GetBillingExpr(req.ModelName)
	common.ApiSuccess(c, gin.H{"billing_expr": expr, "updated_at": time.Now().Unix(), "publication_id": id})
}
