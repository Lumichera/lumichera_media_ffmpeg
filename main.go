package main

import (
	"os"

	"lumichera_media_ffmpeg/internal/media"
)

const (
	pluginID      = "lumichera_media_ffmpeg"
	pluginVersion = "1.0.0"
)

func main() {
	os.Exit(media.RunManagedPlugin(media.ManagedPluginConfig{
		PluginID: pluginID,
		Version:  pluginVersion,
	}))
}
