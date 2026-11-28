// Package delivery sends agent replies and failure notices to the chat room
// on behalf of the Pastor runtime.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/ArteomBalanuta/pastor"
	"github.com/ArteomBalanuta/pastor/contract"
	"zenbot/internal/agent/observability"
	"zenbot/internal/common"
)

const (
	genericFailureReply  = "failed: the agent could not answer that request."
	maxFailureReplyRunes = 2000
	maxReceiptIDRunes    = 80
)

// Reply returns the pastor.Delivery that sends a finished reply to the
// request's actor through the engine resolve returns at delivery time.
func Reply(resolve func() common.Engine) pastor.Delivery {
	return func(ctx context.Context, request pastor.Request, result pastor.Result) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var current common.Engine
		if resolve != nil {
			current = resolve()
		}
		if current == nil {
			return errors.New("current master is not constructed")
		}
		_, err := current.SendChatMessage(request.Context.Actor, "\n"+result.Text, request.Context.Private)
		return err
	}
}

// Failure returns the pastor.FailureDelivery that sends FailureReply to the
// request's actor through the engine resolve returns at delivery time.
func Failure(resolve func() common.Engine) pastor.FailureDelivery {
	return func(ctx context.Context, request pastor.Request, cause error) {
		if ctx.Err() != nil {
			return
		}
		observability.Error(ctx, "agent.failure_reply.started", cause)
		var current common.Engine
		if resolve != nil {
			current = resolve()
		}
		if current == nil {
			observability.Error(ctx, "agent.failure_reply.failed", errors.New("current master is not constructed"))
			return
		}
		if _, err := current.SendChatMessage(request.Context.Actor, FailureReply(cause), request.Context.Private); err != nil {
			observability.Error(ctx, "agent.failure_reply.failed", err)
			return
		}
		observability.Info(ctx, "agent.failure_reply.completed")
	}
}

// FailureReply renders the bounded, user-visible notice for a failed turn. It
// never includes causes, arguments or tool result bodies.
func FailureReply(cause error) string {
	var incomplete *pastor.IncompleteTurnError
	if !errors.As(cause, &incomplete) || incomplete == nil || len(incomplete.Receipts) == 0 {
		return genericFailureReply
	}
	receipts := incomplete.Receipts

	reply := "failed: the agent's answer is incomplete. execution receipts: "
	included := 0
	for index, receipt := range receipts {
		separator := ""
		if included > 0 {
			separator = "; "
		}
		candidate := reply + separator + renderFailureReceipt(receipt)
		remaining := len(receipts) - index - 1
		tail := "."
		if remaining > 0 {
			tail = fmt.Sprintf("; omitted receipts: %d.", remaining)
		}
		if len([]rune(candidate+tail)) > maxFailureReplyRunes {
			break
		}
		reply = candidate
		included++
	}
	if omitted := len(receipts) - included; omitted > 0 {
		reply += fmt.Sprintf("; omitted receipts: %d.", omitted)
	} else {
		reply += "."
	}
	return reply
}

func renderFailureReceipt(receipt pastor.Receipt) string {
	return fmt.Sprintf(
		"call %s tool %s: status=%s, effect=%s, deliveries=%d, actions=%d",
		boundedReceiptIdentity(receipt.CallID),
		boundedReceiptIdentity(receipt.Tool),
		failureReceiptStatus(receipt),
		failureReceiptEffect(receipt),
		receipt.DeliveryCount,
		receipt.ActionCount,
	)
}

func failureReceiptStatus(receipt pastor.Receipt) string {
	if receipt.Code == "ACTION_NOT_EXECUTED" {
		return "skipped"
	}
	if receipt.Code == "COMMAND_REJECTED" {
		return "rejected"
	}
	if receipt.Status == "success" {
		return "succeeded"
	}
	return "failed"
}

func failureReceiptEffect(receipt pastor.Receipt) string {
	switch receipt.EffectState {
	case contract.EffectCommitted:
		return "committed"
	case contract.EffectPartial:
		return "partial"
	case contract.EffectUnknown:
		return "unknown"
	case contract.EffectNotStarted:
		return "not-started"
	case contract.EffectNotCommitted:
		return "not-committed"
	default:
		return "unspecified"
	}
}

func boundedReceiptIdentity(value string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	clean = strings.Join(strings.Fields(clean), " ")
	if clean == "" {
		clean = "unknown"
	}
	runes := []rune(clean)
	if len(runes) > maxReceiptIDRunes {
		clean = string(runes[:maxReceiptIDRunes-3]) + "..."
	}
	return strconv.QuoteToGraphic(clean)
}
