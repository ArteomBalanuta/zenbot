package command_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"zenbot/internal/agent/api"
	"zenbot/internal/command"
	"zenbot/internal/config"
	"zenbot/internal/core"
	"zenbot/internal/factory"
	"zenbot/internal/model"
	"zenbot/internal/repository"
	"zenbot/internal/testutil/sqlitefixture"
	"zenbot/internal/transport"
)

const (
	imageToken  = "made-up-image-token"
	catboxURL   = "https://files.catbox.moe/abc123.png"
	imageWait   = 5 * time.Second
	imageFailed = "Couldn't create the image. Try again later."
	imageBusy   = "An image is already being made here. Try again shortly."
)

var fakePNG = []byte("\x89PNG\r\n\x1a\nnot-really-a-picture")

// chatRecorder is a room connection that records the chat messages sent to it.
type chatRecorder struct {
	sent, refused chan string
	messages      chan transport.InboundMessage
	errs          chan error
	mu            sync.Mutex
	closed        bool
}

func newChatRecorder() *chatRecorder {
	return &chatRecorder{sent: make(chan string, 32), refused: make(chan string, 32), messages: make(chan transport.InboundMessage), errs: make(chan error)}
}
func (r *chatRecorder) Start(context.Context) error               { return nil }
func (r *chatRecorder) Messages() <-chan transport.InboundMessage { return r.messages }
func (r *chatRecorder) Errors() <-chan error                      { return r.errs }
func (r *chatRecorder) Connected() bool                           { return true }
func (r *chatRecorder) SendRaw(context.Context, []byte) error     { return nil }
func (r *chatRecorder) Close(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}
func (r *chatRecorder) SendText(_ context.Context, payload string) error {
	var frame struct{ Cmd, Text string }
	if err := json.Unmarshal([]byte(payload), &frame); err != nil || frame.Cmd != "chat" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.refused <- frame.Text
		return transport.ErrClosed
	}
	r.sent <- frame.Text
	return nil
}

func (r *chatRecorder) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-r.sent:
		if got != want {
			t.Fatalf("sent %q, want %q", got, want)
		}
	case <-time.After(imageWait):
		t.Fatalf("nothing was sent, want %q", want)
	}
}

func (r *chatRecorder) expectNothing(t *testing.T) {
	t.Helper()
	select {
	case got := <-r.sent:
		t.Fatalf("unexpected message %q", got)
	default:
	}
}

// imageServers are the fake generation server and the fake catbox.
type imageServers struct {
	generation, upload *httptest.Server
	prompts            chan string
	authorizations     chan string
	uploads            chan []byte

	mu               sync.Mutex
	hold             chan struct{}
	generationStatus int
	uploadStatus     int
}

func newImageServers(t *testing.T) *imageServers {
	t.Helper()
	s := &imageServers{prompts: make(chan string, 32), authorizations: make(chan string, 32), uploads: make(chan []byte, 32), generationStatus: http.StatusOK, uploadStatus: http.StatusOK}
	done := make(chan struct{})
	s.generation = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Prompt string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		hold, status := s.hold, s.generationStatus
		s.mu.Unlock()
		s.authorizations <- r.Header.Get("Authorization")
		s.prompts <- body.Prompt
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			case <-done:
				return
			}
		}
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = io.WriteString(w, "PROVIDER-BODY")
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+base64.StdEncoding.EncodeToString(fakePNG)+`"}]}`)
	}))
	s.upload = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var uploaded []byte
		if file, _, err := r.FormFile("fileToUpload"); err == nil {
			uploaded, _ = io.ReadAll(file)
			_ = file.Close()
		}
		s.uploads <- uploaded
		s.mu.Lock()
		status := s.uploadStatus
		s.mu.Unlock()
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = io.WriteString(w, "PROVIDER-BODY")
			return
		}
		_, _ = io.WriteString(w, catboxURL)
	}))
	t.Cleanup(func() {
		close(done)
		s.generation.Close()
		s.upload.Close()
	})
	return s
}

// holdGeneration keeps generation requests open until the returned function runs.
func (s *imageServers) holdGeneration() (release func()) {
	hold := make(chan struct{})
	s.mu.Lock()
	s.hold = hold
	s.mu.Unlock()
	return sync.OnceFunc(func() { close(hold) })
}

func (s *imageServers) statuses(generation, upload int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generationStatus, s.uploadStatus = generation, upload
}

func (s *imageServers) expectPrompt(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-s.prompts:
		if got != want {
			t.Fatalf("generation prompt %q, want %q", got, want)
		}
	case <-time.After(imageWait):
		t.Fatalf("no generation request, want prompt %q", want)
	}
}

func (s *imageServers) expectNoRequest(t *testing.T) {
	t.Helper()
	if len(s.prompts) != 0 || len(s.uploads) != 0 {
		t.Fatalf("unexpected requests: generations=%d uploads=%d", len(s.prompts), len(s.uploads))
	}
}

func clearImageEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"ZENBOT_IMAGE_ENDPOINT", "ZENBOT_IMAGE_UPLOAD_URL", "ZENBOT_IMAGE_TOKEN"} {
		t.Setenv(name, "")
	}
}

func imageConfig(t *testing.T, s *imageServers) *config.Config {
	t.Helper()
	clearImageEnvironment(t)
	cfg := &config.Config{WebsocketUrl: "ws://127.0.0.1:1", Channel: "room", Name: "bot", CmdPrefix: ".",
		Image: config.ImageConfig{Endpoint: s.generation.URL, UploadURL: s.upload.URL, Token: imageToken}}
	cfg.Normalize()
	return cfg
}

func prepareImageRoom(t *testing.T, engine *core.EngineImpl) *chatRecorder {
	t.Helper()
	recorder := newChatRecorder()
	engine.Transport = recorder
	if err := command.RegisterUserUtilities(engine); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alice", "bob", "bot"} {
		engine.AddActiveUser(&model.User{Name: name})
	}
	return recorder
}

func newImageRoom(t *testing.T, cfg *config.Config) (*core.EngineImpl, *chatRecorder) {
	t.Helper()
	engine, err := factory.NewEngineWithOptions(model.MASTER, cfg, sqlitefixture.Open(t, "image-command"), factory.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return engine, prepareImageRoom(t, engine)
}

func chatFrame(t *testing.T, name, text string) string {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"cmd": "chat", "nick": name, "text": text})
	if err != nil {
		t.Fatal(err)
	}
	return string(frame)
}

// whisperFrame is the info message hack.chat delivers for a whisper to the bot.
func whisperFrame(t *testing.T, name, text string) string {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"cmd": "info", "type": "whisper", "from": name, "text": name + " whispered: " + text})
	if err != nil {
		t.Fatal(err)
	}
	return string(frame)
}

func say(t *testing.T, engine *core.EngineImpl, name, text string) {
	t.Helper()
	engine.DispatchMessage(chatFrame(t, name, text))
}

const (
	imageReply = "![](" + catboxURL + ")"
	// A room reply puts the picture on the line below the caller's nick.
	roomImageReply = "\n" + imageReply
)

func TestImageCommandRepliesToCaller(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	for _, test := range []struct {
		text, prompt, reply string
		whisper             bool
	}{
		{text: ".g red apple", prompt: "red apple", reply: "@alice " + roomImageReply},
		{text: ".g red apple", prompt: "red apple", reply: "/whisper @alice .\n" + imageReply, whisper: true},
		{text: ".g   red  \"apple\"\nпо-русски  ", prompt: "red  \"apple\"\nпо-русски", reply: "@alice " + roomImageReply},
		{text: ". g red apple", prompt: "red apple", reply: "@alice " + roomImageReply},
		{text: ". g red apple", prompt: "red apple", reply: "/whisper @alice .\n" + imageReply, whisper: true},
	} {
		frame := chatFrame(t, "alice", test.text)
		if test.whisper {
			frame = whisperFrame(t, "alice", test.text)
		}
		engine.DispatchMessage(frame)
		servers.expectPrompt(t, test.prompt)
		room.expect(t, test.reply)
		if got := <-servers.authorizations; got != "Bearer "+imageToken {
			t.Fatalf("authorization = %q", got)
		}
		if got := <-servers.uploads; !bytes.Equal(got, fakePNG) {
			t.Fatalf("uploaded %q", got)
		}
		servers.expectNoRequest(t)
		room.expectNothing(t)
	}
}

func TestImageCommandWithNothingToDo(t *testing.T) {
	servers := newImageServers(t)
	configured := imageConfig(t, servers)
	engine, room := newImageRoom(t, configured)
	for _, text := range []string{".g", ".g    ", ". g"} {
		say(t, engine, "alice", text)
		room.expect(t, "@alice Example: .g red apple")
	}
	without := *configured
	without.Image.Token = ""
	engine, room = newImageRoom(t, &without)
	say(t, engine, "alice", ".g")
	room.expect(t, "@alice Example: .g red apple")
	say(t, engine, "alice", ".g red apple")
	room.expect(t, "@alice Image generation is not configured.")
	servers.expectNoRequest(t)
}

func TestImageCommandKeepsRoomResponsive(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	release := servers.holdGeneration()
	defer release()
	say(t, engine, "alice", ".g cat")
	servers.expectPrompt(t, "cat")
	say(t, engine, "bob", ".say pong")
	room.expect(t, "pong")
	release()
	room.expect(t, "@alice "+roomImageReply)
}

func TestImageCommandAllowsOneImagePerRoom(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	release := servers.holdGeneration()
	defer release()
	say(t, engine, "alice", ".g cat")
	servers.expectPrompt(t, "cat")
	say(t, engine, "bob", ".g dog")
	room.expect(t, "@bob "+imageBusy)
	servers.expectNoRequest(t)
	release()
	room.expect(t, "@alice "+roomImageReply)
	<-servers.uploads

	say(t, engine, "bob", ".g dog")
	servers.expectPrompt(t, "dog")
	room.expect(t, "@bob "+roomImageReply)
	<-servers.uploads

	servers.statuses(http.StatusInternalServerError, http.StatusOK)
	say(t, engine, "alice", ".g fox")
	servers.expectPrompt(t, "fox")
	room.expect(t, "@alice "+imageFailed)
	servers.statuses(http.StatusOK, http.StatusOK)
	say(t, engine, "alice", ".g owl")
	servers.expectPrompt(t, "owl")
	room.expect(t, "@alice "+roomImageReply)
}

type panickingTransport struct{}

func (panickingTransport) RoundTrip(*http.Request) (*http.Response, error) { panic("PROVIDER-BODY") }

func TestImageCommandSurvivesPanic(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	if engine.Services.Images == nil {
		t.Fatal("the factory built no image service")
	}
	engine.Services.Images.HTTP = &http.Client{Transport: panickingTransport{}}
	say(t, engine, "alice", ".g cat")
	room.expect(t, "@alice "+imageFailed)
	say(t, engine, "alice", ".g dog")
	room.expect(t, "@alice "+imageFailed)
}

func TestImageCommandOutlivesItsMessage(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	release := servers.holdGeneration()
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	engine.DispatchMessageContext(ctx, chatFrame(t, "alice", ".g cat"))
	cancel()
	servers.expectPrompt(t, "cat")
	release()
	room.expect(t, "@alice "+roomImageReply)
}

func TestImageCommandAfterRoomStops(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	release := servers.holdGeneration()
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), imageWait)
	defer cancel()
	if err := engine.StartContext(ctx); err != nil {
		t.Fatal(err)
	}
	say(t, engine, "alice", ".g cat")
	servers.expectPrompt(t, "cat")
	stop, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()
	if err := engine.StopContext(stop); err != nil {
		t.Fatalf("stop waited for the image: %v", err)
	}
	release()
	select {
	case got := <-room.refused:
		if got != "@alice "+roomImageReply {
			t.Fatalf("reply after stop = %q", got)
		}
	case <-time.After(imageWait):
		t.Fatal("the run did not finish after the room stopped")
	}
	room.expectNothing(t)
}

func TestImageCommandInReplica(t *testing.T) {
	servers := newImageServers(t)
	cfg := imageConfig(t, servers)
	master, masterRoom := newImageRoom(t, cfg)
	replica, err := factory.ReplicaFactory{Config: cfg, Repository: sqlitefixture.Open(t, "image-replica")}.NewReplica(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	replicaRoom := prepareImageRoom(t, replica)
	release := servers.holdGeneration()
	defer release()
	say(t, master, "alice", ".g cat")
	servers.expectPrompt(t, "cat")
	say(t, replica, "bob", ".g dog")
	servers.expectPrompt(t, "dog")
	release()
	masterRoom.expect(t, "@alice "+roomImageReply)
	replicaRoom.expect(t, "@bob "+roomImageReply)
}

func TestImageCommandIgnoresBotMessages(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	say(t, engine, "bot", ".g cat")
	say(t, engine, "alice", ".g dog")
	servers.expectPrompt(t, "dog")
	room.expect(t, "@alice "+roomImageReply)
	if len(servers.prompts) != 0 {
		t.Fatal("the bot's own message started an image")
	}
}

func TestImageCommandIsClosedToAgent(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	caller, err := api.NewContextWithCapabilities("room", "alice", "trip", "", false, []string{}, []api.Capability{api.ModerationCommands, api.PermanentBan, api.AdminCommands})
	if err != nil {
		t.Fatal(err)
	}
	gateway := command.NewAgentCommandGateway(engine)
	if gateway.(interface{ CommandAvailable(string) bool }).CommandAvailable("g") {
		t.Fatal("g is available to the agent")
	}
	if _, err := gateway.Execute(context.Background(), caller, "g", "cat"); err == nil {
		t.Fatal("the agent ran g")
	}
	room.expectNothing(t)
	servers.expectNoRequest(t)
}

type logBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}
func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

func TestImageCommandFailureLeaksNothing(t *testing.T) {
	servers := newImageServers(t)
	engine, room := newImageRoom(t, imageConfig(t, servers))
	logged := &logBuffer{}
	log.SetOutput(logged)
	defer log.SetOutput(os.Stderr)
	for _, statuses := range [][2]int{{http.StatusInternalServerError, http.StatusOK}, {http.StatusOK, http.StatusInternalServerError}} {
		servers.statuses(statuses[0], statuses[1])
		say(t, engine, "alice", ".g cat")
		room.expect(t, "@alice "+imageFailed)
		room.expectNothing(t)
	}
	output := logged.String()
	for _, stage := range []string{"image generation: http status 500", "image upload: http status 500"} {
		if !strings.Contains(output, stage) {
			t.Errorf("log does not name the failure %q: %s", stage, output)
		}
	}
	for _, secret := range []string{imageToken, "PROVIDER-BODY", base64.StdEncoding.EncodeToString(fakePNG), string(fakePNG[8:])} {
		if strings.Contains(output, secret) {
			t.Errorf("log leaks %q", secret)
		}
	}
}

type recordedRequest struct{ url, authorization string }

// recordingTransport answers no request, so the default URLs are never contacted.
type recordingTransport chan recordedRequest

func (r recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	r <- recordedRequest{url: request.URL.String(), authorization: request.Header.Get("Authorization")}
	if request.Body != nil {
		_ = request.Body.Close()
	}
	return nil, errors.New("offline")
}

func TestImageCommandUsesConfiguredSettings(t *testing.T) {
	load := func(t *testing.T, text string) *config.Config {
		var cfg config.Config
		if _, err := toml.Decode(text, &cfg); err != nil {
			t.Fatal(err)
		}
		cfg.Normalize()
		return &cfg
	}
	base := "url = \"ws://127.0.0.1:1\"\nchannel = \"room\"\nnick = \"bot\"\ncmdPrefix = \".\"\n"
	section := func(endpoint, upload, token string) string {
		return base + "[image]\nendpoint = \"" + endpoint + "\"\nuploadUrl = \"" + upload + "\"\ntoken = \"" + token + "\"\n"
	}
	run := func(t *testing.T, cfg *config.Config, s *imageServers, token string) {
		engine, room := newImageRoom(t, cfg)
		say(t, engine, "alice", ".g cat")
		s.expectPrompt(t, "cat")
		room.expect(t, "@alice "+roomImageReply)
		if got := <-s.authorizations; got != "Bearer "+token {
			t.Fatalf("authorization = %q", got)
		}
		if len(s.uploads) != 1 {
			t.Fatalf("uploads = %d", len(s.uploads))
		}
	}
	t.Run("TOML", func(t *testing.T) {
		clearImageEnvironment(t)
		s := newImageServers(t)
		run(t, load(t, section(s.generation.URL, s.upload.URL, "file-token")), s, "file-token")
	})
	t.Run("environment", func(t *testing.T) {
		clearImageEnvironment(t)
		s := newImageServers(t)
		t.Setenv("ZENBOT_IMAGE_ENDPOINT", s.generation.URL)
		t.Setenv("ZENBOT_IMAGE_UPLOAD_URL", s.upload.URL)
		t.Setenv("ZENBOT_IMAGE_TOKEN", "env-token")
		run(t, load(t, section("http://file.invalid/a", "http://file.invalid/b", "file-token")), s, "env-token")
	})
	t.Run("default URLs", func(t *testing.T) {
		clearImageEnvironment(t)
		engine, room := newImageRoom(t, load(t, base+"[image]\ntoken = \"file-token\"\n"))
		requests := make(recordingTransport, 4)
		if engine.Services.Images == nil {
			t.Fatal("the factory built no image service")
		}
		engine.Services.Images.HTTP = &http.Client{Transport: requests}
		say(t, engine, "alice", ".g cat")
		room.expect(t, "@alice "+imageFailed)
		if got := <-requests; got.url != "http://83.218.196.156:16261/v1/images/generations" || got.authorization != "Bearer file-token" {
			t.Fatalf("generation request = %+v", got)
		}
		if got := engine.Services.Images.UploadURL; got != "https://catbox.moe/user/api.php" {
			t.Fatalf("upload URL = %q", got)
		}
	})
	t.Run("only TOKEN", func(t *testing.T) {
		clearImageEnvironment(t)
		t.Setenv("TOKEN", "trip-secret")
		s := newImageServers(t)
		engine, room := newImageRoom(t, load(t, base+"[image]\nendpoint = \""+s.generation.URL+"\"\nuploadUrl = \""+s.upload.URL+"\"\n"))
		say(t, engine, "alice", ".g cat")
		room.expect(t, "@alice Image generation is not configured.")
		s.expectNoRequest(t)
	})
}

func TestImageCommandNeedsServices(t *testing.T) {
	clearImageEnvironment(t)
	engine, err := factory.NewEngineWithOptions(model.MASTER, &config.Config{WebsocketUrl: "ws://127.0.0.1:1", Channel: "room", Name: "bot"}, &repository.DummyImpl{}, factory.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := command.RegisterUserUtilities(engine); err != nil {
		t.Fatal(err)
	}
	if _, ok := (*engine.GetEnabledCommands())["g"]; ok {
		t.Fatal("g is registered without services")
	}
}
