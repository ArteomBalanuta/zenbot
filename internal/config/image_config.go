package config

import (
	"os"
	"strings"
)

// ImageConfig holds the settings of the image command.
type ImageConfig struct {
	Endpoint  string `toml:"endpoint"`  // ZENBOT_IMAGE_ENDPOINT
	UploadURL string `toml:"uploadUrl"` // ZENBOT_IMAGE_UPLOAD_URL
	Token     string `toml:"token"`     // ZENBOT_IMAGE_TOKEN
}

// normalize applies the environment and the URL defaults. It reads only the
// feature's own variable names: ValueReader would also accept TOKEN.
func (c *ImageConfig) normalize() {
	for _, setting := range []struct {
		value              *string
		variable, fallback string
	}{
		{&c.Endpoint, "ZENBOT_IMAGE_ENDPOINT", "http://83.218.196.156:16261/v1/images/generations"},
		{&c.UploadURL, "ZENBOT_IMAGE_UPLOAD_URL", "https://catbox.moe/user/api.php"},
		{&c.Token, "ZENBOT_IMAGE_TOKEN", ""},
	} {
		if environment, ok := os.LookupEnv(setting.variable); ok && strings.TrimSpace(environment) != "" {
			*setting.value = environment
		}
		if *setting.value = strings.TrimSpace(*setting.value); *setting.value == "" {
			*setting.value = setting.fallback
		}
	}
}
