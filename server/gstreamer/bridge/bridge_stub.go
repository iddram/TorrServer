//go:build !gst

package bridge

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"server/ffhls"
	"server/settings"
)

var manager *ffhls.Manager

// SetupRoute registers the /gst/... endpoints backed by plain ffmpeg
// (see server/ffhls) in builds that do not include GStreamer.
func SetupRoute(route gin.IRouter) {
	if manager == nil {
		cfg := ffhls.Config{BaseURL: settings.LoopbackBaseURL}
		if settings.Args != nil && settings.Args.Path != "" {
			cfg.ExtraDirs = []string{settings.Args.Path}
		}
		manager = ffhls.New(cfg)
		manager.EnsureFFmpeg() // downloads a static ffmpeg in the background if there is none
	}
	route.GET("/gst/echo", gin.WrapF(manager.Echo))
	route.GET("/gst/remove", gin.WrapF(manager.RemoveHandler))
	route.GET("/gst/status", gin.WrapF(manager.Status))
	route.GET("/gst/:hash/master.m3u8", func(c *gin.Context) {
		manager.Master(c.Writer, c.Request, c.Param("hash"))
	})
	route.GET("/gst/:hash/video.m3u8", func(c *gin.Context) {
		manager.Video(c.Writer, c.Request, c.Param("hash"))
	})
	route.GET("/gst/:hash/audio/*name", func(c *gin.Context) {
		manager.Audio(c.Writer, c.Request, c.Param("hash"), c.Param("name"))
	})
	route.GET("/gst/:hash/subs/*name", func(c *gin.Context) {
		manager.Sub(c.Writer, c.Request, c.Param("hash"), c.Param("name"))
	})
	route.GET("/gst/:hash/init.mp4", func(c *gin.Context) {
		manager.File(c.Writer, c.Request, c.Param("hash"), "init.mp4")
	})
	route.GET("/gst/:hash/seg/*segment", func(c *gin.Context) {
		manager.File(c.Writer, c.Request, c.Param("hash"), "seg"+c.Param("segment"))
	})
	route.GET("/gst/:hash/heartbeat", func(c *gin.Context) { c.Status(http.StatusOK) })
}

func BuiltIn() bool { return false }

func Stop() {
	if manager != nil {
		manager.Stop()
	}
}

func Remove(hash string) bool {
	if manager == nil {
		return false
	}
	return manager.Remove(hash)
}
