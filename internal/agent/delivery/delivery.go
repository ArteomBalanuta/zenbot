// Package delivery sends agent replies and failure notices to the chat room
// on behalf of the Pastor runtime.
package delivery

import (
	"github.com/ArteomBalanuta/pastor"
	"zenbot/internal/common"
)

// Reply returns the pastor.Delivery that sends a finished reply to the
// request's actor through the engine resolve returns at delivery time.
func Reply(resolve func() common.Engine) pastor.Delivery {
	panic("CONTRACT_STUB: delivery")
}

// Failure returns the pastor.FailureDelivery that sends FailureReply to the
// request's actor through the engine resolve returns at delivery time.
func Failure(resolve func() common.Engine) pastor.FailureDelivery {
	panic("CONTRACT_STUB: delivery")
}

// FailureReply renders the bounded, user-visible notice for a failed turn. It
// never includes causes, arguments or tool result bodies.
func FailureReply(cause error) string {
	panic("CONTRACT_STUB: delivery")
}
