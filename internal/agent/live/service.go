package live

import (
	"github.com/ArteomBalanuta/pastor"

	"zenbot/internal/agent/runtime"
)

// RuntimeService forwards live-agent submissions and lifecycle to one runtime.
type RuntimeService struct {
	Runtime *runtime.Runtime
}

// Submit hands the request to the runtime. AMBIENT requests take the
// coalescing path and a missing runtime is reported as closed.
func (s RuntimeService) Submit(request pastor.Request) error {
	if s.Runtime == nil {
		return runtime.ErrClosed
	}
	caller := request.Context
	capabilities := make([]runtime.Capability, 0, len(caller.Capabilities))
	for _, capability := range caller.Capabilities {
		capabilities = append(capabilities, runtime.Capability(capability))
	}
	context := runtime.NewContextWithCapabilities(caller.Scope, caller.Actor, caller.Identity, caller.SecondaryIdentity, caller.Private, caller.Participants, capabilities, caller.RestrictedTarget)
	invocation := runtime.NewInvocation(request.ID, context, request.Prompt, runtime.Mode(request.Mode), request.CurrentMessage, request.Explicit)
	if invocation.Mode() == runtime.AMBIENT {
		return s.Runtime.SubmitAmbient(invocation)
	}
	return s.Runtime.Submit(invocation)
}

func (s RuntimeService) Close() {
	if s.Runtime != nil {
		s.Runtime.Close()
	}
}

var _ AgentService = RuntimeService{}
