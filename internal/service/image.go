package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultGenerationTimeout = 120 * time.Second
	defaultUploadTimeout     = 60 * time.Second
	// A 2048x1152 PNG is about 4.8 MB of base64.
	maxGenerationResponse = 32 << 20
	maxUploadResponse     = 1 << 10
)

// catboxFileURL admits only a file on catbox, and nothing that could break out
// of the markdown it is posted in.
var catboxFileURL = regexp.MustCompile(`^https://files\.catbox\.moe/[A-Za-z0-9_-]+\.[A-Za-z0-9]+$`)

var imageExtensions = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/webp": "webp"}

// ImageService makes one image at a time for its room and hosts it on catbox.
//
// Its errors name the failed stage and a reason written here. They never carry
// the token, image data or anything a server answered.
type ImageService struct {
	HTTP              *http.Client // nil uses a client of its own
	GenerationURL     string
	UploadURL         string
	Token             string
	GenerationTimeout time.Duration // zero means 120 s
	UploadTimeout     time.Duration // zero means 60 s
	busy              atomic.Bool
}

// Configured reports whether a token is set.
func (s *ImageService) Configured() bool { return s.Token != "" }

// TryStart claims the room's only slot; release may be called more than once.
func (s *ImageService) TryStart() (release func(), ok bool) {
	if !s.busy.CompareAndSwap(false, true) {
		return nil, false
	}
	return sync.OnceFunc(func() { s.busy.Store(false) }), true
}

// Create returns a validated https://files.catbox.moe/ URL.
func (s *ImageService) Create(ctx context.Context, prompt string) (string, error) {
	image, extension, err := s.generate(ctx, prompt)
	if err != nil {
		return "", fmt.Errorf("image generation: %w", err)
	}
	url, err := s.upload(ctx, image, "image."+extension)
	if err != nil {
		return "", fmt.Errorf("image upload: %w", err)
	}
	return url, nil
}

func (s *ImageService) generate(ctx context.Context, prompt string) ([]byte, string, error) {
	payload, err := json.Marshal(map[string]string{"prompt": prompt, "size": "2048x1152", "response_format": "b64_json"})
	if err != nil {
		return nil, "", errors.New("the request could not be encoded")
	}
	header := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + s.Token}}
	body, err := s.post(ctx, s.GenerationURL, header, payload, timeoutOr(s.GenerationTimeout, defaultGenerationTimeout), maxGenerationResponse)
	if err != nil {
		return nil, "", err
	}
	var response struct {
		Data []struct {
			Base64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, "", errors.New("malformed response")
	}
	if len(response.Data) == 0 || response.Data[0].Base64 == "" {
		return nil, "", errors.New("the response holds no image")
	}
	image, err := base64.StdEncoding.DecodeString(response.Data[0].Base64)
	if err != nil {
		return nil, "", errors.New("the image is not valid base64")
	}
	extension, ok := imageExtensions[http.DetectContentType(image)]
	if !ok {
		return nil, "", errors.New("the data is not a PNG, JPEG or WebP image")
	}
	return image, extension, nil
}

func (s *ImageService) upload(ctx context.Context, image []byte, fileName string) (string, error) {
	var payload bytes.Buffer
	form := multipart.NewWriter(&payload)
	err := form.WriteField("reqtype", "fileupload")
	if err == nil {
		var file io.Writer
		if file, err = form.CreateFormFile("fileToUpload", fileName); err == nil {
			_, err = file.Write(image)
		}
	}
	if err == nil {
		err = form.Close()
	}
	if err != nil {
		return "", errors.New("the request could not be encoded")
	}
	header := http.Header{"Content-Type": {form.FormDataContentType()}}
	body, err := s.post(ctx, s.UploadURL, header, payload.Bytes(), timeoutOr(s.UploadTimeout, defaultUploadTimeout), maxUploadResponse)
	if err != nil {
		return "", err
	}
	url := strings.TrimSpace(string(body))
	if !catboxFileURL.MatchString(url) {
		return "", errors.New("the answer is not a catbox file URL")
	}
	return url, nil
}

// post sends one request and returns a 2xx body of at most limit bytes. A
// redirect is not followed, so it fails like any other non-2xx answer.
func (s *ImageService) post(ctx context.Context, endpoint string, header http.Header, payload []byte, timeout time.Duration, limit int64) ([]byte, error) {
	target, err := utilityURL(endpoint)
	if err != nil {
		return nil, errors.New("the URL is not an absolute HTTP or HTTPS URL")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("the request could not be built")
	}
	request.Header = header
	var client http.Client
	if s.HTTP != nil {
		client = *s.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return nil, transportFailure(ctx, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("http status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, transportFailure(ctx, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, nil
}

// transportFailure reports only the kind of an HTTP client error: its text can
// quote what the server sent, such as a malformed Location header.
func transportFailure(ctx context.Context, err error) error {
	var network net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return errors.New("timed out")
	case ctx.Err() != nil:
		return errors.New("cancelled")
	default:
		return errors.New("connection failed")
	}
}

func timeoutOr(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}
