package controller

import (
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func ListStoredOptions(c *gin.Context) {
	page := common.GetPageQuery(c)
	var filter struct {
		Keyword string `json:"keyword"`
	}
	if err := common.DecodeJson(c.Request.Body, &filter); err != nil || page.PageSize < 1 {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	c.Header("Cache-Control", "no-store")
	if err := model.SearchStoredOptions(c.Request.Context(), filter.Keyword, page); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, page)
}

func ChangeStoredOption(c *gin.Context) {
	var entry struct {
		Key   string  `json:"key"`
		Value *string `json:"value"`
	}
	create := c.Request.Method == http.MethodPost
	remove := c.Request.Method == http.MethodDelete
	if err := common.DecodeJson(c.Request.Body, &entry); err != nil || strings.TrimSpace(entry.Key) == "" || (!remove && entry.Value == nil) {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	grouped := model.IsGroupedOption(entry.Key)
	if model.IsManagedOption(entry.Key) || (grouped && (remove || create)) {
		common.ApiErrorStatus(c, http.StatusBadRequest, model.ErrOptionManaged)
		return
	}
	value, builtin := model.StoredOptionDefault(entry.Key)
	if remove {
		entry.Value = nil
	} else {
		value = *entry.Value
	}
	if (!remove || builtin) && !validateOptionUpdate(c, entry.Key, value) {
		return
	}
	if grouped {
		var stored model.Option
		err := model.DB.WithContext(c.Request.Context()).Select("key").Where(map[string]any{"key": entry.Key}).Take(&stored).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && stored.Key != entry.Key) {
			common.ApiErrorStatus(c, http.StatusNotFound, model.ErrOptionMissing)
			return
		}
		if err != nil {
			common.ApiError(c, err)
			return
		}
		saveOptionUpdate(c, entry.Key, value)
		return
	}
	if err := model.ChangeStoredOption(c.Request.Context(), entry.Key, entry.Value, create); err != nil {
		switch {
		case errors.Is(err, model.ErrOptionMissing):
			common.ApiErrorStatus(c, http.StatusNotFound, model.ErrOptionMissing)
		case errors.Is(err, model.ErrOptionExists):
			common.ApiErrorStatus(c, http.StatusConflict, model.ErrOptionExists)
		default:
			common.ApiError(c, err)
		}
		return
	}
	action := "option.update"
	if create {
		action = "option.create"
	} else if remove {
		action = "option.delete"
	}
	recordManageAudit(c, action, map[string]any{"key": entry.Key})
	common.ApiSuccess(c, nil)
}
