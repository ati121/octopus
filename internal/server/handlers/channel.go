package handlers

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bestruirui/octopus/internal/apperror"
	"github.com/bestruirui/octopus/internal/helper"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/server/middleware"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/server/router"
	"github.com/bestruirui/octopus/internal/task"
	"github.com/bestruirui/octopus/internal/utils/safe"
	"github.com/dlclark/regexp2"
	"github.com/gin-gonic/gin"
)

func init() {
	router.NewGroupRouter("/api/v1/channel").
		Use(middleware.Auth()).
		Use(middleware.RequireJSON()).
		AddRoute(
			router.NewRoute("/list", http.MethodGet).
				Handle(listChannel),
		).
		AddRoute(
			router.NewRoute("/create", http.MethodPost).
				Handle(createChannel),
		).
		AddRoute(
			router.NewRoute("/update", http.MethodPost).
				Handle(updateChannel),
		).
		AddRoute(
			router.NewRoute("/enable", http.MethodPost).
				Handle(enableChannel),
		).
		AddRoute(
			router.NewRoute("/delete/:id", http.MethodDelete).
				Handle(deleteChannel),
		).
		AddRoute(
			router.NewRoute("/fetch-model", http.MethodPost).
				Handle(fetchModel),
		).
		AddRoute(
			router.NewRoute("/test-url", http.MethodPost).
				Handle(testChannelURL),
		)
	router.NewGroupRouter("/api/v1/channel").
		Use(middleware.Auth()).
		AddRoute(
			router.NewRoute("/sync", http.MethodPost).
				Handle(syncChannel),
		).
		AddRoute(
			router.NewRoute("/last-sync-time", http.MethodGet).
				Handle(getLastSyncTime),
		)
}

func listChannel(c *gin.Context) {
	channels, err := op.ChannelList(c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	channelIDs := make([]int, 0, len(channels))
	for _, channel := range channels {
		channelIDs = append(channelIDs, channel.ID)
	}
	bindingMap, err := op.SiteChannelBindingMapByChannelIDs(channelIDs, c.Request.Context())
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	for i, channel := range channels {
		stats := op.StatsChannelGet(channel.ID)
		channels[i].Stats = &stats
		if binding, ok := bindingMap[channel.ID]; ok {
			channels[i].Managed = true
			channels[i].ManagedSource = &model.ManagedChannelSource{
				SiteID:          binding.SiteID,
				SiteAccountID:   binding.SiteAccountID,
				SiteUserGroupID: binding.SiteUserGroupID,
				GroupKey:        binding.GroupKey,
			}
		}
	}
	resp.Success(c, channels)
}

func createChannel(c *gin.Context) {
	var channel model.Channel
	if err := c.ShouldBindJSON(&channel); err != nil {
		resp.InvalidJSON(c)
		return
	}
	if len(channel.Keys) != 1 || strings.TrimSpace(channel.Keys[0].ChannelKey) == "" || channel.RoundRobin {
		resp.InvalidParam(c)
		return
	}
	if err := channel.ValidateFailover(); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateChannelModelSync(channel.MatchRegex, &channel.ModelListPath); err != nil {
		respondChannelValidationFailed(c, err)
		return
	}
	if _, err := model.NormalizeEndpointPath(channel.EndpointPath); err != nil {
		respondChannelValidationFailed(c, err)
		return
	}
	if !channel.RedactMode.Valid() {
		respondChannelValidationFailed(c, apperror.New(apperror.CodeCommonValidationFailed, "invalid redact_mode"))
		return
	}
	channel.RedactMode = channel.RedactMode.Normalize()
	modelTypes, err := channel.ModelTypes.Normalize()
	if err != nil {
		respondChannelValidationFailed(c, err)
		return
	}
	channel.ModelTypes = modelTypes
	if channel.ProxyMode == "" {
		channel.ProxyMode = model.ProxyUsageModeDirect
	}
	if err := channel.ProxyMode.Validate(false); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	if channel.ProxyMode == model.ProxyUsageModePool && (channel.ProxyConfigID == nil || *channel.ProxyConfigID <= 0) {
		resp.Error(c, http.StatusBadRequest, "proxy config id is required when proxy mode is pool")
		return
	}
	if channel.ProxyMode == model.ProxyUsageModePool {
		if _, err := op.ProxyURLForConfig(*channel.ProxyConfigID, c.Request.Context()); err != nil {
			resp.Error(c, http.StatusBadRequest, err.Error())
			return
		}
	}
	if channel.ProxyMode != model.ProxyUsageModePool {
		channel.ProxyConfigID = nil
	}
	proxyURL, err := model.NormalizeCustomProxyURL(channel.ProxyMode, channel.ProxyURL)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	channel.ProxyURL = proxyURL
	// 新建渠道未指定自动分组时沿用顶部的全局默认模式；想让某个渠道不参与自动分组，
	// 创建后在自动分组对话框里改回「关闭」即可。
	channel.AutoGroup = op.DefaultChannelAutoGroup(channel.AutoGroup)
	if err := op.ChannelCreate(&channel, c.Request.Context()); err != nil {
		resp.ErrorWithAppError(c, http.StatusInternalServerError, channelError(codeChannelCreateFailed, "channel create failed", err))
		return
	}
	stats := op.StatsChannelGet(channel.ID)
	channel.Stats = &stats
	createdChannel := channel
	safe.Go("channel-create-postprocess", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		helper.ChannelAutoGroup(&createdChannel, ctx)
	})
	resp.Success(c, channel)
}

func updateChannel(c *gin.Context) {
	var req model.ChannelUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.InvalidJSON(c)
		return
	}
	if req.RoundRobin != nil && *req.RoundRobin {
		resp.InvalidParam(c)
		return
	}
	if len(req.KeysToAdd) > 1 || len(req.KeysToAdd) == 1 && strings.TrimSpace(req.KeysToAdd[0].ChannelKey) == "" {
		resp.InvalidParam(c)
		return
	}
	if err := validateChannelModelSync(req.MatchRegex, req.ModelListPath); err != nil {
		respondChannelValidationFailed(c, err)
		return
	}
	if req.EndpointPath != nil {
		if _, err := model.NormalizeEndpointPath(*req.EndpointPath); err != nil {
			respondChannelValidationFailed(c, err)
			return
		}
	}
	if req.RedactMode != nil {
		if !req.RedactMode.Valid() {
			respondChannelValidationFailed(c, apperror.New(apperror.CodeCommonValidationFailed, "invalid redact_mode"))
			return
		}
		normalized := req.RedactMode.Normalize()
		req.RedactMode = &normalized
	}
	if req.ModelTypes != nil {
		modelTypes, err := req.ModelTypes.Normalize()
		if err != nil {
			respondChannelValidationFailed(c, err)
			return
		}
		req.ModelTypes = &modelTypes
	}
	channel, err := op.ChannelUpdateManual(&req, c.Request.Context())
	if errors.Is(err, op.ErrInvalidChannelLines) {
		respondChannelValidationFailed(c, err)
		return
	}
	if err != nil {
		resp.ErrorWithAppError(c, http.StatusInternalServerError, channelError(codeChannelUpdateFailed, "channel update failed", err))
		return
	}
	stats := op.StatsChannelGet(channel.ID)
	channel.Stats = &stats
	updatedChannel := *channel
	safe.Go("channel-update-postprocess", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		helper.ChannelAutoGroup(&updatedChannel, ctx)
	})
	resp.Success(c, channel)
}

func enableChannel(c *gin.Context) {
	var request struct {
		ID      int  `json:"id"`
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		resp.InvalidJSON(c)
		return
	}
	if err := op.ChannelEnabled(request.ID, request.Enabled, c.Request.Context()); err != nil {
		resp.ErrorWithAppError(c, http.StatusInternalServerError, channelError(codeChannelUpdateFailed, "channel update failed", err))
		return
	}
	resp.Success(c, nil)
}

func deleteChannel(c *gin.Context) {
	id := c.Param("id")
	idNum, err := strconv.Atoi(id)
	if err != nil {
		resp.InvalidParam(c)
		return
	}
	if err := op.ChannelDel(idNum, c.Request.Context()); err != nil {
		resp.ErrorWithAppError(c, http.StatusInternalServerError, channelError(codeChannelDeleteFailed, "channel delete failed", err))
		return
	}
	resp.Success(c, nil)
}
func fetchModel(c *gin.Context) {
	var request model.Channel
	if err := c.ShouldBindJSON(&request); err != nil {
		resp.InvalidJSON(c)
		return
	}
	if err := validateChannelModelSync(request.MatchRegex, &request.ModelListPath); err != nil {
		respondChannelValidationFailed(c, err)
		return
	}
	models, err := helper.FetchModels(c.Request.Context(), request)
	if err != nil {
		resp.ErrorWithAppError(c, http.StatusInternalServerError, channelError(codeChannelFetchModelsFailed, "channel fetch models failed", err))
		return
	}
	resp.Success(c, models)
}

func testChannelURL(c *gin.Context) {
	var request struct {
		URL              string               `json:"url" binding:"required,max=4096"`
		AllowPrivateTest bool                 `json:"allow_private_test"`
		ProxyMode        model.ProxyUsageMode `json:"proxy_mode"`
		ProxyConfigID    *int                 `json:"proxy_config_id"`
		ProxyURL         string               `json:"proxy_url"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		resp.InvalidJSON(c)
		return
	}
	if request.ProxyMode == "" {
		request.ProxyMode = model.ProxyUsageModeDirect
	}
	proxyURL, err := model.NormalizeCustomProxyURL(request.ProxyMode, request.ProxyURL)
	if err != nil || request.ProxyMode.Validate(false) != nil {
		resp.InvalidParam(c)
		return
	}
	channel := &model.Channel{
		ProxyMode: request.ProxyMode, ProxyConfigID: request.ProxyConfigID, ProxyURL: proxyURL,
		AllowPrivateTest: request.AllowPrivateTest,
	}
	ms, err := helper.TestChannelURL(c.Request.Context(), channel, strings.TrimSpace(request.URL))
	if err != nil {
		// Keep addresses, proxy credentials and transport errors out of the response.
		var networkErr net.Error
		timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkErr) && networkErr.Timeout())
		result := gin.H{"success": false, "timeout": timedOut}
		switch {
		case errors.Is(err, op.ErrPrivateTestTarget):
			result["reason"] = "private"
		case errors.Is(err, op.ErrBlockedTestTarget):
			result["reason"] = "blocked"
		}
		resp.Success(c, result)
		return
	}
	resp.Success(c, gin.H{"success": true, "duration_ms": ms})
}

func validateChannelModelSync(matchRegex, modelListPath *string) error {
	if modelListPath != nil {
		if _, err := model.NormalizeModelListPath(*modelListPath); err != nil {
			return err
		}
	}
	return validateChannelMatchRegex(matchRegex)
}

// validateChannelMatchRegex 校验同步过滤正则。写错的正则会让 helper.FetchModels 每轮
// 自动同步都直接返回错误，渠道从此静默不再同步，因此在入口就挡掉。
func validateChannelMatchRegex(matchRegex *string) error {
	if matchRegex == nil || strings.TrimSpace(*matchRegex) == "" {
		return nil
	}
	_, err := regexp2.Compile(*matchRegex, regexp2.ECMAScript)
	return err
}

func respondChannelValidationFailed(c *gin.Context, err error) {
	resp.ErrorWithAppError(c, http.StatusBadRequest, apperror.New(apperror.CodeCommonValidationFailed, err.Error()).WithStatus(http.StatusBadRequest))
}

func syncChannel(c *gin.Context) {
	result, err := task.SyncModels()
	switch {
	case errors.Is(err, task.ErrSyncModelsBusy):
		resp.Error(c, http.StatusConflict, "channel sync already running")
	case err != nil:
		resp.Error(c, http.StatusInternalServerError, "failed to list channels")
	case result.Succeeded == 0 && result.Failed > 0:
		resp.Error(c, http.StatusBadGateway, "all channel syncs failed")
	default:
		resp.Success(c, result)
	}
}

func getLastSyncTime(c *gin.Context) {
	time := task.GetLastSyncModelsTime()
	resp.Success(c, time)
}
