package api

import "github.com/ArteomBalanuta/pastor"

// NewRequest builds the validated request the agent runtime accepts. The
// request ID and the prompt must not be blank and the mode must be one of the
// five invocation modes.
func NewRequest(requestID string, context pastor.Context, prompt string, mode pastor.Mode, currentMessage string, commandOriginated bool) (pastor.Request, error) {
	panic("CONTRACT_STUB: host-context")
}
