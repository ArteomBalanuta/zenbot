package config

import (
	"testing"

	"github.com/BurntSushi/toml"
)

const (
	defaultImageEndpoint  = "http://83.218.196.156:16261/v1/images/generations"
	defaultImageUploadURL = "https://catbox.moe/user/api.php"
)

var imageVariables = []string{"ZENBOT_IMAGE_ENDPOINT", "ZENBOT_IMAGE_UPLOAD_URL", "ZENBOT_IMAGE_TOKEN"}

const imageTOML = `
[image]
endpoint = " http://file.invalid/generate "
uploadUrl = " http://file.invalid/upload "
token = " file-token "
`

func normalizedImageConfig(t *testing.T, text string) ImageConfig {
	t.Helper()
	var cfg Config
	if _, err := toml.Decode(text, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Normalize()
	return cfg.Image
}

func TestImageConfigSources(t *testing.T) {
	fromFile := ImageConfig{Endpoint: "http://file.invalid/generate", UploadURL: "http://file.invalid/upload", Token: "file-token"}
	for _, test := range []struct {
		name        string
		text        string
		environment []string
		want        ImageConfig
	}{
		{name: "absent", want: ImageConfig{Endpoint: defaultImageEndpoint, UploadURL: defaultImageUploadURL}},
		{name: "blank in TOML", text: "[image]\nendpoint = \" \"\nuploadUrl = \"\"\ntoken = \"  \"\n", want: ImageConfig{Endpoint: defaultImageEndpoint, UploadURL: defaultImageUploadURL}},
		{name: "TOML", text: imageTOML, want: fromFile},
		{
			name: "environment over TOML", text: imageTOML,
			environment: []string{" http://env.invalid/generate ", " http://env.invalid/upload ", " env-token "},
			want:        ImageConfig{Endpoint: "http://env.invalid/generate", UploadURL: "http://env.invalid/upload", Token: "env-token"},
		},
		{name: "blank variable is ignored", text: imageTOML, environment: []string{"", "  ", ""}, want: fromFile},
	} {
		t.Run(test.name, func(t *testing.T) {
			for i, name := range imageVariables {
				value := ""
				if test.environment != nil {
					value = test.environment[i]
				}
				t.Setenv(name, value)
			}
			if got := normalizedImageConfig(t, test.text); got != test.want {
				t.Fatalf("image config = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestImageConfigIgnoresOtherVariables(t *testing.T) {
	for _, name := range imageVariables {
		t.Setenv(name, "")
	}
	for _, name := range []string{
		"TOKEN", "token", "ENDPOINT", "endpoint", "UPLOADURL", "uploadUrl",
		"SATURN_AGENT_ENDPOINT", "SATURN_AGENT_API_KEY", "SATURN_AGENT_TOKEN", "ZENBOT_TOKEN", "ZENBOT_ENDPOINT",
	} {
		t.Setenv(name, "other-value")
	}
	got := normalizedImageConfig(t, imageTOML)
	want := ImageConfig{Endpoint: " http://file.invalid/generate ", UploadURL: " http://file.invalid/upload ", Token: " file-token "}
	trimmed := ImageConfig{Endpoint: "http://file.invalid/generate", UploadURL: "http://file.invalid/upload", Token: "file-token"}
	if got != want && got != trimmed {
		t.Fatalf("another variable reached the image settings: %+v", got)
	}
	if token := normalizedImageConfig(t, "").Token; token != "" {
		t.Fatalf("image token = %q without a setting of its own", token)
	}
}
