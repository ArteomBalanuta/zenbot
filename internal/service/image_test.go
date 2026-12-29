package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	imageTestToken = "made-up-image-token"
	imageTestURL   = "https://files.catbox.moe/abc123.png"
)

var (
	imageTestPNG  = []byte("\x89PNG\r\n\x1a\nnot-really-a-picture")
	imageTestJPEG = []byte("\xff\xd8\xff\xe0not-really-a-picture")
	imageTestWEBP = []byte("RIFF\x10\x00\x00\x00WEBPVP8 not-really-a-picture")
)

func generationBody(image []byte) string {
	return `{"created":1,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(image) + `","seed":7}]}`
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// hang answers nothing until the client gives up or the test ends.
func hang(t *testing.T) http.HandlerFunc {
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	return func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}
}

type imageFakes struct {
	service              *ImageService
	generations, uploads atomic.Int32
}

func newImageFakes(t *testing.T, generation, upload http.HandlerFunc) *imageFakes {
	t.Helper()
	fakes := &imageFakes{}
	count := func(calls *atomic.Int32, next http.HandlerFunc) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			next(w, r)
		}))
		t.Cleanup(server.Close)
		return server
	}
	generator := count(&fakes.generations, generation)
	host := count(&fakes.uploads, upload)
	fakes.service = &ImageService{GenerationURL: generator.URL, UploadURL: host.URL, Token: imageTestToken, GenerationTimeout: 5 * time.Second, UploadTimeout: 5 * time.Second}
	return fakes
}

func TestImageServiceCreatesAndUploads(t *testing.T) {
	const prompt = "red  \"apple\"\nпо-русски"
	for _, test := range []struct {
		name, fileName string
		image          []byte
	}{{"PNG", "image.png", imageTestPNG}, {"JPEG", "image.jpg", imageTestJPEG}, {"WebP", "image.webp", imageTestWEBP}} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var authorization, contentType, method, uploadAuthorization, uploadName string
			var sent map[string]any
			var fields map[string][]string
			var uploaded []byte
			fakes := newImageFakes(t,
				func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					method, authorization, contentType = r.Method, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
					_ = json.NewDecoder(r.Body).Decode(&sent)
					_, _ = io.WriteString(w, generationBody(test.image))
				},
				func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					uploadAuthorization = r.Header.Get("Authorization")
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						return
					}
					fields = r.MultipartForm.Value
					if files := r.MultipartForm.File["fileToUpload"]; len(files) == 1 && len(r.MultipartForm.File) == 1 {
						uploadName = files[0].Filename
						if file, err := files[0].Open(); err == nil {
							uploaded, _ = io.ReadAll(file)
							_ = file.Close()
						}
					}
					_, _ = io.WriteString(w, imageTestURL+"\n")
				})
			url, err := fakes.service.Create(context.Background(), prompt)
			if err != nil || url != imageTestURL {
				t.Fatalf("Create() = %q, %v", url, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if method != http.MethodPost || authorization != "Bearer "+imageTestToken || contentType != "application/json" {
				t.Fatalf("generation request: method=%q authorization=%q content type=%q", method, authorization, contentType)
			}
			if len(sent) != 3 || sent["prompt"] != prompt || sent["size"] != "2048x1152" || sent["response_format"] != "b64_json" {
				t.Fatalf("generation body = %#v", sent)
			}
			if uploadAuthorization != "" {
				t.Fatal("the upload carried an Authorization header")
			}
			if len(fields) != 1 || len(fields["reqtype"]) != 1 || fields["reqtype"][0] != "fileupload" {
				t.Fatalf("upload fields = %#v", fields)
			}
			if uploadName != test.fileName || !bytes.Equal(uploaded, test.image) {
				t.Fatalf("uploaded name=%q bytes=%q", uploadName, uploaded)
			}
			if fakes.generations.Load() != 1 || fakes.uploads.Load() != 1 {
				t.Fatalf("generations=%d uploads=%d", fakes.generations.Load(), fakes.uploads.Load())
			}
		})
	}
}

// failImage runs Create expecting a failure that names its stage and leaks nothing.
func failImage(t *testing.T, fakes *imageFakes, stage string) {
	t.Helper()
	url, err := fakes.service.Create(context.Background(), "cat")
	if err == nil || url != "" {
		t.Fatalf("Create() = %q, %v; want an error and no URL", url, err)
	}
	if !strings.HasPrefix(err.Error(), stage+": ") {
		t.Fatalf("error %q does not name the stage %q", err, stage)
	}
	for _, secret := range []string{imageTestToken, "PROVIDER-BODY", base64.StdEncoding.EncodeToString(imageTestPNG)} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error %q leaks %q", err, secret)
		}
	}
}

func TestImageServiceGenerationFailures(t *testing.T) {
	followed := httptest.NewServer(answer(http.StatusOK, generationBody(imageTestPNG)))
	t.Cleanup(followed.Close)
	for _, test := range []struct {
		name       string
		generation http.HandlerFunc
		timeout    time.Duration
	}{
		{name: "non-2xx", generation: answer(http.StatusUnauthorized, "PROVIDER-BODY "+generationBody(imageTestPNG))},
		{name: "redirect", generation: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, followed.URL, http.StatusTemporaryRedirect)
		}},
		{name: "malformed redirect", generation: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "%zzPROVIDER-BODY")
			w.WriteHeader(http.StatusFound)
		}},
		{name: "timeout", generation: hang(t), timeout: 50 * time.Millisecond},
		{name: "malformed JSON", generation: answer(http.StatusOK, "PROVIDER-BODY {")},
		{name: "no data", generation: answer(http.StatusOK, `{"data":[]}`)},
		{name: "empty base64", generation: answer(http.StatusOK, `{"data":[{"b64_json":""}]}`)},
		{name: "invalid base64", generation: answer(http.StatusOK, `{"data":[{"b64_json":"PROVIDER-BODY!!"}]}`)},
		{name: "not an image", generation: answer(http.StatusOK, generationBody([]byte("PROVIDER-BODY")))},
		{name: "oversized response", generation: answer(http.StatusOK, generationBody(imageTestPNG)+strings.Repeat(" ", 32<<20))},
	} {
		t.Run(test.name, func(t *testing.T) {
			fakes := newImageFakes(t, test.generation, answer(http.StatusOK, imageTestURL))
			if test.timeout > 0 {
				fakes.service.GenerationTimeout = test.timeout
			}
			failImage(t, fakes, "image generation")
			if fakes.generations.Load() != 1 || fakes.uploads.Load() != 0 {
				t.Fatalf("generations=%d uploads=%d", fakes.generations.Load(), fakes.uploads.Load())
			}
		})
	}
}

func TestImageServiceUploadFailures(t *testing.T) {
	followed := httptest.NewServer(answer(http.StatusOK, imageTestURL))
	t.Cleanup(followed.Close)
	tests := map[string]http.HandlerFunc{
		"non-2xx": answer(http.StatusInternalServerError, "PROVIDER-BODY "+imageTestURL),
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, followed.URL, http.StatusTemporaryRedirect)
		},
		"timeout": hang(t),
	}
	for name, body := range map[string]string{
		"empty answer":      "",
		"error text":        "PROVIDER-BODY no file",
		"plain HTTP":        "http://files.catbox.moe/abc.png",
		"another host":      "https://example.com/a.png",
		"look-alike host":   "https://files.catbox.moe.example.com/a.png",
		"no file name":      "https://files.catbox.moe/",
		"no extension":      "https://files.catbox.moe/abc",
		"a path":            "https://files.catbox.moe/a/b.png",
		"text after":        imageTestURL + " PROVIDER-BODY",
		"markdown breakout": "https://files.catbox.moe/a.png)",
		"query":             imageTestURL + "?x=1",
		"oversized":         imageTestURL + strings.Repeat("\n", 1025),
	} {
		tests[name] = answer(http.StatusOK, body)
	}
	for name, upload := range tests {
		t.Run(name, func(t *testing.T) {
			fakes := newImageFakes(t, answer(http.StatusOK, generationBody(imageTestPNG)), upload)
			if name == "timeout" {
				fakes.service.UploadTimeout = 50 * time.Millisecond
			}
			failImage(t, fakes, "image upload")
			if fakes.generations.Load() != 1 || fakes.uploads.Load() != 1 {
				t.Fatalf("generations=%d uploads=%d", fakes.generations.Load(), fakes.uploads.Load())
			}
		})
	}
}

func TestImageServiceRejectsUnusableURLs(t *testing.T) {
	for _, endpoint := range []string{"", "ftp://files.invalid/x", "/relative", "http://user:PROVIDER-BODY@%zz"} {
		fakes := newImageFakes(t, answer(http.StatusOK, generationBody(imageTestPNG)), answer(http.StatusOK, imageTestURL))
		fakes.service.GenerationURL = endpoint
		failImage(t, fakes, "image generation")
		fakes = newImageFakes(t, answer(http.StatusOK, generationBody(imageTestPNG)), answer(http.StatusOK, imageTestURL))
		fakes.service.UploadURL = endpoint
		failImage(t, fakes, "image upload")
	}
}

func TestImageServiceLeavesTheInjectedClientUnchanged(t *testing.T) {
	fakes := newImageFakes(t, answer(http.StatusOK, generationBody(imageTestPNG)), answer(http.StatusOK, imageTestURL))
	client := &http.Client{}
	fakes.service.HTTP = client
	if url, err := fakes.service.Create(context.Background(), "cat"); err != nil || url != imageTestURL {
		t.Fatalf("Create() = %q, %v", url, err)
	}
	if client.CheckRedirect != nil {
		t.Fatal("the injected client was changed")
	}
}

func TestImageServiceAllowsOneRunAtATime(t *testing.T) {
	service := &ImageService{}
	if service.Configured() {
		t.Fatal("a service without a token is configured")
	}
	service.Token = imageTestToken
	if !service.Configured() {
		t.Fatal("a service with a token is not configured")
	}
	release, ok := service.TryStart()
	if !ok {
		t.Fatal("the first run was refused")
	}
	if _, ok := service.TryStart(); ok {
		t.Fatal("a second run was admitted")
	}
	release()
	next, ok := service.TryStart()
	if !ok {
		t.Fatal("the slot was not freed")
	}
	release() // a repeated release must not free the next run's slot
	if _, ok := service.TryStart(); ok {
		t.Fatal("a stale release freed the slot of another run")
	}
	next()
}
