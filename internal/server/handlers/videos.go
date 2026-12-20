package handlers

import (
	"net/http"

	"github.com/bestruirui/octopus/internal/relay"
	"github.com/bestruirui/octopus/internal/server/middleware"
	"github.com/bestruirui/octopus/internal/server/router"
)

func init() {
	router.NewGroupRouter("/v1").Use(middleware.APIKeyAuth()).
		AddRoute(router.NewRoute("/videos", http.MethodPost).Handle(relay.CreateVideo)).
		AddRoute(router.NewRoute("/videos/:video_id", http.MethodGet).Handle(relay.VideoTask)).
		AddRoute(router.NewRoute("/videos/:video_id", http.MethodDelete).Handle(relay.VideoTask)).
		AddRoute(router.NewRoute("/videos/:video_id/content", http.MethodGet).Handle(relay.VideoContent)).
		AddRoute(router.NewRoute("/videos/:video_id/content", http.MethodHead).Handle(relay.VideoContent))
}
