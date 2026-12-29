package config

// ImageConfig holds the settings of the image command.
type ImageConfig struct {
	Endpoint  string `toml:"endpoint"`  // ZENBOT_IMAGE_ENDPOINT
	UploadURL string `toml:"uploadUrl"` // ZENBOT_IMAGE_UPLOAD_URL
	Token     string `toml:"token"`     // ZENBOT_IMAGE_TOKEN
}
