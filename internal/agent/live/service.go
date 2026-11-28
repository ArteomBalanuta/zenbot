package live

import (
	"github.com/ArteomBalanuta/pastor"
)

// RuntimeService forwards live-agent submissions and lifecycle to one runtime.
type RuntimeService struct {
	Runtime *pastor.Runtime
}

// Submit hands the request to the runtime, which coalesces AMBIENT requests.
// A missing runtime is reported as closed.
func (s RuntimeService) Submit(request pastor.Request) error {
	if s.Runtime == nil {
		return pastor.ErrClosed
	}
	return s.Runtime.Submit(request)
}

func (s RuntimeService) Close() {
	if s.Runtime != nil {
		s.Runtime.Close()
	}
}

var _ AgentService = RuntimeService{}
