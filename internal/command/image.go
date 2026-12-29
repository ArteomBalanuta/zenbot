package command

import (
	"context"
	"log"
	"strings"

	"zenbot/internal/common"
	"zenbot/internal/model"
	"zenbot/internal/service"
)

const (
	imageNotConfiguredReply = "Image generation is not configured."
	imageBusyReply          = "An image is already being made here. Try again shortly."
	imageFailedReply        = "Couldn't create the image. Try again later."
)

type imageCommand struct{ commandBase }

// Execute answers at once when there is nothing to do. Otherwise it starts the
// run and returns, so the room's other messages do not wait for an image;
// SUCCESSFUL therefore means accepted, not delivered.
func (c *imageCommand) Execute(ctx context.Context) (model.Status, error) {
	if err := ctx.Err(); err != nil {
		return model.FAILED, err
	}
	// The dispatchers accept a space after the prefix, so the prefix goes before
	// the command name does.
	text := strings.TrimSpace(c.message.Text)
	text = strings.TrimPrefix(text, common.MatchCommandPrefix(text, common.CommandPrefixes(c.engine)))
	_, body := splitCommandToken(text)
	prompt := strings.TrimSpace(body)
	if prompt == "" {
		return c.refuse(ctx, "Example: "+c.engine.GetPrefix()+"g red apple")
	}
	services := bundle(c.engine)
	if services == nil || services.Images == nil || !services.Images.Configured() {
		return c.refuse(ctx, imageNotConfiguredReply)
	}
	release, ok := services.Images.TryStart()
	if !ok {
		return c.refuse(ctx, imageBusyReply)
	}
	whisper := c.message.IsWhisper || c.message.Whisper || c.message.Type == "whisper"
	go deliverImage(c.engine, services.Images, release, c.message.Name, whisper, prompt)
	return model.SUCCESSFUL, nil
}

func (c *imageCommand) refuse(ctx context.Context, text string) (model.Status, error) {
	return model.FAILED, replyContext(ctx, &c.commandBase, text)
}

// deliverImage runs after the command has returned, so it takes no context from
// the message; the service's timeouts bound it. A reply to a room that has
// stopped by then fails and is only logged.
func deliverImage(engine common.Engine, images *service.ImageService, release func(), author string, whisper bool, prompt string) {
	defer release()
	text := createImage(images, prompt, whisper)
	// Free the slot first, so whoever sees the answer can ask again.
	release()
	if _, err := engine.SendChatMessage(author, text, whisper); err != nil {
		log.Printf("image command: reply not sent: %v", err)
	}
}

// createImage returns the reply for the prompt. It recovers a panic, which
// would otherwise end the process from this goroutine.
func createImage(images *service.ImageService, prompt string, whisper bool) (reply string) {
	reply = imageFailedReply
	defer func() {
		if recover() != nil {
			log.Print("image command: run panicked")
		}
	}()
	url, err := images.Create(context.Background(), prompt)
	if err != nil {
		log.Printf("image command: %v", err)
		return reply
	}
	// A whisper's text already starts on its own line; a room reply would
	// follow the caller's nick.
	if whisper {
		return "![](" + url + ")"
	}
	return "\n![](" + url + ")"
}
