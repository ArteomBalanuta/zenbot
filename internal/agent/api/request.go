package api

import (
	"errors"
	"fmt"

	"github.com/ArteomBalanuta/pastor"
)

// NewRequest builds the validated request the agent runtime accepts. The
// request ID and the prompt must not be blank and the mode must be one of the
// five invocation modes.
func NewRequest(requestID string, context pastor.Context, prompt string, mode pastor.Mode, currentMessage string, commandOriginated bool) (pastor.Request, error) {
	if javaStrip(requestID) == "" {
		return pastor.Request{}, errors.New("request ID must not be blank")
	}
	if javaStrip(prompt) == "" {
		return pastor.Request{}, errors.New("prompt must not be blank")
	}
	switch mode {
	case DIRECT, VIBE, MENTION, AMBIENT, MODERATION:
	default:
		return pastor.Request{}, fmt.Errorf("invalid invocation mode %q", mode)
	}
	return pastor.Request{ID: requestID, Context: context, Prompt: prompt, Mode: mode, CurrentMessage: currentMessage, Explicit: commandOriginated}, nil
}
