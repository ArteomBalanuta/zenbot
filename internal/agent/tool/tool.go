package tool

import (
	"encoding/json"
	"strings"

	"github.com/ArteomBalanuta/pastor"
	"zenbot/internal/agent/api"
)

// Tool is the agent runtime's tool contract: a name, a caller-specific
// descriptor and an execution over the trusted caller context.
type Tool = pastor.Tool

// InvocationAuthorizer optionally narrows a valid tool contract for a trusted
// invocation context. This is independent of descriptor capabilities so a
// denied context never requires a fabricated capability or invalid schema.
type InvocationAuthorizer = pastor.ToolAuthorizer

// AuthorizedForInvocation reports whether a tool admits the trusted caller
// context in addition to its ordinary manifest and descriptor checks.
func AuthorizedForInvocation(t Tool, ctx api.Context) bool {
	authorizer, restricted := t.(InvocationAuthorizer)
	return !restricted || authorizer.Authorized(ctx)
}

// ArgumentString returns only nonblank JSON string primitives.
func ArgumentString(args json.RawMessage, name string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m[name], &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}
