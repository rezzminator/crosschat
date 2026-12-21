package link

import (
	"context"
	"strings"
)

type replyKey struct{}

// WithReplyVia carries the reply address of a call that crossed a link to the verb that records it.
func WithReplyVia(ctx context.Context, address string) context.Context {
	return context.WithValue(ctx, replyKey{}, address)
}

// ReplyVia is the address WithReplyVia stored; ok is false for a call that crossed no link.
func ReplyVia(ctx context.Context) (string, bool) {
	address, ok := ctx.Value(replyKey{}).(string)
	return address, ok && address != ""
}

// ReplyAddress is the reply address a far envelope names for the sender value `{link}:{chat}`: that
// value when this machine has a link of that name, else the plain chat address.
func (c Config) ReplyAddress(value string) string {
	prefix, chat, found := strings.Cut(value, ":")
	if _, ok := c.Links[prefix]; found && !ok {
		return chat
	}
	return value
}
